package main

import (
	"context"
	"strings"
	"testing"

	"ahoy"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func featureDocument(t *testing.T, src string) *Document {
	t.Helper()
	path := "/tmp/features.ahoy"
	ast, _ := ahoy.ParseLintWithPath(ahoy.Tokenize(src), path)
	if ast == nil {
		t.Fatal("parse produced no AST")
	}
	doc := &Document{
		URI: uri.URI("file://" + path), Content: src, Lines: strings.Split(src, "\n"),
		Version: 1, ModelVersion: 1, PositionEncoding: "utf-8", AST: ast, Tokens: ahoy.Tokenize(src),
		SymbolTable: BuildSymbolTableWithFile(ast, "file://"+path),
	}
	doc.SymbolTable.Doc = doc
	doc.blockOnce.Do(doc.buildBlockMatches)
	return doc
}

func callFeature(t *testing.T, s *Server, method string, params interface{}) interface{} {
	t.Helper()
	var result interface{}
	req := reviewCall(t, method, params)
	if err := s.Handle(context.Background(), func(_ context.Context, value interface{}, _ error) error { result = value; return nil }, req); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestInitializeAdvertisesImplementedFeatures(t *testing.T) {
	s := NewServer(&stubConn{done: make(chan struct{})})
	result := callFeature(t, s, protocol.MethodInitialize, map[string]interface{}{"capabilities": map[string]interface{}{}}).(map[string]interface{})
	capabilities := result["capabilities"].(map[string]interface{})
	for _, key := range []string{"signatureHelpProvider", "foldingRangeProvider", "documentHighlightProvider", "workspaceSymbolProvider", "selectionRangeProvider", "callHierarchyProvider", "semanticTokensProvider", "positionEncoding"} {
		if _, ok := capabilities[key]; !ok {
			t.Errorf("capability %s not advertised", key)
		}
	}
	semantic := capabilities["semanticTokensProvider"].(map[string]interface{})
	if semantic["full"] != true || semantic["range"] != true || semantic["delta"] != true {
		t.Fatalf("semantic token capabilities incomplete: %+v", semantic)
	}
}

func TestSignatureFoldingHighlightWorkspaceAndSelection(t *testing.T) {
	src := "program p\n@ add |a:int,b:int| int do\n\treturn a + b\n$\n@ main || do\n\tx: int = add(1, 2)\n\ty: int = x\n$\n"
	doc := featureDocument(t, src)
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	docURI := map[string]interface{}{"uri": string(doc.URI)}
	callOffset := strings.Index(src, "add(1")
	callLine := strings.Count(src[:callOffset], "\n")
	lineStart := strings.LastIndex(src[:callOffset], "\n") + 1
	callCol := callOffset - lineStart + 7
	help := callFeature(t, s, protocol.MethodTextDocumentSignatureHelp, map[string]interface{}{
		"textDocument": docURI, "position": map[string]interface{}{"line": callLine, "character": callCol},
	}).(*protocol.SignatureHelp)
	if len(help.Signatures) != 1 || help.ActiveParameter != 1 {
		t.Fatalf("unexpected signature help: %+v", help)
	}
	folds := callFeature(t, s, protocol.MethodTextDocumentFoldingRange, map[string]interface{}{"textDocument": docURI}).([]protocol.FoldingRange)
	if len(folds) < 2 {
		t.Fatalf("expected block and comment folding ranges: %+v", folds)
	}
	workspace := callFeature(t, s, protocol.MethodWorkspaceSymbol, map[string]interface{}{"query": "add"}).([]protocol.SymbolInformation)
	if len(workspace) != 1 || workspace[0].Name != "add" {
		t.Fatalf("workspace symbol missing: %+v", workspace)
	}
	selections := callFeature(t, s, "textDocument/selectionRange", map[string]interface{}{
		"textDocument": docURI, "positions": []interface{}{map[string]interface{}{"line": 5, "character": 2}},
	}).([]protocol.SelectionRange)
	if len(selections) != 1 || selections[0].Parent == nil {
		t.Fatalf("selection hierarchy missing: %+v", selections)
	}
	highlights := callFeature(t, s, protocol.MethodTextDocumentDocumentHighlight, map[string]interface{}{
		"textDocument": docURI, "position": map[string]interface{}{"line": 6, "character": 10},
	}).([]protocol.DocumentHighlight)
	if len(highlights) < 2 {
		t.Fatalf("expected declaration and use highlights: %+v", highlights)
	}
}

func TestScopeAwareRenameDoesNotTouchUnrelatedLocal(t *testing.T) {
	src := "program p\n@ one || do\n\tx: int = 1\n\tprint(x)\n$\n@ two || do\n\tx: int = 2\n\tprint(x)\n$\n"
	doc := featureDocument(t, src)
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	position := protocol.Position{Line: 3, Character: 8}
	symbol := s.findSymbolAtPosition(doc, position)
	if symbol == nil {
		t.Fatal("local symbol not found")
	}
	locations := s.findAllReferencesForSymbol(doc, symbol, position)
	if len(locations) != 2 {
		t.Fatalf("expected two references to first local, got %+v", locations)
	}
	for _, location := range locations {
		if location.Range.Start.Line >= 5 {
			t.Fatalf("unrelated local was included: %+v", location)
		}
	}
}

func TestCallHierarchyOutgoing(t *testing.T) {
	src := "program p\n@ add |a:int,b:int| int do\n\treturn a + b\n$\n@ main || do\n\tx: int = add(1, 2)\n$\n"
	doc := featureDocument(t, src)
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	items := callFeature(t, s, protocol.MethodTextDocumentPrepareCallHierarchy, map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
		"position":     map[string]interface{}{"line": 4, "character": 3},
	}).([]protocol.CallHierarchyItem)
	if len(items) != 1 || items[0].Name != "main" {
		t.Fatalf("unexpected hierarchy item: %+v", items)
	}
	outgoing := callFeature(t, s, protocol.MethodCallHierarchyOutgoingCalls, map[string]interface{}{"item": items[0]}).([]protocol.CallHierarchyOutgoingCall)
	if len(outgoing) != 1 || outgoing[0].To.Name != "add" {
		t.Fatalf("outgoing call missing: %+v", outgoing)
	}
}

func TestSemanticTokenRangeAndCache(t *testing.T) {
	src := "program p\n@ main || do\n\tx: int = 42\n$\n"
	doc := featureDocument(t, src)
	first := semanticTokensForDocument(doc)
	second := semanticTokensForDocument(doc)
	if len(first) == 0 || len(first) != len(second) || &first[0] != &second[0] {
		t.Fatal("semantic token result was not cached")
	}
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[doc.URI] = doc
	ranged := callFeature(t, s, "textDocument/semanticTokens/range", map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
		"range":        map[string]interface{}{"start": map[string]interface{}{"line": 2, "character": 0}, "end": map[string]interface{}{"line": 3, "character": 0}},
	}).(protocol.SemanticTokens)
	if len(ranged.Data) == 0 || len(ranged.Data) >= len(first) {
		t.Fatalf("range did not narrow semantic tokens: %d vs %d", len(ranged.Data), len(first))
	}
}
