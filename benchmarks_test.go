package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"ahoy"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func benchmarkSourceDocument(b *testing.B, path string) (*Server, *Document) {
	b.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		b.Skipf("source not present: %v", err)
	}
	abs, _ := filepath.Abs(path)
	docURI := uri.URI("file://" + abs)
	s := NewServer(&stubConn{done: make(chan struct{})})
	doc := newDocumentSnapshot(docURI, string(data), 1, 1)
	doc.PositionEncoding = "utf-8"
	s.documents[docURI] = doc
	s.analyzeDocument(context.Background(), doc)
	return s, doc
}

func benchmarkBellDocument(b *testing.B) (*Server, *Document) {
	b.Helper()
	return benchmarkSourceDocument(b, filepath.Join("..", "bell", "editor", "main.ahoy"))
}

func BenchmarkTilemapSyntaxOnly(b *testing.B) {
	data, err := os.ReadFile(filepath.Join("..", "bell", "engine", "tilemap.ahoy"))
	if err != nil {
		b.Skipf("tilemap not present: %v", err)
	}
	path, _ := filepath.Abs(filepath.Join("..", "bell", "engine", "tilemap.ahoy"))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tokens, _ := ahoy.TokenizeWithDiagnostics(string(data))
		_, _ = ahoy.ParseSyntaxWithPathContext(context.Background(), tokens, path)
	}
}

func BenchmarkWarmTilemapEdit(b *testing.B) {
	s, initial := benchmarkSourceDocument(b, filepath.Join("..", "bell", "engine", "tilemap.ahoy"))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc := newDocumentSnapshot(initial.URI, initial.Content, int32(i+2), initial.Incarnation)
		doc.PositionEncoding = "utf-8"
		s.documents[doc.URI] = doc
		s.analyzeDocument(context.Background(), doc)
		_ = collectDiagnostics(doc)
	}
}

func BenchmarkOpenBellEditor(b *testing.B) {
	path := filepath.Join("..", "bell", "editor", "main.ahoy")
	data, err := os.ReadFile(path)
	if err != nil {
		b.Skipf("Bell editor not present: %v", err)
	}
	abs, _ := filepath.Abs(path)
	docURI := uri.URI("file://" + abs)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s := NewServer(&stubConn{done: make(chan struct{})})
		doc := newDocumentSnapshot(docURI, string(data), 1, 1)
		doc.PositionEncoding = "utf-8"
		s.documents[docURI] = doc
		s.analyzeDocument(context.Background(), doc)
		_ = collectDiagnostics(doc)
	}
}

func BenchmarkWarmBellEdit(b *testing.B) {
	s, initial := benchmarkBellDocument(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc := newDocumentSnapshot(initial.URI, initial.Content, int32(i+2), initial.Incarnation)
		doc.PositionEncoding = "utf-8"
		s.documents[doc.URI] = doc
		s.analyzeDocument(context.Background(), doc)
		_ = collectDiagnostics(doc)
	}
}

func BenchmarkSemanticTokensCached(b *testing.B) {
	_, doc := benchmarkBellDocument(b)
	_ = semanticTokensForDocument(doc)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = semanticTokensForDocument(doc)
	}
}

func BenchmarkScopeLookup(b *testing.B) {
	_, doc := benchmarkBellDocument(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = doc.SymbolTable.LookupAtPosition("main", len(doc.Lines)/2, 1)
	}
}

func BenchmarkBlockStartCached(b *testing.B) {
	_, doc := benchmarkBellDocument(b)
	doc.blockOnce.Do(doc.buildBlockMatches)
	lines := make([]int, 0, len(doc.blockMatches))
	for end := range doc.blockMatches {
		lines = append(lines, end)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = findBlockStart(doc, lines[i%len(lines)])
	}
}

func BenchmarkCompletionGeneral(b *testing.B) {
	_, doc := benchmarkBellDocument(b)
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	req := reviewCall(b, protocol.MethodTextDocumentCompletion, map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
		"position":     map[string]interface{}{"line": 64, "character": 2},
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.handleCompletion(context.Background(), func(context.Context, interface{}, error) error { return nil }, req)
	}
}

func BenchmarkInlayHintFull(b *testing.B) {
	_, doc := benchmarkBellDocument(b)
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	params := fmt.Sprintf(`{"textDocument":{"uri":%q},"range":{"start":{"line":0,"character":0},"end":{"line":%d,"character":0}}}`, string(doc.URI), len(doc.Lines))
	req := reviewCall(b, "textDocument/inlayHint", json.RawMessage(params))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.handleInlayHint(context.Background(), func(context.Context, interface{}, error) error { return nil }, req)
	}
}
