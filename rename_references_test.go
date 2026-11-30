package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ahoy"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func TestFindAllReferencesIncludesPackageFiles(t *testing.T) {
	src := "program p\n@ helper || int do\n\treturn 7\n$\n"
	otherSrc := "program p\n@ other || do\n\thelper()\n$\n"
	doc := &Document{
		URI:     uri.URI("file:///main.ahoy"),
		Content: src,
		Lines:   strings.Split(src, "\n"),
		AST:     ahoy.Parse(ahoy.Tokenize(src)),
	}
	otherURI := uri.URI("file:///other.ahoy")
	doc.PackageFiles = map[uri.URI]*PackageFile{
		otherURI: {
			URI:     otherURI,
			Content: otherSrc,
			AST:     ahoy.Parse(ahoy.Tokenize(otherSrc)),
		},
	}
	locations := (&Server{}).findAllReferencesInPackage(doc, "helper", SymbolKindFunction)
	foundOther := false
	for _, loc := range locations {
		if loc.URI == otherURI && loc.Range.Start.Line == 2 {
			foundOther = true
		}
	}
	if !foundOther {
		t.Fatalf("package-file call site missing: %+v", locations)
	}
}

func TestRenameEditsCrossFileCallSites(t *testing.T) {
	src := "program p\n@ helper || int do\n\treturn 7\n$\n@ main || do\n\ta: int = helper()\n$\n"
	otherSrc := "program p\n@ other || do\n\thelper()\n$\n"
	mainURI := uri.URI("file:///main.ahoy")
	otherURI := uri.URI("file:///other.ahoy")
	ast := ahoy.Parse(ahoy.Tokenize(src))
	doc := &Document{
		URI:         mainURI,
		Content:     src,
		Lines:       strings.Split(src, "\n"),
		AST:         ast,
		SymbolTable: BuildSymbolTableWithFile(ast, string(mainURI)),
	}
	doc.PackageFiles = map[uri.URI]*PackageFile{
		otherURI: {
			URI:     otherURI,
			Content: otherSrc,
			AST:     ahoy.Parse(ahoy.Tokenize(otherSrc)),
		},
	}
	s := &Server{documents: map[uri.URI]*Document{mainURI: doc}}

	params := `{"textDocument":{"uri":"file:///main.ahoy"},"position":{"line":1,"character":3},"newName":"renamed"}`
	var req jsonrpc2.Call
	if err := json.Unmarshal([]byte(`{"jsonrpc":"2.0","id":1,"method":"textDocument/rename","params":`+params+`}`), &req); err != nil {
		t.Fatalf("build rename request: %v", err)
	}
	var result interface{}
	replier := func(_ context.Context, value interface{}, _ error) error {
		result = value
		return nil
	}
	if err := s.handleRename(context.Background(), replier, &req); err != nil {
		t.Fatalf("handleRename: %v", err)
	}
	edit, ok := result.(protocol.WorkspaceEdit)
	if !ok {
		t.Fatalf("rename did not return a WorkspaceEdit: %T", result)
	}
	for _, target := range []protocol.DocumentURI{mainURI, otherURI} {
		edits := edit.Changes[target]
		if len(edits) == 0 {
			t.Errorf("no rename edits for %s: %+v", target, edit.Changes)
			continue
		}
		allRenamed := true
		for _, e := range edits {
			if e.NewText != "renamed" {
				allRenamed = false
			}
		}
		if !allRenamed {
			t.Errorf("unexpected replacement text in %s: %+v", target, edits)
		}
	}
}

func TestFindAllReferencesIncludesFunctionCalls(t *testing.T) {
	src := `program refs

@ helper || int do
	return 7
$

@ main || do
	a: int = helper()
	b: int = helper()
	print(a, b)
$
`
	doc := &Document{
		Content: src,
		Lines:   strings.Split(src, "\n"),
		AST:     ahoy.Parse(ahoy.Tokenize(src)),
	}
	locations := (&Server{}).findAllReferences(doc, "helper", SymbolKindFunction)
	if len(locations) != 3 {
		t.Fatalf("expected declaration plus two call sites, got %d: %+v", len(locations), locations)
	}
}
