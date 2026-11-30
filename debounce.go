package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// didChange only records the latest editor text and acknowledges immediately.
// A bounded, latest-edit-wins scheduler performs the expensive analysis after
// typing pauses. Published Document values are immutable snapshots.

func (s *Server) handleDidChange(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params struct {
		TextDocument   protocol.VersionedTextDocumentIdentifier `json:"textDocument"`
		ContentChanges []contentChange                          `json:"contentChanges"`
	}
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	if len(params.ContentChanges) == 0 {
		return reply(ctx, nil, nil)
	}
	newVersion := params.TextDocument.Version
	docURI := params.TextDocument.URI
	s.mu.RLock()
	doc := s.documents[docURI]
	if doc == nil {
		s.mu.RUnlock()
		return reply(ctx, nil, nil)
	}
	content, encoding, incarnation := doc.Content, doc.PositionEncoding, doc.Incarnation
	s.mu.RUnlock()
	newContent, ok := applyContentChanges(content, params.ContentChanges, encoding)
	if !ok || len(newContent) > maxDocumentBytes {
		return reply(ctx, nil, nil)
	}

	s.applyTextChange(docURI, newContent, newVersion)
	delay := didChangeDebounceDelay
	if len(newContent) > largeFileDebounceBytes {
		delay = largeFileDebounceDelay
	}
	// Publish tokenizer/parser errors immediately, then run package/type/lint
	// work after a short quiet period. Only the edited file is revalidated.
	s.scheduleSyntaxPass(docURI, newContent, newVersion, incarnation, encoding)
	s.scheduleFullPass(docURI, newContent, newVersion, delay)
	return reply(ctx, nil, nil)
}

// applyTextChange installs current text while retaining the last semantic
// model for completion/hover responsiveness. ModelVersion lets semantic-token
// and other position-sensitive consumers reject a mixed text/model snapshot.
func (s *Server) applyTextChange(docURI uri.URI, content string, version int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.documents[docURI]
	if cur == nil {
		return
	}
	modelVersion := cur.ModelVersion
	if content != cur.Content {
		modelVersion = -1
	}
	next := &Document{
		URI:               cur.URI,
		Content:           content,
		Lines:             strings.Split(content, "\n"),
		Version:           version,
		ModelVersion:      modelVersion,
		Incarnation:       cur.Incarnation,
		PositionEncoding:  cur.PositionEncoding,
		WorkspaceRoot:     cur.WorkspaceRoot,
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

func (s *Server) scheduleFullPass(docURI uri.URI, content string, version int32, delay time.Duration) {
	s.debounceMu.Lock()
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
	s.mu.RLock()
	incarnation := uint64(0)
	encoding := "utf-16"
	if doc := s.documents[docURI]; doc != nil {
		incarnation = doc.Incarnation
		encoding = doc.PositionEncoding
	}
	s.mu.RUnlock()
	s.pendingEdits[docURI] = &pendingEdit{content: content, version: version, gen: gen, incarnation: incarnation, positionEncoding: encoding}
	if timer := s.debounceTimers[docURI]; timer != nil {
		timer.Stop()
	}
	s.debounceTimers[docURI] = time.AfterFunc(delay, func() {
		s.enqueueFullPass(docURI, gen)
	})
	s.debounceMu.Unlock()

	// A newer edit makes an in-flight pass worthless immediately; do not wait
	// for the next debounce deadline to reclaim its CPU.
	s.cancelAnalysis(docURI)
}

func (s *Server) enqueueFullPass(docURI uri.URI, gen uint64) {
	s.debounceMu.Lock()
	pe := s.pendingEdits[docURI]
	valid := pe != nil && pe.gen == gen
	if valid {
		delete(s.debounceTimers, docURI)
	}
	s.debounceMu.Unlock()
	if !valid {
		return
	}
	s.startAnalysisScheduler()
	s.analysisMu.Lock()
	if !s.analysisQueued[docURI] {
		s.analysisQueued[docURI] = true
		s.analysisQueue = append(s.analysisQueue, docURI)
		s.analysisCond.Signal()
	}
	s.analysisMu.Unlock()
}

func (s *Server) startAnalysisScheduler() {
	s.analysisOnce.Do(func() {
		s.analysisMu.Lock()
		if s.analysisCond == nil {
			s.analysisCond = sync.NewCond(&s.analysisMu)
		}
		if s.analysisQueued == nil {
			s.analysisQueued = make(map[uri.URI]bool)
		}
		if s.analysisActive == nil {
			s.analysisActive = make(map[uri.URI]context.CancelFunc)
		}
		if s.analysisFlights == nil {
			s.analysisFlights = make(map[uri.URI]chan struct{})
		}
		s.analysisMu.Unlock()

		workers := 2
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				for {
					s.analysisMu.Lock()
					for len(s.analysisQueue) == 0 {
						s.analysisCond.Wait()
					}
					docURI := s.analysisQueue[0]
					s.analysisQueue = s.analysisQueue[1:]
					delete(s.analysisQueued, docURI)
					s.analysisMu.Unlock()
					s.runQueuedFullPass(docURI)
				}
			}()
		}
	})
}

func (s *Server) runQueuedFullPass(docURI uri.URI) {
	// One analysis per document at a time. A newer edit cancels the old
	// context; this worker then picks up the latest pending edit.
	var flight chan struct{}
	for {
		s.analysisMu.Lock()
		flight = s.analysisFlights[docURI]
		if flight == nil {
			flight = make(chan struct{})
			s.analysisFlights[docURI] = flight
			s.analysisMu.Unlock()
			break
		}
		s.analysisMu.Unlock()
		<-flight
	}

	s.debounceMu.Lock()
	pe := s.pendingEdits[docURI]
	if pe == nil {
		s.debounceMu.Unlock()
		s.analysisMu.Lock()
		delete(s.analysisFlights, docURI)
		close(flight)
		s.analysisMu.Unlock()
		return
	}
	delete(s.pendingEdits, docURI)
	delete(s.debounceTimers, docURI)
	s.debounceMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	s.analysisMu.Lock()
	s.analysisActive[docURI] = cancel
	s.analysisMu.Unlock()
	defer func() {
		cancel()
		s.analysisMu.Lock()
		delete(s.analysisActive, docURI)
		delete(s.analysisFlights, docURI)
		close(flight)
		s.analysisMu.Unlock()
	}()
	s.executeFullPass(ctx, docURI, pe)
}

func (s *Server) cancelAnalysis(docURI uri.URI) {
	s.analysisMu.Lock()
	cancel := s.analysisActive[docURI]
	s.analysisMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// runFullPass is retained for direct tests and one-off callers. Normal editor
// traffic goes through enqueueFullPass and the bounded scheduler.
func (s *Server) runFullPass(docURI uri.URI, gen uint64) {
	s.debounceMu.Lock()
	pe := s.pendingEdits[docURI]
	if pe == nil || pe.gen != gen {
		s.debounceMu.Unlock()
		return
	}
	delete(s.pendingEdits, docURI)
	delete(s.debounceTimers, docURI)
	s.debounceMu.Unlock()
	s.executeFullPass(context.Background(), docURI, pe)
}

func (s *Server) executeFullPass(ctx context.Context, docURI uri.URI, pe *pendingEdit) {
	defer func() {
		if r := recover(); r != nil {
			debugf("PANIC in background revalidate %s: %v", docURI, r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	newDoc := newDocumentSnapshot(docURI, pe.content, pe.version, pe.incarnation)
	newDoc.PositionEncoding = pe.positionEncoding
	newDoc.WorkspaceRoot = s.workspaceRootFor(newDoc)
	s.analyzeDocument(ctx, newDoc)
	if ctx.Err() != nil {
		return
	}

	s.debounceMu.Lock()
	if newer := s.pendingEdits[docURI]; newer != nil && newer.gen != pe.gen {
		s.debounceMu.Unlock()
		return
	}
	s.debounceMu.Unlock()

	s.mu.Lock()
	current := s.documents[docURI]
	if current == nil || current.Incarnation != pe.incarnation || newDoc.Version < current.Version || (newDoc.Version == current.Version && newDoc.Content != current.Content) {
		s.mu.Unlock()
		return
	}
	s.documents[docURI] = newDoc
	s.mu.Unlock()

	func() {
		defer func() {
			if r := recover(); r != nil {
				debugf("PANIC publishing diagnostics %s: %v", docURI, r)
			}
		}()
		s.publishDiagnostics(context.Background(), newDoc)
	}()
}
