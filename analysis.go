package main

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"

	"ahoy"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func emptyCHeaderGlobal() *ahoy.CHeaderInfo {
	return &ahoy.CHeaderInfo{
		Functions: make(map[string]*ahoy.CFunction),
		Enums:     make(map[string]*ahoy.CEnum),
		Defines:   make(map[string]*ahoy.CDefine),
		Structs:   make(map[string]*ahoy.CStruct),
		Typedefs:  make(map[string]*ahoy.CTypedef),
	}
}

func newDocumentSnapshot(docURI uri.URI, content string, version int32, incarnation uint64) *Document {
	return &Document{
		URI:              docURI,
		Content:          content,
		Lines:            strings.Split(content, "\n"),
		Version:          version,
		ModelVersion:     -1,
		Incarnation:      incarnation,
		PositionEncoding: "utf-16",
		SymbolTable:      NewSymbolTable(),
		CHeaders:         make(map[string]*ahoy.CHeaderInfo),
		CHeaderGlobal:    emptyCHeaderGlobal(),
	}
}

// handleDidOpen records the editor text and acknowledges immediately. Full
// analysis is scheduled as latest-wins background work, so the transport can
// keep serving completion, edits, and cancellation while a large file loads.
func (s *Server) handleDidOpen(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidOpenTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	if lang := string(params.TextDocument.LanguageID); lang != "" && lang != "ahoy" {
		return reply(ctx, nil, nil)
	}
	lower := strings.ToLower(string(params.TextDocument.URI))
	for _, suffix := range []string{".h", ".c", ".hpp", ".cpp", ".cc", ".cxx"} {
		if strings.HasSuffix(lower, suffix) {
			return reply(ctx, nil, nil)
		}
	}
	if len(params.TextDocument.Text) > maxDocumentBytes {
		return reply(ctx, nil, nil)
	}

	s.mu.Lock()
	s.nextIncarnation++
	incarnation := s.nextIncarnation
	doc := newDocumentSnapshot(params.TextDocument.URI, params.TextDocument.Text, params.TextDocument.Version, incarnation)
	doc.PositionEncoding = s.positionEncoding
	doc.WorkspaceRoot = s.workspaceRootFor(doc)
	s.documents[doc.URI] = doc
	s.mu.Unlock()
	s.scheduleSyntaxPass(doc.URI, doc.Content, doc.Version, incarnation, doc.PositionEncoding)
	s.scheduleFullPass(doc.URI, doc.Content, doc.Version, 0)
	return reply(ctx, nil, nil)
}

// analyzeDocument builds a complete immutable snapshot off-lock. It is shared
// by didOpen and debounced edits so the two paths cannot drift.
type fileSemanticEntry struct {
	key             string
	programName     string
	tokens          []ahoy.Token
	ast             *ahoy.ASTNode
	errors          []ahoy.ParseError
	inferredParams  map[string][]string
	inferredReturns map[string][]string
	symbolTable     *SymbolTable
	cHeaders        map[string]*ahoy.CHeaderInfo
	cHeaderGlobal   *ahoy.CHeaderInfo
}

func (s *Server) fileSemanticKey(doc *Document, filePath string, index *programContextIndex) string {
	h := fnv.New64a()
	h.Write([]byte(filePath))
	h.Write([]byte{0})
	h.Write([]byte(doc.PositionEncoding))
	h.Write([]byte{0})
	h.Write([]byte(doc.WorkspaceRoot))
	h.Write([]byte{0})
	if index != nil {
		fmt.Fprintf(h, "%p", index)
	} else {
		h.Write([]byte("nocontext"))
	}
	h.Write([]byte{0})
	h.Write([]byte(doc.Content))
	return fmt.Sprintf("%x", h.Sum64())
}

func (s *Server) getFileSemantic(key string) *fileSemanticEntry {
	s.fileSemanticMu.Lock()
	defer s.fileSemanticMu.Unlock()
	if s.fileSemanticCache == nil {
		return nil
	}
	e := s.fileSemanticCache[key]
	if e == nil {
		return nil
	}
	return e
}

func (s *Server) putFileSemantic(e *fileSemanticEntry) {
	if e == nil || e.ast == nil {
		return
	}
	s.fileSemanticMu.Lock()
	if s.fileSemanticCache == nil {
		s.fileSemanticCache = make(map[string]*fileSemanticEntry)
	}
	if len(s.fileSemanticCache) >= maxCachedContextFiles {
		for k := range s.fileSemanticCache {
			delete(s.fileSemanticCache, k)
			break
		}
	}
	s.fileSemanticCache[e.key] = e
	s.fileSemanticMu.Unlock()
}

// analyzeDocument builds a complete immutable snapshot off-lock. It is shared
// by didOpen and debounced edits so the two paths cannot drift.
func (s *Server) analyzeDocument(ctx context.Context, doc *Document) {
	if ctx == nil {
		ctx = context.Background()
	}
	tokens, lexicalErrors := ahoy.TokenizeWithDiagnostics(doc.Content)
	doc.Tokens = tokens
	filePath, _ := documentPath(doc)
	header := ahoy.ScanProgramHeader(tokens)
	doc.ProgramName = header.ProgramName

	// Resolve imports before parsing semantics. This replaces the old
	// syntax-parse + lint-parse pair with one full parse of the current file.
	s.discoverPackageFiles(doc, header.Imports)
	var index *programContextIndex
	if len(doc.PackageFiles) > 0 {
		index = s.programContextFor(doc)
	}

	// Per-file semantic cache: same content + same import/sibling context
	// and the same file path/encoding. Covers undo/redo/reopen and repeated
	// analysis requests without re-parsing or re-running semantic checks.
	semKey := s.fileSemanticKey(doc, filePath, index)
	if cached := s.getFileSemantic(semKey); cached != nil {
		doc.ProgramName = cached.programName
		doc.Tokens = cached.tokens
		doc.AST = cached.ast
		doc.Errors = cached.errors
		doc.InferredParams = cached.inferredParams
		if cached.symbolTable != nil {
			stCopy := *cached.symbolTable
			stCopy.Doc = doc
			stCopy.InferredReturns = cached.inferredReturns
			doc.SymbolTable = &stCopy
		}
		doc.CHeaders = cached.cHeaders
		doc.CHeaderGlobal = cached.cHeaderGlobal
		if doc.CHeaderGlobal == nil {
			doc.CHeaderGlobal = emptyCHeaderGlobal()
		}
		s.mergePackageSymbols(doc)
		doc.ModelVersion = doc.Version
		return
	}

	if len(doc.PackageFiles) == 0 {
		doc.AST, doc.Errors = ahoy.ParseLintWithPathContext(ctx, tokens, filePath)
	} else {
		doc.AST, doc.Errors = ahoy.ParseLintWithPathInProgramTypesContext(ctx, tokens, filePath, index.names, index.methods, index.structs, index.enums, index.functions)
	}
	doc.Errors = append(lexicalErrors, doc.Errors...)
	if ctx.Err() != nil || doc.AST == nil {
		doc.AST = nil
		doc.Tokens = nil
		doc.SymbolTable = NewSymbolTable()
		doc.CHeaders = make(map[string]*ahoy.CHeaderInfo)
		doc.CHeaderGlobal = emptyCHeaderGlobal()
		return
	}

	doc.InferredParams = inferParameterTypes(doc.AST, doc)
	inferredReturns := resolveAllInferReturnTypes(doc.AST, doc)
	doc.SymbolTable = BuildSymbolTableWithFile(doc.AST, string(doc.URI), doc.InferredParams)
	doc.SymbolTable.Doc = doc
	doc.SymbolTable.InferredReturns = inferredReturns
	doc.CHeaders, doc.CHeaderGlobal = s.extractCHeaderInfoWithURI(doc.AST, doc.URI)
	if doc.CHeaderGlobal == nil {
		doc.CHeaderGlobal = emptyCHeaderGlobal()
	}
	if ctx.Err() == nil {
		stSnapshot := *doc.SymbolTable
		stSnapshot.Doc = nil
		s.putFileSemantic(&fileSemanticEntry{
			key:             semKey,
			programName:     doc.ProgramName,
			tokens:          doc.Tokens,
			ast:             doc.AST,
			errors:          doc.Errors,
			inferredParams:  doc.InferredParams,
			inferredReturns: inferredReturns,
			symbolTable:     &stSnapshot,
			cHeaders:        doc.CHeaders,
			cHeaderGlobal:   doc.CHeaderGlobal,
		})
	}
	s.mergePackageSymbols(doc)
	doc.ModelVersion = doc.Version
}
