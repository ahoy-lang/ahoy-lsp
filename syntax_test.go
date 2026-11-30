package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func waitForSyntaxDiagnostics(t *testing.T, stub *stubConn, timeout time.Duration) []protocol.PublishDiagnosticsParams {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		stub.mu.Lock()
		var diagnostics []protocol.PublishDiagnosticsParams
		for _, notification := range stub.notifies {
			if notification.method == protocol.MethodTextDocumentPublishDiagnostics {
				if params, ok := notification.params.(protocol.PublishDiagnosticsParams); ok {
					diagnostics = append(diagnostics, params)
				}
			}
		}
		stub.mu.Unlock()
		if len(diagnostics) > 0 {
			return diagnostics
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil
}

func TestQuickSyntaxPassPublishesImmediately(t *testing.T) {
	docURI := uri.URI("file:///tmp/quick-syntax.ahoy")
	source := "program p\n@ main || do\n\tx: int = 1 § 2\n$\n"
	stub := &stubConn{done: make(chan struct{})}
	s := NewServer(stub)
	s.documents[docURI] = &Document{URI: docURI, Content: source, Lines: strings.Split(source, "\n"), Version: 2, ModelVersion: -1, Incarnation: 1, PositionEncoding: "utf-8"}
	start := time.Now()
	s.scheduleSyntaxPass(docURI, source, 2, 1, "utf-8")
	diagnostics := waitForSyntaxDiagnostics(t, stub, time.Second)
	if len(diagnostics) == 0 {
		t.Fatal("quick syntax diagnostics were not published")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("quick syntax pass took too long: %s", elapsed)
	}
	if diagnostics[0].Version != 2 {
		t.Fatalf("wrong diagnostic version: %+v", diagnostics[0])
	}
	found := false
	for _, diagnostic := range diagnostics[0].Diagnostics {
		if strings.Contains(diagnostic.Message, "Unknown character") {
			found = true
		}
	}
	if !found {
		t.Fatalf("lexical diagnostic missing: %+v", diagnostics[0])
	}
}

func TestQuickSyntaxCleanPassDoesNotPublish(t *testing.T) {
	docURI := uri.URI("file:///tmp/quick-clean.ahoy")
	source := "program p\n@ main || do\n\tx: int = 1\n$\n"
	stub := &stubConn{done: make(chan struct{})}
	s := NewServer(stub)
	s.documents[docURI] = &Document{URI: docURI, Content: source, Lines: strings.Split(source, "\n"), Version: 2, ModelVersion: -1, Incarnation: 1, PositionEncoding: "utf-8"}
	s.scheduleSyntaxPass(docURI, source, 2, 1, "utf-8")
	time.Sleep(100 * time.Millisecond)
	if got := stub.publishCount(); got != 0 {
		t.Fatalf("clean quick pass published %d notifications", got)
	}
}

func TestQuickSyntaxDoesNotFlagBellEditor(t *testing.T) {
	path := filepath.Join("..", "bell", "editor", "main.ahoy")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("Bell editor not present: %v", err)
	}
	abs, _ := filepath.Abs(path)
	docURI := uri.URI("file://" + abs)
	source := string(data)
	stub := &stubConn{done: make(chan struct{})}
	s := NewServer(stub)
	s.documents[docURI] = &Document{URI: docURI, Content: source, Lines: strings.Split(source, "\n"), Version: 2, ModelVersion: -1, Incarnation: 1, PositionEncoding: "utf-8"}
	s.scheduleSyntaxPass(docURI, source, 2, 1, "utf-8")
	time.Sleep(250 * time.Millisecond)
	if got := stub.publishCount(); got != 0 {
		t.Fatalf("quick syntax pass published %d false diagnostics for Bell editor", got)
	}
}

func TestQuickSyntaxDoesNotOverwriteCompletedSemanticModel(t *testing.T) {
	docURI := uri.URI("file:///tmp/quick-stale.ahoy")
	source := "program p\n@ main || do\n\tx: int = 1 § 2\n$\n"
	stub := &stubConn{done: make(chan struct{})}
	s := NewServer(stub)
	s.documents[docURI] = &Document{URI: docURI, Content: source, Lines: strings.Split(source, "\n"), Version: 2, ModelVersion: 2, Incarnation: 1, PositionEncoding: "utf-8"}
	s.scheduleSyntaxPass(docURI, source, 2, 1, "utf-8")
	time.Sleep(100 * time.Millisecond)
	if got := stub.publishCount(); got != 0 {
		t.Fatalf("stale quick pass overwrote semantic diagnostics: %d", got)
	}
}
