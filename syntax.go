package main

import (
	"context"
	"sync"

	"ahoy"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

type syntaxTask struct {
	content     string
	version     int32
	incarnation uint64
	encoding    string
}

// scheduleSyntaxPass queues the cheap tokenizer/parser pass immediately. It is
// separate from the semantic scheduler so a large file cannot wait behind
// package analysis, and only the latest edit per document is retained.
func (s *Server) scheduleSyntaxPass(docURI uri.URI, content string, version int32, incarnation uint64, encoding string) {
	s.startSyntaxWorker()
	task := syntaxTask{content: content, version: version, incarnation: incarnation, encoding: encoding}
	s.syntaxMu.Lock()
	if previous := s.syntaxActive[docURI]; previous != nil {
		previous()
	}
	s.syntaxPending[docURI] = task
	if !s.syntaxQueued[docURI] {
		s.syntaxQueued[docURI] = true
		s.syntaxQueue = append(s.syntaxQueue, docURI)
		s.syntaxCond.Signal()
	}
	s.syntaxMu.Unlock()
}

func (s *Server) startSyntaxWorker() {
	s.syntaxOnce.Do(func() {
		s.syntaxMu.Lock()
		if s.syntaxCond == nil {
			s.syntaxCond = sync.NewCond(&s.syntaxMu)
		}
		if s.syntaxQueued == nil {
			s.syntaxQueued = make(map[uri.URI]bool)
		}
		if s.syntaxPending == nil {
			s.syntaxPending = make(map[uri.URI]syntaxTask)
		}
		if s.syntaxActive == nil {
			s.syntaxActive = make(map[uri.URI]context.CancelFunc)
		}
		s.syntaxMu.Unlock()
		go func() {
			for {
				s.syntaxMu.Lock()
				for len(s.syntaxQueue) == 0 {
					s.syntaxCond.Wait()
				}
				docURI := s.syntaxQueue[0]
				s.syntaxQueue = s.syntaxQueue[1:]
				delete(s.syntaxQueued, docURI)
				task, ok := s.syntaxPending[docURI]
				if !ok {
					s.syntaxMu.Unlock()
					continue
				}
				delete(s.syntaxPending, docURI)
				ctx, cancel := context.WithCancel(context.Background())
				s.syntaxActive[docURI] = cancel
				s.syntaxMu.Unlock()
				s.runSyntaxPass(ctx, docURI, task)
				cancel()
				s.syntaxMu.Lock()
				delete(s.syntaxActive, docURI)
				s.syntaxMu.Unlock()
			}
		}()
	})
}

func (s *Server) runSyntaxPass(ctx context.Context, docURI uri.URI, task syntaxTask) {
	defer func() {
		if r := recover(); r != nil {
			debugf("PANIC in quick syntax pass %s: %v", docURI, r)
		}
	}()
	doc := newDocumentSnapshot(docURI, task.content, task.version, task.incarnation)
	doc.PositionEncoding = task.encoding
	tokens, lexicalErrors := ahoy.TokenizeWithDiagnostics(doc.Content)
	doc.Tokens = tokens
	path, _ := documentPath(doc)
	doc.AST, doc.Errors = ahoy.ParseSyntaxWithPathContext(ctx, tokens, path)
	doc.Errors = append(lexicalErrors, doc.Errors...)
	if ctx.Err() != nil {
		return
	}
	diagnostics := diagnosticsFromParseErrors(doc)
	errorsOnly := diagnostics[:0]
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == protocol.DiagnosticSeverityError {
			errorsOnly = append(errorsOnly, diagnostic)
		}
	}
	diagnostics = errorsOnly
	if len(diagnostics) == 0 {
		// Do not make existing semantic warnings flicker while the full pass
		// is still pending.
		return
	}

	s.mu.RLock()
	current := s.documents[docURI]
	fresh := current != nil && current.Incarnation == task.incarnation && current.Version == task.version && current.ModelVersion != current.Version
	s.mu.RUnlock()
	if !fresh {
		return
	}
	s.publishDiagnosticList(ctx, doc, diagnostics)
}

func (s *Server) cancelSyntaxPass(docURI uri.URI) {
	s.syntaxMu.Lock()
	cancel := s.syntaxActive[docURI]
	delete(s.syntaxPending, docURI)
	s.syntaxMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
