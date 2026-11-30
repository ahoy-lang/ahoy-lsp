package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"ahoy"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/uri"
)

func reviewCall(t testing.TB, method string, params interface{}) *jsonrpc2.Call {
	t.Helper()
	body, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	if err != nil {
		t.Fatal(err)
	}
	var call jsonrpc2.Call
	if err := json.Unmarshal(body, &call); err != nil {
		t.Fatal(err)
	}
	return &call
}

func TestExitRepliesOnceAndSignalsCleanShutdown(t *testing.T) {
	s := NewServer(&stubConn{done: make(chan struct{})})
	replies := 0
	reply := func(context.Context, interface{}, error) error { replies++; return nil }
	if err := s.Handle(context.Background(), reply, reviewCall(t, protocolMethodShutdown, nil)); err != nil {
		t.Fatal(err)
	}
	if err := s.Handle(context.Background(), reply, reviewCall(t, protocolMethodExit, nil)); err != nil {
		t.Fatal(err)
	}
	if replies != 2 {
		t.Fatalf("expected one reply per lifecycle request, got %d", replies)
	}
	select {
	case code := <-s.exitCh:
		if code != 0 {
			t.Fatalf("clean shutdown exited with %d", code)
		}
	default:
		t.Fatal("exit did not signal main")
	}
}

func TestPanicInReplierIsNotRepliedToTwice(t *testing.T) {
	s := NewServer(&stubConn{done: make(chan struct{})})
	calls := 0
	reply := func(context.Context, interface{}, error) error {
		calls++
		panic("transport failed")
	}
	if err := s.Handle(context.Background(), reply, reviewCall(t, protocolMethodInitialize, map[string]interface{}{"capabilities": map[string]interface{}{}})); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("replier called %d times", calls)
	}
}

func TestDidCloseLeavesPublishedSnapshotImmutable(t *testing.T) {
	src := "program p\n@ main || do\n\tx: int = 1\n$\n"
	ast, _ := ahoy.ParseSyntaxWithPath(ahoy.Tokenize(src), "/tmp/close.ahoy")
	doc := &Document{
		URI: uri.URI("file:///tmp/close.ahoy"), Content: src, Lines: strings.Split(src, "\n"),
		Version: 1, ModelVersion: 1, AST: ast, Tokens: ahoy.Tokenize(src),
		SymbolTable: BuildSymbolTableWithFile(ast, "file:///tmp/close.ahoy"),
	}
	doc.SymbolTable.Doc = doc
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	req := reviewCall(t, protocolMethodDidClose, map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
	})
	if err := s.Handle(context.Background(), func(context.Context, interface{}, error) error { return nil }, req); err != nil {
		t.Fatal(err)
	}
	if s.getDocument(doc.URI) != nil {
		t.Fatal("closed document remained registered")
	}
	if doc.Content != src || doc.AST != ast || doc.SymbolTable == nil {
		t.Fatal("didClose mutated an in-flight snapshot")
	}
}

func TestDidCloseRacesSemanticTokensWithoutDataRace(t *testing.T) {
	var src strings.Builder
	src.WriteString("program p\n@ main || do\n")
	for i := 0; i < 1500; i++ {
		src.WriteString("\tv")
		src.WriteString(strings.Repeat("x", i%7+1))
		src.WriteString(": int = 1\n")
	}
	src.WriteString("$\n")
	text := src.String()
	ast, _ := ahoy.ParseSyntaxWithPath(ahoy.Tokenize(text), "/tmp/race-close.ahoy")
	doc := &Document{
		URI: uri.URI("file:///tmp/race-close.ahoy"), Content: text, Lines: strings.Split(text, "\n"),
		Version: 1, ModelVersion: 1, AST: ast, Tokens: ahoy.Tokenize(text),
		SymbolTable: BuildSymbolTableWithFile(ast, "file:///tmp/race-close.ahoy"),
	}
	doc.SymbolTable.Doc = doc
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		_ = semanticTokensForDocument(doc)
	}()
	close(start)
	req := reviewCall(t, protocolMethodDidClose, map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
	})
	if err := s.Handle(context.Background(), func(context.Context, interface{}, error) error { return nil }, req); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
}

const (
	protocolMethodInitialize = "initialize"
	protocolMethodShutdown   = "shutdown"
	protocolMethodExit       = "exit"
	protocolMethodDidClose   = "textDocument/didClose"
)
