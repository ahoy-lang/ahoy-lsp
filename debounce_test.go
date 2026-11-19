package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// stubConn captures published diagnostics without a real client.
type stubConn struct {
	mu       sync.Mutex
	notifies []stubNotify
	done     chan struct{}
}

type stubNotify struct {
	method string
	params interface{}
}

func (c *stubConn) Call(ctx context.Context, method string, params, result interface{}) (jsonrpc2.ID, error) {
	return jsonrpc2.ID{}, nil
}

func (c *stubConn) Notify(ctx context.Context, method string, params interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notifies = append(c.notifies, stubNotify{method: method, params: params})
	return nil
}

func (c *stubConn) Close() error { return nil }

func (c *stubConn) Go(ctx context.Context, handler jsonrpc2.Handler) {}

func (c *stubConn) Done() <-chan struct{} { return c.done }

func (c *stubConn) Err() error { return nil }

func (c *stubConn) publishCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.notifies)
}

// Rapid successive edits must coalesce into a single background
// revalidation publishing the latest version (this is what keeps typing in
// Bell-sized files from queueing seconds of LSP work per keystroke).
func TestDebounceCoalescesRapidEdits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ed.ahoy")
	if err := os.WriteFile(path, []byte("@ main ||:\n    print(\"v0\")\n$\n"), 0644); err != nil {
		t.Fatal(err)
	}
	docURI := uri.URI("file://" + path)

	stub := &stubConn{done: make(chan struct{})}
	s := NewServer(stub)
	s.documents[docURI] = &Document{
		URI:     docURI,
		Content: "@ main ||:\n    print(\"v0\")\n$\n",
		Lines:   []string{"@ main ||:", "    print(\"v0\")", "$"},
		Version: 1,
	}

	v2 := "@ main ||:\n    print(\"v1\")\n$\n"
	v3 := "@ main ||:\n    print(\"v2\")\n$\n"
	v4 := "@ main ||:\n    print(\"v3\")\n$\n"
	s.scheduleFullPass(docURI, v2, 2, 600*time.Millisecond)
	s.scheduleFullPass(docURI, v3, 3, 600*time.Millisecond)
	s.scheduleFullPass(docURI, v4, 4, 600*time.Millisecond)

	// Wait for the single debounced publish of the latest version.
	deadline := time.Now().Add(8 * time.Second)
	for {
		s.mu.RLock()
		doc, ok := s.documents[docURI]
		var v int32 = -1
		if ok && doc != nil {
			v = doc.Version
		}
		s.mu.RUnlock()
		if ok && v == 4 && stub.publishCount() >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for debounced publish (version=%d, publishes=%d)", v, stub.publishCount())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Give any stray extra timer a chance to fire; there must be exactly one.
	time.Sleep(1200 * time.Millisecond)
	if n := stub.publishCount(); n != 1 {
		t.Fatalf("expected exactly 1 publish after coalesced edits, got %d", n)
	}
	s.mu.RLock()
	got := s.documents[docURI].Content
	s.mu.RUnlock()
	if got != v4 {
		t.Fatalf("published document is not the latest version")
	}
}

// The errors/warnings panel must never receive thousands of rows at once;
// errors keep priority under the cap.
func TestCapPublishedDiagnosticsKeepsErrorsFirst(t *testing.T) {
	var diags []protocol.Diagnostic
	for i := 0; i < 10; i++ {
		diags = append(diags, protocol.Diagnostic{
			Severity: protocol.DiagnosticSeverityError,
			Message:  fmt.Sprintf("e%d", i),
		})
	}
	for i := 0; i < 190; i++ {
		diags = append(diags, protocol.Diagnostic{
			Severity: protocol.DiagnosticSeverityWarning,
			Message:  fmt.Sprintf("w%d", i),
		})
	}
	capped := capPublishedDiagnostics(diags)
	if len(capped) != maxPublishedDiagnostics {
		t.Fatalf("expected %d diagnostics after cap, got %d", maxPublishedDiagnostics, len(capped))
	}
	for i := 0; i < 10; i++ {
		if capped[i].Message != fmt.Sprintf("e%d", i) {
			t.Fatalf("errors lost priority under cap at index %d: %q", i, capped[i].Message)
		}
	}
}

// Small diagnostic sets pass through untouched.
func TestCapPublishedDiagnosticsPassthrough(t *testing.T) {
	var diags []protocol.Diagnostic
	diags = append(diags, protocol.Diagnostic{Severity: protocol.DiagnosticSeverityWarning, Message: "only"})
	if got := capPublishedDiagnostics(diags); len(got) != 1 {
		t.Fatalf("expected passthrough, got %d", len(got))
	}
	if got := capPublishedDiagnostics(nil); len(got) != 0 {
		t.Fatalf("expected empty passthrough, got %d", len(got))
	}
}
