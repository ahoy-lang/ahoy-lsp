package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

type Document struct {
	URI              uri.URI
	Content          string
	Lines            []string // Cached split lines
	Version          int32
	ModelVersion     int32 // editor version represented by Tokens/AST/symbols
	Incarnation      uint64
	PositionEncoding string
	WorkspaceRoot    string
	Tokens           []ahoy.Token
	AST              *ahoy.ASTNode
	Errors           []ahoy.ParseError
	SymbolTable      *SymbolTable
	CHeaders         map[string]*ahoy.CHeaderInfo // namespace -> C header info
	CHeaderGlobal    *ahoy.CHeaderInfo            // Global C header imports
	ProgramName      string                       // Program name from declaration (empty if script)
	PackageFiles     map[uri.URI]*PackageFile     // Other files in the same package
	PackageSymbols   *SymbolTable                 // Merged symbol table from all package files
	InferredParams   map[string][]string          // function name -> inferred parameter types

	// funcSignatures caches the signature map inferExpressionType needs. It is
	// rebuilt whenever AST changes, because walking the whole tree for every
	// call expression made diagnostics quadratic on large files.
	funcSignatures    map[string]*FunctionSignature
	funcSignaturesAST *ahoy.ASTNode
	funcSigMu         sync.Mutex

	cIndexOnce     sync.Once
	cFunctionNames map[string]bool
	cSymbolNames   map[string]bool

	semanticOnce     sync.Once
	semanticAbs      []semanticToken
	semanticEncoded  []uint32
	semanticResultID string

	memberOnce  sync.Once
	memberIndex *memberResolver

	blockOnce    sync.Once
	blockMatches map[int]int
}

type PackageFile struct {
	URI           uri.URI
	Content       string
	Lines         []string
	AST           *ahoy.ASTNode
	Symbols       *SymbolTable
	CHeaders      map[string]*ahoy.CHeaderInfo
	CHeaderGlobal *ahoy.CHeaderInfo
	// IsImport distinguishes a package resolved through import from a
	// same-directory sibling of the current program. Duplicate-definition
	// checks apply within a package, not between a program and its imports.
	IsImport bool
}

type Server struct {
	conn            jsonrpc2.Conn
	documents       map[uri.URI]*Document
	mu              sync.RWMutex
	nextIncarnation uint64

	// Parsed imported files are reused between edits. Without this, every
	// keystroke reparses the whole imported engine (tens of thousands of
	// lines) just to rebuild the names already known from the previous edit.
	contextMu    sync.Mutex
	contextCache map[string]*contextFileData

	cHeaderMu           sync.Mutex
	cHeaderCache        map[string]*cHeaderCacheEntry
	cHeaderExtractCache map[string]*cHeaderExtractEntry

	// Editing responsiveness: full revalidation (reparse + package context
	// + whole-program lint + every diagnostic walk) costs hundreds of ms on
	// Bell-sized files, so running it synchronously per keystroke serialises
	// the editor behind each edit and floods Zed with thousands of
	// diagnostics. didChange only records the latest content and replies
	// immediately; the expensive work runs in the background once typing
	// pauses, and stale generations are dropped before publishing.
	debounceMu     sync.Mutex
	debounceTimers map[uri.URI]*time.Timer
	pendingEdits   map[uri.URI]*pendingEdit
	editGen        map[uri.URI]uint64

	lifecycleMu         sync.Mutex
	initialized         bool
	shutdown            bool
	positionEncoding    string
	dynamicWatchedFiles bool
	exitOnce            sync.Once
	exitCh              chan int

	dispatchOnce sync.Once
	requestQueue chan dispatchTask
	activeMu     sync.Mutex
	active       map[string]context.CancelFunc

	analysisOnce    sync.Once
	analysisMu      sync.Mutex
	analysisCond    *sync.Cond
	analysisQueue   []uri.URI
	analysisQueued  map[uri.URI]bool
	analysisActive  map[uri.URI]context.CancelFunc
	analysisFlights map[uri.URI]chan struct{}

	syntaxOnce    sync.Once
	syntaxMu      sync.Mutex
	syntaxCond    *sync.Cond
	syntaxQueue   []uri.URI
	syntaxQueued  map[uri.URI]bool
	syntaxPending map[uri.URI]syntaxTask
	syntaxActive  map[uri.URI]context.CancelFunc

	semanticMu      sync.Mutex
	semanticHistory map[string]int

	workspaceMu    sync.Mutex
	workspaceRoots []string

	programIndexMu    sync.Mutex
	programIndexCache map[string]*programContextIndex

	// Per-file semantic result cache: identical content + identical program
	// context reuses the parsed AST, semantic diagnostics, inferred types,
	// symbol table and C header view (undo/reopen, tab switches, repeated
	// diagnostics requests). Imported files already live in contextCache.
	fileSemanticMu    sync.Mutex
	fileSemanticCache map[string]*fileSemanticEntry
}

// didChangeDebounceDelay is the quiet period after the last edit before the
// language server revalidates.
const didChangeDebounceDelay = 150 * time.Millisecond

// Large files get a slightly longer semantic quiet period; syntax errors are
// still published immediately by the quick pass.
const (
	largeFileDebounceDelay = 300 * time.Millisecond
	largeFileDebounceBytes = 200 * 1024
)

type pendingEdit struct {
	content          string
	version          int32
	gen              uint64
	incarnation      uint64
	positionEncoding string
}

func NewServer(conn jsonrpc2.Conn) *Server {
	return &Server{
		conn:             conn,
		documents:        make(map[uri.URI]*Document),
		debounceTimers:   make(map[uri.URI]*time.Timer),
		pendingEdits:     make(map[uri.URI]*pendingEdit),
		editGen:          make(map[uri.URI]uint64),
		exitCh:           make(chan int, 1),
		requestQueue:     make(chan dispatchTask, 64),
		active:           make(map[string]context.CancelFunc),
		positionEncoding: "utf-16",
		semanticHistory:  make(map[string]int),
	}
}

func (s *Server) Handle(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	// Reply exactly once even when a handler panics after sending its result.
	// ReplyHandler deliberately panics on a missing/double reply, so recovery
	// must not call the replier unconditionally.
	replied := false
	originalReply := reply
	reply = func(ctx context.Context, result interface{}, err error) error {
		if replied {
			return nil
		}
		replied = true
		return originalReply(ctx, result, err)
	}
	defer func() {
		if r := recover(); r != nil {
			debugf("PANIC in handler %s: %v", req.Method(), r)
			if !replied {
				_ = reply(ctx, nil, jsonrpc2.Errorf(-32603, "internal error: %v", r))
			}
		}
	}()

	if debugEnabled {
		debugf("Handling request: %s", req.Method())
	}

	switch req.Method() {
	case protocol.MethodInitialize:
		return s.handleInitialize(ctx, reply, req)
	case protocol.MethodInitialized:
		s.lifecycleMu.Lock()
		s.initialized = true
		s.lifecycleMu.Unlock()
		if err := reply(ctx, nil, nil); err != nil {
			return err
		}
		if s.dynamicWatchedFiles && s.conn != nil {
			go s.registerWatchedFiles()
		}
		return nil
	case protocol.MethodShutdown:
		s.lifecycleMu.Lock()
		s.shutdown = true
		s.lifecycleMu.Unlock()
		return reply(ctx, nil, nil)
	case protocol.MethodExit:
		if err := reply(ctx, nil, nil); err != nil {
			return err
		}
		s.lifecycleMu.Lock()
		clean := s.shutdown
		s.lifecycleMu.Unlock()
		code := 0
		if !clean {
			code = 1
		}
		s.exitOnce.Do(func() { s.exitCh <- code })
		return nil
	case protocol.MethodTextDocumentDidOpen:
		return s.handleDidOpen(ctx, reply, req)
	case protocol.MethodTextDocumentDidChange:
		return s.handleDidChange(ctx, reply, req)
	case protocol.MethodTextDocumentDidSave:
		return s.handleDidSave(ctx, reply, req)
	case protocol.MethodWorkspaceDidChangeWatchedFiles:
		return s.handleDidChangeWatchedFiles(ctx, reply, req)
	case protocol.MethodWorkspaceDidChangeConfiguration:
		return s.handleDidChangeConfiguration(ctx, reply, req)
	case protocol.MethodWorkspaceDidChangeWorkspaceFolders:
		return s.handleDidChangeWorkspaceFolders(ctx, reply, req)
	case protocol.MethodTextDocumentDidClose:
		return s.handleDidClose(ctx, reply, req)
	case protocol.MethodTextDocumentCompletion:
		return s.handleCompletion(ctx, reply, req)
	case protocol.MethodTextDocumentDefinition:
		return s.handleDefinition(ctx, reply, req)
	case protocol.MethodTextDocumentHover:
		return s.handleHover(ctx, reply, req)
	case protocol.MethodTextDocumentSignatureHelp:
		return s.handleSignatureHelp(ctx, reply, req)
	case protocol.MethodTextDocumentFoldingRange:
		return s.handleFoldingRange(ctx, reply, req)
	case protocol.MethodTextDocumentDocumentHighlight:
		return s.handleDocumentHighlight(ctx, reply, req)
	case "textDocument/selectionRange":
		return s.handleSelectionRange(ctx, reply, req)
	case protocol.MethodWorkspaceSymbol:
		return s.handleWorkspaceSymbol(ctx, reply, req)
	case protocol.MethodTextDocumentPrepareCallHierarchy:
		return s.handlePrepareCallHierarchy(ctx, reply, req)
	case protocol.MethodCallHierarchyIncomingCalls:
		return s.handleCallHierarchyIncoming(ctx, reply, req)
	case protocol.MethodCallHierarchyOutgoingCalls:
		return s.handleCallHierarchyOutgoing(ctx, reply, req)
	case protocol.MethodTextDocumentDocumentSymbol:
		return s.handleDocumentSymbol(ctx, reply, req)
	case protocol.MethodTextDocumentCodeAction:
		return s.handleCodeAction(ctx, reply, req)
	case protocol.MethodTextDocumentReferences:
		return s.handleReferences(ctx, reply, req)
	case protocol.MethodTextDocumentPrepareRename:
		return s.handlePrepareRename(ctx, reply, req)
	case protocol.MethodTextDocumentRename:
		return s.handleRename(ctx, reply, req)
	case protocol.MethodTextDocumentTypeDefinition:
		return s.handleTypeDefinition(ctx, reply, req)
	case protocol.MethodTextDocumentDeclaration:
		return s.handleDeclaration(ctx, reply, req)
	case protocol.MethodTextDocumentFormatting:
		return s.handleFormatting(ctx, reply, req)
	case protocol.MethodTextDocumentRangeFormatting:
		return s.handleRangeFormatting(ctx, reply, req)
	case protocol.MethodTextDocumentOnTypeFormatting:
		return s.handleOnTypeFormatting(ctx, reply, req)
	case protocol.MethodCompletionItemResolve:
		return s.handleCompletionResolve(ctx, reply, req)
	case "textDocument/diagnostic":
		return s.handlePullDiagnostic(ctx, reply, req)
	case "workspace/diagnostic":
		return s.handleWorkspaceDiagnostic(ctx, reply, req)
	case "textDocument/inlayHint":
		return s.handleInlayHint(ctx, reply, req)
	case "textDocument/semanticTokens/full":
		return s.handleSemanticTokensFull(ctx, reply, req)
	case "textDocument/semanticTokens/range":
		return s.handleSemanticTokensRange(ctx, reply, req)
	case "textDocument/semanticTokens/delta":
		return s.handleSemanticTokensDelta(ctx, reply, req)
	default:
		return reply(ctx, nil, jsonrpc2.ErrMethodNotFound)
	}
}

func (s *Server) handleInitialize(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.InitializeParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in server.go: %v", err)
		return reply(ctx, nil, nil)
	}

	var rawCapabilities struct {
		Capabilities struct {
			General struct {
				PositionEncodings []string `json:"positionEncodings"`
			} `json:"general"`
			Workspace struct {
				DidChangeWatchedFiles struct {
					DynamicRegistration bool `json:"dynamicRegistration"`
				} `json:"didChangeWatchedFiles"`
			} `json:"workspace"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(req.Params(), &rawCapabilities)
	s.dynamicWatchedFiles = rawCapabilities.Capabilities.Workspace.DidChangeWatchedFiles.DynamicRegistration
	s.positionEncoding = "utf-16"
	for _, encoding := range rawCapabilities.Capabilities.General.PositionEncodings {
		if encoding == "utf-8" {
			s.positionEncoding = "utf-8"
			break
		}
	}

	s.workspaceMu.Lock()
	s.workspaceRoots = s.workspaceRoots[:0]
	if params.RootURI != "" {
		s.addWorkspaceRoot(string(params.RootURI))
	}
	for _, folder := range params.WorkspaceFolders {
		s.addWorkspaceRoot(string(folder.URI))
	}
	s.workspaceMu.Unlock()

	result := protocol.InitializeResult{
		Capabilities: protocol.ServerCapabilities{
			TextDocumentSync: protocol.TextDocumentSyncOptions{
				OpenClose: true,
				Change:    protocol.TextDocumentSyncKindIncremental,
				Save:      &protocol.SaveOptions{IncludeText: true},
			},
			CompletionProvider: &protocol.CompletionOptions{
				ResolveProvider:   true,
				TriggerCharacters: []string{".", ":", "\"", "/"},
			},
			SignatureHelpProvider: &protocol.SignatureHelpOptions{
				TriggerCharacters: []string{"(", "|"},
			},
			DefinitionProvider:        true,
			TypeDefinitionProvider:    true,
			DeclarationProvider:       true,
			HoverProvider:             true,
			DocumentSymbolProvider:    true,
			DocumentHighlightProvider: true,
			FoldingRangeProvider:      true,
			SelectionRangeProvider:    true,
			WorkspaceSymbolProvider:   &protocol.WorkspaceSymbolOptions{},
			CallHierarchyProvider:     true,
			ReferencesProvider:        true,
			Workspace: &protocol.ServerCapabilitiesWorkspace{
				WorkspaceFolders: &protocol.ServerCapabilitiesWorkspaceFolders{Supported: true, ChangeNotifications: true},
			},
			RenameProvider: protocol.RenameOptions{
				PrepareProvider: true,
			},
			DocumentFormattingProvider:      true,
			DocumentRangeFormattingProvider: true,
			DocumentOnTypeFormattingProvider: &protocol.DocumentOnTypeFormattingOptions{
				FirstTriggerCharacter: "$",
				MoreTriggerCharacter:  []string{"\n"},
			},
			CodeActionProvider: protocol.CodeActionOptions{
				CodeActionKinds: []protocol.CodeActionKind{
					protocol.QuickFix,
					protocol.Refactor,
				},
			},
		},
		ServerInfo: &protocol.ServerInfo{
			Name:    "ahoy-lsp",
			Version: "0.3.0",
		},
	}

	// Marshal to JSON to add custom fields
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return reply(ctx, result, nil)
	}

	// Add inlayHintProvider capability
	var resultMap map[string]interface{}
	if err := json.Unmarshal(resultJSON, &resultMap); err != nil {
		return reply(ctx, result, nil)
	}

	if capabilities, ok := resultMap["capabilities"].(map[string]interface{}); ok {
		capabilities["positionEncoding"] = s.positionEncoding
		capabilities["inlayHintProvider"] = map[string]interface{}{"resolveProvider": false}
		capabilities["semanticTokensProvider"] = semanticTokensProviderCapability()
		capabilities["diagnosticProvider"] = map[string]interface{}{
			"identifier":            "ahoy",
			"interFileDependencies": true,
			"workspaceDiagnostics":  true,
		}
	}

	return reply(ctx, resultMap, nil)
}

func (s *Server) handleDidClose(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidCloseTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in server.go: %v", err)
		return reply(ctx, nil, nil)
	}

	// Cancel any pending debounced revalidation for the closed document.
	s.debounceMu.Lock()
	if timer, ok := s.debounceTimers[params.TextDocument.URI]; ok {
		timer.Stop()
		delete(s.debounceTimers, params.TextDocument.URI)
	}
	delete(s.pendingEdits, params.TextDocument.URI)
	s.debounceMu.Unlock()
	s.cancelAnalysis(params.TextDocument.URI)
	s.cancelSyntaxPass(params.TextDocument.URI)

	s.mu.Lock()
	// Published documents are immutable snapshots. Removing the map entry is
	// enough; mutating the old snapshot here would race in-flight requests.
	delete(s.documents, params.TextDocument.URI)
	s.mu.Unlock()

	// Send empty diagnostics to clear them in the editor
	s.conn.Notify(ctx, protocol.MethodTextDocumentPublishDiagnostics, protocol.PublishDiagnosticsParams{
		URI:         params.TextDocument.URI,
		Diagnostics: []protocol.Diagnostic{},
	})

	return reply(ctx, nil, nil)
}

func (s *Server) getDocument(docURI uri.URI) *Document {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.documents[docURI]
}

// extractCHeaderInfo walks the AST and extracts C header import information
func extractCHeaderInfo(ast *ahoy.ASTNode) (map[string]*ahoy.CHeaderInfo, *ahoy.CHeaderInfo) {
	return extractCHeaderInfoWithURI(ast, "")
}

// extractCHeaderInfoWithURI walks the AST and extracts C header import information
// with path resolution relative to the document URI. Server-backed callers use
// the cached method below.
func extractCHeaderInfoWithURI(ast *ahoy.ASTNode, docURI uri.URI) (map[string]*ahoy.CHeaderInfo, *ahoy.CHeaderInfo) {
	return extractCHeaderInfoWithLoader(ast, docURI, ahoy.ParseCHeader)
}

func (s *Server) extractCHeaderInfoWithURI(ast *ahoy.ASTNode, docURI uri.URI) (map[string]*ahoy.CHeaderInfo, *ahoy.CHeaderInfo) {
	if headers, global, ok := s.cachedCHeaderExtraction(ast, docURI); ok {
		return headers, global
	}
	headers, global := extractCHeaderInfoWithLoader(ast, docURI, s.loadCHeader)
	s.rememberCHeaderExtraction(ast, docURI, headers, global)
	return headers, global
}

func extractCHeaderInfoWithLoader(ast *ahoy.ASTNode, docURI uri.URI, load func(string) (*ahoy.CHeaderInfo, error)) (map[string]*ahoy.CHeaderInfo, *ahoy.CHeaderInfo) {
	cHeaders := make(map[string]*ahoy.CHeaderInfo)
	cHeaderGlobal := &ahoy.CHeaderInfo{
		Functions: make(map[string]*ahoy.CFunction),
		Enums:     make(map[string]*ahoy.CEnum),
		Defines:   make(map[string]*ahoy.CDefine),
		Structs:   make(map[string]*ahoy.CStruct),
		Typedefs:  make(map[string]*ahoy.CTypedef),
	}

	if ast == nil {
		return cHeaders, cHeaderGlobal
	}

	// Get document directory for relative path resolution
	var docDir string
	if docURI != "" {
		docPath := string(docURI)
		if strings.HasPrefix(docPath, "file://") {
			docPath = docPath[7:]
		}
		docDir = filepath.Dir(docPath)
	}

	// Walk through top-level nodes looking for imports
	for _, child := range ast.Children {
		if child.Type == ahoy.NODE_IMPORT_STATEMENT {
			path := child.Value
			namespace := child.DataType // namespace stored in DataType field

			// Only process .h files
			if !strings.HasSuffix(path, ".h") {
				continue
			}

			// Resolve relative paths
			resolvedPath := path
			if docDir != "" && !filepath.IsAbs(path) {
				resolvedPath = filepath.Join(docDir, path)
				resolvedPath = filepath.Clean(resolvedPath)
			}

			// Parse the C header
			headerInfo, err := load(resolvedPath)
			if err != nil {
				debugf("Failed to parse C header %s (resolved: %s): %v", path, resolvedPath, err)
				continue
			}

			if namespace != "" {
				// Store with namespace
				cHeaders[namespace] = headerInfo
				debugf("Loaded C header %s with namespace '%s': %d functions, %d enums, %d structs",
					resolvedPath, namespace, len(headerInfo.Functions), len(headerInfo.Enums), len(headerInfo.Structs))
			} else {
				// Merge into global
				for name, fn := range headerInfo.Functions {
					cHeaderGlobal.Functions[name] = fn
				}
				for name, enum := range headerInfo.Enums {
					cHeaderGlobal.Enums[name] = enum
				}
				for name, def := range headerInfo.Defines {
					cHeaderGlobal.Defines[name] = def
				}
				for name, str := range headerInfo.Structs {
					cHeaderGlobal.Structs[name] = str
				}
				for name, td := range headerInfo.Typedefs {
					cHeaderGlobal.Typedefs[name] = td
				}
				if headerInfo.FuncPtrTypedefs != nil {
					if cHeaderGlobal.FuncPtrTypedefs == nil {
						cHeaderGlobal.FuncPtrTypedefs = make(map[string]*ahoy.CFuncPtrTypedef)
					}
					for name, td := range headerInfo.FuncPtrTypedefs {
						cHeaderGlobal.FuncPtrTypedefs[name] = td
					}
				}
				debugf("Loaded C header %s globally: %d functions, %d enums, %d structs",
					resolvedPath, len(headerInfo.Functions), len(headerInfo.Enums), len(headerInfo.Structs))
			}
		}
	}

	return cHeaders, cHeaderGlobal
}

// extractProgramName gets the program name from a program declaration
func extractProgramName(ast *ahoy.ASTNode) string {
	if ast == nil {
		return ""
	}

	for _, child := range ast.Children {
		if child.Type == ahoy.NODE_PROGRAM_DECLARATION {
			return child.Value
		}
	}

	return ""
}

// revalidateWithProgramNames runs the semantic checks with the names the
// program's other files declare.
//
// The document is first parsed with ParseSyntaxWithPath, which knows only this
// file and deliberately does not run the semantic checks. Those checks would
// report every function or constant declared in a sibling file or an imported
// package as undefined, and generating suggestions for thousands of names is
// the most expensive part of a full parse. loadPackageFiles has already parsed
// those files; passing their declared names to ParseLintWithPathInProgram is the
// same thing the compiler's -lint does for a whole program.
func (s *Server) revalidateWithProgramNames(doc *Document) {
	s.revalidateWithProgramNamesContext(context.Background(), doc)
}

func (s *Server) revalidateWithProgramNamesContext(ctx context.Context, doc *Document) {
	if doc == nil || doc.AST == nil || len(doc.Tokens) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	filePath := strings.TrimPrefix(string(doc.URI), "file://")

	// A single-file program (or a script) has no external names to add.
	if len(doc.PackageFiles) == 0 {
		doc.AST, doc.Errors = ahoy.ParseLintWithPathContext(ctx, doc.Tokens, filePath)
		return
	}

	names := ahoy.DeclaredNames(doc.AST)
	methodASTs := []*ahoy.ASTNode{doc.AST}
	for _, pkgFile := range doc.PackageFiles {
		if pkgFile.AST != nil {
			names = append(names, ahoy.DeclaredNames(pkgFile.AST)...)
			methodASTs = append(methodASTs, pkgFile.AST)
		}
	}

	programStructs := ahoy.CollectStructs(methodASTs...)
	programEnums := ahoy.CollectEnums(methodASTs...)
	programFunctions := ahoy.CollectFunctions(methodASTs...)
	doc.AST, doc.Errors = ahoy.ParseLintWithPathInProgramTypesContext(ctx, doc.Tokens, filePath, names, ahoy.CollectMethods(methodASTs...), programStructs, programEnums, programFunctions)
}

// mergeSymbolTable merges symbols from src into dst. Child scopes are cloned as
// child scopes of dst: flattening them into dst's symbol map, as this used to,
// discards function scoping, so a variable declared in one function shadowed a
// same-named local of another regardless of position.
func mergeSymbolTable(dst *Scope, src *Scope) {
	if src == nil || dst == nil {
		return
	}

	// Copy the source scope's own symbols into dst
	for name, symbol := range src.Symbols {
		existingSymbol, exists := dst.Symbols[name]

		// For functions, we want to detect duplicates, so we keep the FIRST one
		// but log when we encounter duplicates for debugging
		if exists {
			// If both are functions and from different files/lines, this is a duplicate
			if symbol.Kind == SymbolKindFunction && existingSymbol.Kind == SymbolKindFunction {
				if symbol.File != existingSymbol.File || symbol.Line != existingSymbol.Line {
					debugf("[MergeSymbols] Duplicate function %s found: existing=%s:%d, new=%s:%d",
						name, existingSymbol.File, existingSymbol.Line, symbol.File, symbol.Line)
					// Keep the existing one (from current file), but we've logged the duplicate
				}
			}
			debugf("[MergeSymbols] Skipped duplicate symbol %s (already exists)", name)
		} else {
			dst.Symbols[name] = symbol
			debugf("[MergeSymbols] Added symbol %s (kind=%d, file=%s, line=%d)", name, symbol.Kind, symbol.File, symbol.Line)
		}
	}

	// Clone child scopes, keeping their line ranges so lookups by position can
	// still find the innermost scope.
	for _, srcChild := range src.Children {
		if srcChild == nil {
			continue
		}
		child := &Scope{
			Parent:    dst,
			Symbols:   make(map[string]*Symbol),
			StartLine: srcChild.StartLine,
			EndLine:   srcChild.EndLine,
		}
		dst.Children = append(dst.Children, child)
		mergeSymbolTable(child, srcChild)
	}
	dst.childrenIndex = append([]*Scope(nil), dst.Children...)
	sort.SliceStable(dst.childrenIndex, func(i, j int) bool {
		if dst.childrenIndex[i].StartLine != dst.childrenIndex[j].StartLine {
			return dst.childrenIndex[i].StartLine < dst.childrenIndex[j].StartLine
		}
		return dst.childrenIndex[i].EndLine < dst.childrenIndex[j].EndLine
	})
}
