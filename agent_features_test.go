package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func analyzedTestDoc(t *testing.T, src string) (*Server, *Document) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "main.ahoy")
	if err := os.WriteFile(path, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	u := uri.URI("file://" + path)
	doc := newDocumentSnapshot(u, src, 1, 1)
	doc.PositionEncoding = "utf-8"
	doc.WorkspaceRoot = dir
	s := NewServer(nil)
	s.documents[u] = doc
	s.analyzeDocument(context.Background(), doc)
	return s, doc
}

func decodeJSON(t *testing.T, v interface{}, out interface{}) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}

func TestPullDiagnosticAndWorkspaceDiagnostic(t *testing.T) {
	src := "@ main || do\n    x: int = \"str\"\n    print(x)\n$\n"
	s, doc := analyzedTestDoc(t, src)
	params := map[string]interface{}{"textDocument": map[string]interface{}{"uri": string(doc.URI)}}
	res := callFeature(t, s, "textDocument/diagnostic", params)
	var report fullDocumentDiagnosticReport
	decodeJSON(t, res, &report)
	if report.Kind != "full" || len(report.Items) == 0 {
		t.Fatalf("unexpected pull report: %+v", report)
	}
	found := false
	for _, d := range report.Items {
		if d.Code == "AH1020" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pull diagnostic missing AH1020: %+v", report.Items)
	}
	// Same previousResultId -> unchanged.
	params["previousResultId"] = report.ResultID
	res = callFeature(t, s, "textDocument/diagnostic", params)
	var unchanged unchangedDocumentDiagnosticReport
	decodeJSON(t, res, &unchanged)
	if unchanged.Kind != "unchanged" {
		t.Fatalf("expected unchanged report, got %+v", unchanged)
	}

	// Workspace diagnostics include the open document.
	ws := callFeature(t, s, "workspace/diagnostic", map[string]interface{}{})
	var wsReport workspaceDiagnosticReport
	decodeJSON(t, ws, &wsReport)
	if len(wsReport.Items) == 0 || wsReport.Items[0].Kind != "full" {
		t.Fatalf("unexpected workspace report: %+v", wsReport)
	}
}

func TestCodeActionsUseStructuredFixes(t *testing.T) {
	src := "@ main || do\n    x: 5\n    if x == 5 then print(\"ok\") $\n$\n"
	s, doc := analyzedTestDoc(t, src)
	res := callFeature(t, s, "textDocument/diagnostic", map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
	})
	var report fullDocumentDiagnosticReport
	decodeJSON(t, res, &report)
	var fixDiag *protocol.Diagnostic
	for i := range report.Items {
		if report.Items[i].Code == "AH1001" {
			fixDiag = &report.Items[i]
		}
	}
	if fixDiag == nil || fixDiag.Data == nil {
		t.Fatalf("no fix diagnostic: %+v", report.Items)
	}
	actions := callFeature(t, s, protocol.MethodTextDocumentCodeAction, map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
		"range":        fixDiag.Range,
		"context":      map[string]interface{}{"diagnostics": []interface{}{fixDiag}},
	})
	var out []protocol.CodeAction
	decodeJSON(t, actions, &out)
	if len(out) == 0 || out[0].Title != "Use 'is'" {
		t.Fatalf("unexpected code actions: %+v", out)
	}
	for _, a := range out {
		if strings.Contains(a.Title, "==") || strings.Contains(a.Title, "'end'") {
			t.Fatalf("stale code action offered: %s", a.Title)
		}
	}
	// Context action on an `is` line must no longer offer is -> ==.
	ctxActions := callFeature(t, s, protocol.MethodTextDocumentCodeAction, map[string]interface{}{
		"textDocument": map[string]interface{}{"uri": string(doc.URI)},
		"range": protocol.Range{
			Start: protocol.Position{Line: 2, Character: 0},
			End:   protocol.Position{Line: 2, Character: 5},
		},
		"context": map[string]interface{}{"diagnostics": []interface{}{}},
	})
	var ctxOut []protocol.CodeAction
	decodeJSON(t, ctxActions, &ctxOut)
	for _, a := range ctxOut {
		if strings.Contains(a.Title, "Convert 'is'") {
			t.Fatalf("stale refactor still offered: %+v", a)
		}
	}
}

func TestRangeAndOnTypeFormatting(t *testing.T) {
	src := "@ main || do\n  x:1+2\n  print( x )\n$\n"
	_, doc := analyzedTestDoc(t, src)
	s := NewServer(nil)
	s.documents[doc.URI] = doc
	td := map[string]interface{}{"uri": string(doc.URI)}
	res := callFeature(t, s, protocol.MethodTextDocumentRangeFormatting, map[string]interface{}{
		"textDocument": td,
		"range": map[string]interface{}{
			"start": map[string]interface{}{"line": 0, "character": 0},
			"end":   map[string]interface{}{"line": 3, "character": 1},
		},
		"options": map[string]interface{}{"tabSize": 2, "insertSpaces": true},
	})
	edits, ok := res.([]protocol.TextEdit)
	if !ok || len(edits) == 0 || !strings.Contains(edits[0].NewText, "print(x)") || !strings.Contains(edits[0].NewText, "x: 1 + 2") {
		t.Fatalf("unexpected range formatting edits: %#v", res)
	}
	onType := func(ch string) []protocol.TextEdit {
		out := callFeature(t, s, protocol.MethodTextDocumentOnTypeFormatting, map[string]interface{}{
			"textDocument": td,
			"position":     map[string]interface{}{"line": 1, "character": 2},
			"ch":           ch,
			"options":      map[string]interface{}{"tabSize": 2, "insertSpaces": true},
		})
		edits, _ := out.([]protocol.TextEdit)
		return edits
	}
	if got := onType("x"); len(got) != 0 {
		t.Fatalf("on-type formatting should ignore 'x', got %+v", got)
	}
	if got := onType("$"); len(got) == 0 {
		t.Fatalf("on-type formatting on '$' returned no edits")
	}
}

func TestCompletionSnippetsAndImportPaths(t *testing.T) {
	if start, typed, ok := importPathAtCursor(`import "lib/ma`, len(`import "lib/ma`)); !ok || typed != "lib/ma" || start != len(`import "`) {
		t.Fatalf("importPathAtCursor = %d %q %v", start, typed, ok)
	}
	if _, _, ok := importPathAtCursor(`import "lib/main.ahoy"`, len(`import "lib/main.ahoy"`)); ok {
		t.Fatal("cursor after closing quote must not be treated as inside import")
	}
	snips := snippetCompletions("fu")
	if len(snips) != 1 || snips[0].Label != "function" || snips[0].InsertTextFormat != protocol.InsertTextFormatSnippet {
		t.Fatalf("unexpected snippets: %+v", snips)
	}
	if !strings.Contains(snips[0].InsertText, `\$`) {
		t.Fatalf("snippet block terminator $ must be escaped: %q", snips[0].InsertText)
	}

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "lib", "main.ahoy"), []byte("@ main || do\n$\n"), 0644)
	os.WriteFile(filepath.Join(dir, "other.ahoy"), []byte("@ main || do\n$\n"), 0644)
	path := filepath.Join(dir, "main.ahoy")
	doc := newDocumentSnapshot(uri.URI("file://"+path), "", 1, 1)
	items := importPathCompletions(doc, "li")
	if len(items) != 1 || items[0].Label != "lib" || !strings.HasSuffix(items[0].InsertText, "/") {
		t.Fatalf("unexpected import completions: %+v", items)
	}
	items = importPathCompletions(doc, "")
	if len(items) != 2 {
		t.Fatalf("expected lib/ and other.ahoy; got %+v", items)
	}
}

func TestMCPToolsAndCheck(t *testing.T) {
	resp := handleMCPMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))
	if resp == nil {
		t.Fatal("no initialize response")
	}
	res := resp["result"].(map[string]interface{})
	if res["protocolVersion"] != "2024-11-05" {
		t.Fatalf("bad protocol version: %v", res["protocolVersion"])
	}
	resp = handleMCPMessage([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	tools := resp["result"].(map[string]interface{})["tools"].([]map[string]interface{})
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool["name"].(string)] = true
	}
	for _, want := range []string{"ahoy_check", "ahoy_format", "ahoy_doc", "ahoy_test", "ahoy_hover", "ahoy_definition", "ahoy_references", "ahoy_rename"} {
		if !names[want] {
			t.Errorf("missing MCP tool %s", want)
		}
	}
	text, isErr := runMCPTool("ahoy_check", map[string]interface{}{"code": "@ main || do\n    x: int = \"s\"\n$\n"})
	if !isErr || !strings.Contains(text, "AH1020") {
		t.Fatalf("MCP check did not report AH1020 (isErr=%v): %s", isErr, text)
	}
	formatted, isErr := runMCPTool("ahoy_format", map[string]interface{}{"code": "@ main || do\n  print( 1 )\n$\n"})
	if isErr || !strings.Contains(formatted, "print(1)") {
		t.Fatalf("MCP format failed: %s", formatted)
	}
}
