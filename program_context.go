package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ahoy"

	"go.lsp.dev/uri"
)

// contextSource is a parsed file whose imports still need resolving. The
// compiler resolves imports recursively across the whole program; the LSP
// needs the same view so names declared by an imported engine (or by a
// headerless library file such as tools/godot_lib.ahoy) are not reported as
// undefined.
type contextSource struct {
	path string
	ast  *ahoy.ASTNode
}

// contextFileData is a parsed imported file, cached by path and validated by
// modification time and size. ASTs and symbol tables are immutable after
// construction, so sharing them across edits and documents is safe.
const (
	maxCachedContextFiles    = 512
	maxProgramContextIndexes = 32
)

type programContextIndex struct {
	files     map[uri.URI]*ahoy.ASTNode
	names     []string
	methods   map[string]map[string]*ahoy.MethodEntry
	structs   map[string]*ahoy.StructDefinition
	enums     map[string]*ahoy.EnumDefinition
	functions map[string]*ahoy.FunctionSignature
}

type contextFileData struct {
	modTime       time.Time
	size          int64
	content       string
	ast           *ahoy.ASTNode
	symbols       *SymbolTable
	cHeaders      map[string]*ahoy.CHeaderInfo
	cHeaderGlobal *ahoy.CHeaderInfo
}

// documentPath returns the absolute, cleaned filesystem path for a document
// URI. The URI may be relative ("file://editor/main.ahoy"), so filepath.Abs is
// applied before the path is used as a map key.
func documentPath(doc *Document) (string, error) {
	if doc == nil {
		return "", fmt.Errorf("nil document")
	}
	path := strings.TrimPrefix(string(doc.URI), "file://")
	if path == "" {
		return "", fmt.Errorf("empty document URI")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// parseContextFile reads and parses one file for import resolution. Parsing is
// best-effort: a broken imported file must not take down the language server,
// and its own diagnostics are not published through the importing document.
func parseContextFile(path string) (content string, ast *ahoy.ASTNode, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			content = string(data)
			ast = nil
			err = fmt.Errorf("parse panic in %s: %v", path, r)
		}
	}()

	tokens := ahoy.Tokenize(string(data))
	// Imported files only contribute declarations to the importing document's
	// program context. Their own semantic diagnostics are not published, so a
	// syntax-only parse is enough and avoids generating suggestions for every
	// name the imported file cannot resolve in isolation.
	ast, _ = ahoy.ParseSyntaxWithPath(tokens, path)
	if ast == nil {
		return string(data), nil, fmt.Errorf("no AST produced for %s", path)
	}
	return string(data), ast, nil
}

// loadContextFile returns a cached parse for an imported file, re-reading it
// only when its mtime or size changed. The current document is never loaded
// through this cache: it has unsaved editor content and is parsed separately.
func (s *Server) loadContextFile(path string) (*contextFileData, error) {
	path = filepath.Clean(path)
	before, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	// Unsaved editor buffers take precedence over disk for package context.
	fileURI := uri.URI("file://" + path)
	s.mu.RLock()
	overlay := s.documents[fileURI]
	s.mu.RUnlock()
	if overlay != nil && overlay.ModelVersion == overlay.Version && overlay.AST != nil && overlay.SymbolTable != nil {
		return &contextFileData{modTime: before.ModTime(), size: int64(len(overlay.Content)), content: overlay.Content, ast: overlay.AST, symbols: overlay.SymbolTable, cHeaders: overlay.CHeaders, cHeaderGlobal: overlay.CHeaderGlobal}, nil
	}

	s.contextMu.Lock()
	if s.contextCache != nil {
		if cached, ok := s.contextCache[path]; ok &&
			cached.size == before.Size() && cached.modTime.Equal(before.ModTime()) {
			s.contextMu.Unlock()
			return cached, nil
		}
	}
	s.contextMu.Unlock()

	content, ast, err := parseContextFile(path)
	if err != nil {
		return nil, err
	}
	after, statErr := os.Stat(path)
	if statErr != nil {
		after = before
	}
	fileURI = uri.URI("file://" + path)
	headers, globalHeaders := s.extractCHeaderInfoWithURI(ast, fileURI)
	data := &contextFileData{
		modTime:       after.ModTime(),
		size:          after.Size(),
		content:       content,
		ast:           ast,
		symbols:       BuildSymbolTableWithFile(ast, string(fileURI)),
		cHeaders:      headers,
		cHeaderGlobal: globalHeaders,
	}

	s.contextMu.Lock()
	if s.contextCache == nil {
		s.contextCache = make(map[string]*contextFileData)
	}
	if len(s.contextCache) >= maxCachedContextFiles {
		for key := range s.contextCache {
			delete(s.contextCache, key)
			break
		}
	}
	s.contextCache[path] = data
	s.contextMu.Unlock()
	return data, nil
}

// resolveContextImport resolves an import exactly the way the compiler does
// for the common cases: absolute paths stay absolute, and relative paths are
// resolved against the importing file. The package manager also falls back to
// the program's current directory for bare (non-./) paths, so try that too.
func resolveContextImport(importPath, importingFile, programFile string) (string, bool) {
	if strings.HasSuffix(importPath, ".h") {
		return "", false
	}

	var candidates []string
	if filepath.IsAbs(importPath) {
		candidates = append(candidates, importPath)
	} else {
		candidates = append(candidates, filepath.Join(filepath.Dir(importingFile), importPath))
		if filepath.Dir(importingFile) != filepath.Dir(programFile) {
			candidates = append(candidates, filepath.Join(filepath.Dir(programFile), importPath))
		}
	}

	for _, candidate := range candidates {
		cleaned := filepath.Clean(candidate)
		if _, err := os.Stat(cleaned); err == nil {
			return cleaned, true
		}
	}
	return "", false
}

// addContextFile stores a parsed imported/sibling file and queues its imports
// for the caller to walk.
func (s *Server) addContextFile(doc *Document, path string, data *contextFileData, isImport bool, loaded map[string]bool, queue *[]contextSource) *PackageFile {
	if data == nil || data.ast == nil {
		return nil
	}
	path = filepath.Clean(path)
	if loaded[path] {
		return nil
	}
	loaded[path] = true

	fileURI := uri.URI("file://" + path)
	pkgFile := &PackageFile{
		URI:           fileURI,
		Content:       data.content,
		Lines:         strings.Split(data.content, "\n"),
		AST:           data.ast,
		Symbols:       data.symbols,
		CHeaders:      data.cHeaders,
		CHeaderGlobal: data.cHeaderGlobal,
		IsImport:      isImport,
	}
	doc.PackageFiles[fileURI] = pkgFile
	*queue = append(*queue, contextSource{path: path, ast: data.ast})
	return pkgFile
}

// loadImportedProgramFile loads a .ahoy import. The compiler's
// LoadPackageFromFile treats a file with a program declaration as the entry
// point of its directory's package, so load the same-program siblings too.
func (s *Server) loadImportedProgramFile(doc *Document, path string, loaded map[string]bool, queue *[]contextSource) {
	data, err := s.loadContextFile(path)
	if err != nil {
		debugf("Skipping imported file %s: %v", path, err)
		return
	}

	programName := extractProgramName(data.ast)
	s.addContextFile(doc, path, data, true, loaded, queue)
	if programName == "" {
		return
	}

	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ahoy") {
			continue
		}
		siblingPath := filepath.Clean(filepath.Join(dir, entry.Name()))
		if siblingPath == filepath.Clean(path) || loaded[siblingPath] {
			continue
		}
		siblingData, err := s.loadContextFile(siblingPath)
		if err != nil || extractProgramName(siblingData.ast) != programName {
			continue
		}
		s.addContextFile(doc, siblingPath, siblingData, true, loaded, queue)
	}
}

// loadImportedDirectory loads a directory import. A normal package directory
// has exactly one program declaration; include that program's files. If the
// directory is heterogeneous (or headerless), include everything rather than
// hiding names the importing file may legitimately use.
func (s *Server) loadImportedDirectory(doc *Document, dir string, loaded map[string]bool, queue *[]contextSource) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		debugf("Error reading imported directory %s: %v", dir, err)
		return
	}

	type candidate struct {
		path    string
		data    *contextFileData
		program string
	}
	var candidates []candidate
	programGroups := map[string]int{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ahoy") {
			continue
		}
		path := filepath.Clean(filepath.Join(dir, entry.Name()))
		if loaded[path] {
			continue
		}
		data, err := s.loadContextFile(path)
		if err != nil {
			continue
		}
		program := extractProgramName(data.ast)
		candidates = append(candidates, candidate{path: path, data: data, program: program})
		if program != "" {
			programGroups[program]++
		}
	}

	chosenProgram := ""
	includeAll := len(programGroups) != 1
	if includeAll {
		// Multiple programs or only headerless files.
		chosenProgram = ""
	} else {
		for name := range programGroups {
			chosenProgram = name
		}
	}

	for _, candidate := range candidates {
		if !includeAll && candidate.program != chosenProgram {
			continue
		}
		s.addContextFile(doc, candidate.path, candidate.data, true, loaded, queue)
	}
}

// loadPackageFiles builds the program context for doc: same-program sibling
// files plus every .ahoy import reachable from them, recursively. This mirrors
// the compiler's whole-program lint pass (see resolveImports and
// collectPackages in ahoy/source/package.go) closely enough that an editor sees
// the same names a build does.
func (s *Server) loadPackageFiles(doc *Document) {
	if doc == nil {
		return
	}
	s.discoverPackageFiles(doc, ahoy.ProgramReferencesFromAST(doc.AST).Imports)
	s.mergePackageSymbols(doc)
}

// discoverPackageFiles resolves siblings and imports without merging symbol
// tables. The LSP can therefore discover context from a token-level import
// scan, perform one lint parse, and only then build/merge its semantic model.
func (s *Server) discoverPackageFiles(doc *Document, initialImports []ahoy.ProgramReference) {
	if doc == nil {
		return
	}
	doc.PackageFiles = make(map[uri.URI]*PackageFile)
	doc.PackageSymbols = nil
	filePath, err := documentPath(doc)
	if err != nil {
		return
	}

	loaded := map[string]bool{filePath: true}
	queue := []contextSource{}
	if doc.ProgramName != "" {
		dir := filepath.Dir(filePath)
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ahoy") {
				continue
			}
			siblingPath := filepath.Clean(filepath.Join(dir, entry.Name()))
			if siblingPath == filePath || loaded[siblingPath] {
				continue
			}
			data, err := s.loadContextFile(siblingPath)
			if err != nil || extractProgramName(data.ast) != doc.ProgramName {
				continue
			}
			s.addContextFile(doc, siblingPath, data, false, loaded, &queue)
		}
	}

	s.loadImportReferences(doc, filePath, initialImports, filePath, loaded, &queue)
	for len(queue) > 0 {
		source := queue[0]
		queue = queue[1:]
		if source.ast == nil {
			continue
		}
		refs := ahoy.ProgramReferencesFromAST(source.ast).Imports
		s.loadImportReferences(doc, source.path, refs, filePath, loaded, &queue)
	}
}

func (s *Server) loadImportReferences(doc *Document, importingFile string, refs []ahoy.ProgramReference, programFile string, loaded map[string]bool, queue *[]contextSource) {
	for _, ref := range refs {
		resolved, ok := resolveContextImport(ref.Path, importingFile, programFile)
		if !ok {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			continue
		}
		if info.IsDir() {
			s.loadImportedDirectory(doc, resolved, loaded, queue)
		} else if strings.HasSuffix(resolved, ".ahoy") {
			s.loadImportedProgramFile(doc, resolved, loaded, queue)
		}
	}
}

func (s *Server) programContextFor(doc *Document) *programContextIndex {
	uris := make([]string, 0, len(doc.PackageFiles))
	for pkgURI := range doc.PackageFiles {
		uris = append(uris, string(pkgURI))
	}
	sort.Strings(uris)
	cacheKey := strings.Join(uris, "\x00")
	if doc.ProgramName != "" {
		if path, err := documentPath(doc); err == nil {
			// Every file in one program discovers the same sibling/import
			// graph, differing only by which file is the current one. Share a
			// single generation slot per program instead of retaining one large
			// index per open file.
			cacheKey = "program|" + doc.ProgramName + "|" + filepath.Dir(path)
		}
	}
	files := make(map[uri.URI]*ahoy.ASTNode, len(uris))
	asts := make([]*ahoy.ASTNode, 0, len(uris))
	for _, pkgURI := range uris {
		pf := doc.PackageFiles[uri.URI(pkgURI)]
		if pf == nil || pf.AST == nil {
			continue
		}
		files[uri.URI(pkgURI)] = pf.AST
		asts = append(asts, pf.AST)
	}

	s.programIndexMu.Lock()
	cached := s.programIndexCache[cacheKey]
	s.programIndexMu.Unlock()
	if cached != nil && len(cached.files) == len(files) {
		same := true
		for pkgURI, ast := range files {
			if cached.files[pkgURI] != ast {
				same = false
				break
			}
		}
		if same {
			return cached
		}
	}

	index := &programContextIndex{
		files:     files,
		methods:   ahoy.CollectMethods(asts...),
		structs:   ahoy.CollectStructs(asts...),
		enums:     ahoy.CollectEnums(asts...),
		functions: ahoy.CollectFunctions(asts...),
	}
	for _, ast := range asts {
		index.names = append(index.names, ahoy.DeclaredNames(ast)...)
	}
	s.programIndexMu.Lock()
	if s.programIndexCache == nil {
		s.programIndexCache = make(map[string]*programContextIndex)
	}
	if len(s.programIndexCache) >= maxProgramContextIndexes {
		for existing := range s.programIndexCache {
			if existing != cacheKey {
				delete(s.programIndexCache, existing)
				break
			}
		}
	}
	// Replace the previous generation for this package set. Keying by AST
	// pointer retained every edited engine graph until the cache filled.
	s.programIndexCache[cacheKey] = index
	s.programIndexMu.Unlock()
	return index
}

func (s *Server) mergePackageSymbols(doc *Document) {
	if doc == nil {
		return
	}
	if len(doc.PackageFiles) == 0 {
		doc.PackageSymbols = nil
		return
	}

	doc.PackageSymbols = NewSymbolTable()
	if doc.SymbolTable != nil {
		mergeGlobalSymbols(doc.PackageSymbols.GlobalScope, doc.SymbolTable.GlobalScope)
	}
	uris := make([]string, 0, len(doc.PackageFiles))
	for pkgURI := range doc.PackageFiles {
		uris = append(uris, string(pkgURI))
	}
	sort.Strings(uris)
	for _, pkgURI := range uris {
		pkgFile := doc.PackageFiles[uri.URI(pkgURI)]
		if pkgFile != nil && pkgFile.Symbols != nil {
			mergeGlobalSymbols(doc.PackageSymbols.GlobalScope, pkgFile.Symbols.GlobalScope)
		}
	}
	s.mergePackageCHeaders(doc)
}

// mergeGlobalSymbols builds the program-wide declaration view. Position-scoped
// children stay in their owning file's SymbolTable; cloning every child scope
// from every dependency on each edit was a large source of allocation churn.
func mergeGlobalSymbols(dst, src *Scope) {
	if dst == nil || src == nil {
		return
	}
	for name, symbol := range src.Symbols {
		if _, exists := dst.Symbols[name]; !exists {
			dst.Symbols[name] = symbol
		}
	}
}

// mergePackageCHeaders adds the C header symbols declared or imported by the
// program's other files to the current document's header view.
func (s *Server) mergePackageCHeaders(doc *Document) {
	if doc == nil {
		return
	}
	viewKey := "view|" + s.cHeaderExtractionKey(doc.AST, doc.URI)
	uris := make([]string, 0, len(doc.PackageFiles))
	for pkgURI := range doc.PackageFiles {
		uris = append(uris, string(pkgURI))
	}
	sort.Strings(uris)
	for _, pkgURI := range uris {
		pf := doc.PackageFiles[uri.URI(pkgURI)]
		if pf != nil && hasCHeaderSymbols(pf.CHeaders, pf.CHeaderGlobal) {
			viewKey += "|" + pkgURI + ":" + fmt.Sprintf("%p", pf.CHeaders) + ":" + fmt.Sprintf("%p", pf.CHeaderGlobal)
		}
	}
	if headers, global, ok := s.cachedCHeaderView(viewKey); ok {
		doc.CHeaders, doc.CHeaderGlobal = headers, global
		return
	}
	// Extraction-cache maps are immutable shared values. Clone the small
	// namespace map and shallow symbol maps before adding package headers.
	headersCopy := make(map[string]*ahoy.CHeaderInfo, len(doc.CHeaders))
	for namespace, info := range doc.CHeaders {
		headersCopy[namespace] = info
	}
	doc.CHeaders = headersCopy
	doc.CHeaderGlobal = cloneCHeaderInfo(doc.CHeaderGlobal)
	if doc.CHeaders == nil {
		doc.CHeaders = make(map[string]*ahoy.CHeaderInfo)
	}
	if doc.CHeaderGlobal == nil {
		doc.CHeaderGlobal = &ahoy.CHeaderInfo{
			Functions: make(map[string]*ahoy.CFunction),
			Enums:     make(map[string]*ahoy.CEnum),
			Defines:   make(map[string]*ahoy.CDefine),
			Structs:   make(map[string]*ahoy.CStruct),
			Typedefs:  make(map[string]*ahoy.CTypedef),
		}
	}

	for _, pkgURI := range uris {
		pkgFile := doc.PackageFiles[uri.URI(pkgURI)]
		if pkgFile == nil || pkgFile.AST == nil {
			continue
		}
		headers, global := pkgFile.CHeaders, pkgFile.CHeaderGlobal
		if headers == nil && global == nil {
			headers, global = s.extractCHeaderInfoWithURI(pkgFile.AST, pkgFile.URI)
		}
		for namespace, header := range headers {
			if _, exists := doc.CHeaders[namespace]; !exists {
				doc.CHeaders[namespace] = header
			}
		}
		if global == nil {
			continue
		}
		for name, fn := range global.Functions {
			if _, exists := doc.CHeaderGlobal.Functions[name]; !exists {
				doc.CHeaderGlobal.Functions[name] = fn
			}
		}
		for name, enum := range global.Enums {
			if _, exists := doc.CHeaderGlobal.Enums[name]; !exists {
				doc.CHeaderGlobal.Enums[name] = enum
			}
		}
		for name, def := range global.Defines {
			if _, exists := doc.CHeaderGlobal.Defines[name]; !exists {
				doc.CHeaderGlobal.Defines[name] = def
			}
		}
		for name, strct := range global.Structs {
			if _, exists := doc.CHeaderGlobal.Structs[name]; !exists {
				doc.CHeaderGlobal.Structs[name] = strct
			}
		}
		for name, td := range global.Typedefs {
			if _, exists := doc.CHeaderGlobal.Typedefs[name]; !exists {
				doc.CHeaderGlobal.Typedefs[name] = td
			}
		}
		if global.FuncPtrTypedefs != nil {
			if doc.CHeaderGlobal.FuncPtrTypedefs == nil {
				doc.CHeaderGlobal.FuncPtrTypedefs = make(map[string]*ahoy.CFuncPtrTypedef)
			}
			for name, td := range global.FuncPtrTypedefs {
				if _, exists := doc.CHeaderGlobal.FuncPtrTypedefs[name]; !exists {
					doc.CHeaderGlobal.FuncPtrTypedefs[name] = td
				}
			}
		}
	}
	s.rememberCHeaderView(viewKey, doc.CHeaders, doc.CHeaderGlobal)
}
