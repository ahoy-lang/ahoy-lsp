package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ahoy"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func TestLoadContextFileUsesOpenBufferOverlay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lib.ahoy")
	if err := os.WriteFile(path, []byte("program lib\n@ old || do\n$\n"), 0644); err != nil {
		t.Fatal(err)
	}
	overlaySource := "program lib\n@ fresh || do\n\tprint(\"unsaved\")\n$\n"
	ast, _ := ahoy.ParseSyntaxWithPath(ahoy.Tokenize(overlaySource), path)
	overlay := &Document{
		URI: uri.URI("file://" + path), Content: overlaySource, Lines: strings.Split(overlaySource, "\n"),
		Version: 2, ModelVersion: 2, AST: ast, Tokens: ahoy.Tokenize(overlaySource),
		SymbolTable: BuildSymbolTableWithFile(ast, "file://"+path),
	}
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[overlay.URI] = overlay
	data, err := s.loadContextFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if data.content != overlaySource || data.symbols.GlobalScope.Lookup("fresh") == nil {
		t.Fatalf("disk content used instead of open buffer: %+v", data)
	}
}

func TestWatchedFileInvalidatesContextAndSchedulesDependents(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.ahoy")
	libPath := filepath.Join(dir, "lib.ahoy")
	mainSource := "program p\nimport \"./lib.ahoy\"\n@ main || do\n\tfresh()\n$\n"
	libSource := "program p\n@ fresh || do\n$\n"
	for path, source := range map[string]string{mainPath: mainSource, libPath: libSource} {
		if err := os.WriteFile(path, []byte(source), 0644); err != nil {
			t.Fatal(err)
		}
	}
	doc := featureDocument(t, mainSource)
	doc.URI = uri.URI("file://" + mainPath)
	doc.ProgramName = "p"
	libAST, _ := ahoy.ParseSyntaxWithPath(ahoy.Tokenize(libSource), libPath)
	libURI := uri.URI("file://" + libPath)
	doc.PackageFiles = map[uri.URI]*PackageFile{libURI: {URI: libURI, Content: libSource, Lines: strings.Split(libSource, "\n"), AST: libAST, Symbols: BuildSymbolTableWithFile(libAST, string(libURI))}}
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	if _, err := s.loadContextFile(libPath); err != nil {
		t.Fatal(err)
	}
	if s.contextCache[libPath] == nil {
		t.Fatal("context cache was not populated")
	}
	req := reviewCall(t, protocol.MethodWorkspaceDidChangeWatchedFiles, map[string]interface{}{
		"changes": []interface{}{map[string]interface{}{"uri": string(libURI), "type": 2}},
	})
	if err := s.Handle(context.Background(), func(context.Context, interface{}, error) error { return nil }, req); err != nil {
		t.Fatal(err)
	}
	if s.contextCache[libPath] != nil {
		t.Fatal("watched file remained cached")
	}
	deadline := time.Now().Add(time.Second)
	for {
		s.debounceMu.Lock()
		_, pending := s.pendingEdits[doc.URI]
		s.debounceMu.Unlock()
		if pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dependent document was not scheduled")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
