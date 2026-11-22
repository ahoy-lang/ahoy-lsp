package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// Debounced revalidation for textDocument/didChange.
//
// Full revalidation (reparse + package context + whole-program lint + every
// diagnostic walk) costs hundreds of milliseconds on Bell-sized files
// (editor/main.ahoy is ~21k lines / ~750KB), so running it synchronously per
// keystroke serialises the editor behind each edit and floods Zed with
// thousands of diagnostics, which freezes the editor and can crash it when
// the errors/warnings panel renders that many rows.
//
// Instead didChange only records the latest content and replies immediately;
// the expensive work runs in the background once typing pauses, and stale
// generations are dropped before doing work and again before publishing.

func (s *Server) handleDidChange(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidChangeTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugLog.Printf("Failed to unmarshal params in server.go: %v", err)
		return reply(ctx, nil, nil)
	}

	debugLog.Printf("DidChange: %s", params.TextDocument.URI)

	if len(params.ContentChanges) == 0 {
		return reply(ctx, nil, nil)
	}
	newContent := params.ContentChanges[0].Text
	newVersion := params.TextDocument.Version
	docURI := params.TextDocument.URI

	// Safety check: prevent extremely large files from causing issues
	if len(newContent) > maxDocumentBytes {
		debugLog.Printf("File too large after change, skipping reparse: %d bytes", len(newContent))
		return reply(ctx, nil, nil)
	}

	// The document must have been opened first.
	s.mu.RLock()
	_, known := s.documents[docURI]
	s.mu.RUnlock()
	if !known {
		return reply(ctx, nil, fmt.Errorf("document not found"))
	}

	// Publish the new text immediately. Full revalidation is debounced, but
	// completion/definition/hover must see the characters the user just
	// typed: otherwise `math.` is answered against the previous line and the
	// dot-completion path never triggers (the old code returned the generic
	// every-name list, or nothing at all, until the debounce elapsed).
	s.applyTextChange(docURI, newContent, newVersion)

	delay := didChangeDebounceDelay
	if len(newContent) > largeFileDebounceBytes {
		delay = largeFileDebounceDelay
	}
	s.scheduleFullPass(docURI, newContent, newVersion, delay)
	return reply(ctx, nil, nil)
}

// applyTextChange swaps in the latest editor text without touching the AST or
// symbol tables. The parse stays at the last good generation until runFullPass
// completes, so requests during the debounce window get current text plus the
// previous semantic model instead of stale text and a wrong completion mode.
func (s *Server) applyTextChange(docURI uri.URI, content string, version int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.documents[docURI]
	if cur == nil {
		return
	}
	next := &Document{
		URI:               cur.URI,
		Content:           content,
		Lines:             strings.Split(content, "\n"),
		Version:           version,
		Tokens:            cur.Tokens,
		AST:               cur.AST,
		Errors:            cur.Errors,
		SymbolTable:       cur.SymbolTable,
		CHeaders:          cur.CHeaders,
		CHeaderGlobal:     cur.CHeaderGlobal,
		ProgramName:       cur.ProgramName,
		PackageFiles:      cur.PackageFiles,
		PackageSymbols:    cur.PackageSymbols,
		InferredParams:    cur.InferredParams,
		funcSignatures:    cur.funcSignatures,
		funcSignaturesAST: cur.funcSignaturesAST,
	}
	s.documents[docURI] = next
}

// scheduleFullPass records the latest edit and (re)starts the debounce
// timer. Only the latest generation ever runs; superseded ones are dropped.
func (s *Server) scheduleFullPass(docURI uri.URI, content string, version int32, delay time.Duration) {
	s.debounceMu.Lock()
	defer s.debounceMu.Unlock()
	if s.pendingEdits == nil {
		s.pendingEdits = make(map[uri.URI]*pendingEdit)
	}
	if s.debounceTimers == nil {
		s.debounceTimers = make(map[uri.URI]*time.Timer)
	}
	if s.editGen == nil {
		s.editGen = make(map[uri.URI]uint64)
	}
	s.editGen[docURI]++
	gen := s.editGen[docURI]
	s.pendingEdits[docURI] = &pendingEdit{content: content, version: version, gen: gen}
	if timer, ok := s.debounceTimers[docURI]; ok {
		timer.Stop()
	}
	s.debounceTimers[docURI] = time.AfterFunc(delay, func() {
		s.runFullPass(docURI, gen)
	})
}

// runFullPass performs the expensive revalidation for the latest pending
// edit in the background. Stale generations are dropped before doing work
// and again before publishing.
func (s *Server) runFullPass(docURI uri.URI, gen uint64) {
	defer func() {
		if r := recover(); r != nil {
			debugLog.Printf("PANIC in background revalidate %s: %v", docURI, r)
		}
	}()

	s.debounceMu.Lock()
	pe, ok := s.pendingEdits[docURI]
	if !ok || pe.gen != gen {
		s.debounceMu.Unlock()
		return
	}
	delete(s.pendingEdits, docURI)
	delete(s.debounceTimers, docURI)
	newContent, newVersion := pe.content, pe.version
	s.debounceMu.Unlock()

	debugLog.Printf("Background revalidate: %s", docURI)

	// Build the new document off-lock so concurrent readers see the last
	// good version until the swap.
	newDoc := &Document{
		URI:     docURI,
		Content: newContent,
		Lines:   strings.Split(newContent, "\n"),
		Version: newVersion,
	}

	debugLog.Printf("Content size: %d bytes", len(newContent))

	// Reparse - handle panics gracefully with timeout
	parseSuccess := false
	parseDone := make(chan bool, 1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				// Parser panicked - create error diagnostic
				debugLog.Printf("Parser panic on change: %v", r)
				newDoc.Errors = []ahoy.ParseError{
					{
						Line:    1,
						Column:  1,
						Message: fmt.Sprintf("Parser error: %v", r),
					},
				}
				newDoc.AST = nil
				newDoc.Tokens = nil
			}
			parseDone <- true
		}()

		// Tokenize and parse
		newDoc.Tokens = ahoy.Tokenize(newDoc.Content)
		debugLog.Printf("Tokenized on change: %d tokens", len(newDoc.Tokens))
		// Convert URI to file path for relative import resolution
		filePath := string(newDoc.URI)
		if strings.HasPrefix(filePath, "file://") {
			filePath = strings.TrimPrefix(filePath, "file://")
		}
		newDoc.AST, newDoc.Errors = ahoy.ParseSyntaxWithPath(newDoc.Tokens, filePath)
		debugLog.Printf("Parsed (syntax) on change: %d errors", len(newDoc.Errors))
		parseSuccess = true
	}()

	// Wait for parsing with timeout
	select {
	case <-parseDone:
		if !parseSuccess {
			debugLog.Printf("Parsing failed on change")
		} else {
			debugLog.Printf("Parsing completed on change")
		}
	case <-time.After(requestTimeout):
		debugLog.Printf("Parser timeout on change after 5 seconds!")
		newDoc.Errors = []ahoy.ParseError{
			{
				Line:    1,
				Column:  1,
				Message: "Parser timeout - file may be too complex",
			},
		}
		newDoc.AST = nil
		newDoc.Tokens = nil
	}

	// Rebuild symbol table - only if AST exists (mirrors handleDidOpen,
	// including inferred return types so hover/completion agree with open).
	if newDoc.AST != nil {
		// Infer parameter types first
		newDoc.InferredParams = inferParameterTypes(newDoc.AST, newDoc)
		inferredReturns := resolveAllInferReturnTypes(newDoc.AST, newDoc)
		newDoc.SymbolTable = BuildSymbolTableWithFile(newDoc.AST, string(newDoc.URI), newDoc.InferredParams)
		newDoc.SymbolTable.Doc = newDoc // Set document reference
		newDoc.SymbolTable.InferredReturns = inferredReturns
		// Extract C header imports
		newDoc.CHeaders, newDoc.CHeaderGlobal = extractCHeaderInfoWithURI(newDoc.AST, newDoc.URI)

		// Carry over the program name; sibling/import context is rebuilt
		// from scratch by loadPackageFiles below.
		newDoc.ProgramName = extractProgramName(newDoc.AST)

		// Reload the program context. Sibling files only join when
		// there is a program declaration, but imports apply to
		// headerless library files too.
		s.loadPackageFiles(newDoc)
		s.revalidateWithProgramNames(newDoc)
	} else {
		newDoc.SymbolTable = NewSymbolTable()
		newDoc.CHeaders = make(map[string]*ahoy.CHeaderInfo)
		newDoc.CHeaderGlobal = &ahoy.CHeaderInfo{
			Functions: make(map[string]*ahoy.CFunction),
			Enums:     make(map[string]*ahoy.CEnum),
			Defines:   make(map[string]*ahoy.CDefine),
			Structs:   make(map[string]*ahoy.CStruct),
			Typedefs:  make(map[string]*ahoy.CTypedef),
		}
	}

	// A newer edit may have arrived while we worked; its generation owns
	// the next pass, so drop this stale result instead of publishing it.
	s.debounceMu.Lock()
	if newer, ok := s.pendingEdits[docURI]; ok && newer.gen != gen {
		s.debounceMu.Unlock()
		debugLog.Printf("Dropping superseded background pass for %s", docURI)
		return
	}
	s.debounceMu.Unlock()

	// Swap under lock. If a newer version already landed, drop this stale
	// result instead of overwriting it.
	s.mu.Lock()
	current := s.documents[docURI]
	if current == nil {
		// Document closed while we processed; publish nothing.
		s.mu.Unlock()
		return
	}
	if newVersion < current.Version {
		debugLog.Printf("Dropping stale background pass v%d (current v%d)", newVersion, current.Version)
		s.mu.Unlock()
		return
	}
	// Replace the map entry. Do not mutate the old document: requests may
	// still hold that snapshot, and its AST/symbol table are shared with the
	// edit-time snapshots created by applyTextChange. GC reclaims it once the
	// in-flight handlers finish.
	s.documents[docURI] = newDoc
	s.mu.Unlock()

	// Send diagnostics (never hold locks across Notify; never crash the server).
	func() {
		defer func() {
			if r := recover(); r != nil {
				debugLog.Printf("PANIC publishing diagnostics %s: %v", docURI, r)
			}
		}()
		s.publishDiagnostics(context.Background(), newDoc)
	}()
}
