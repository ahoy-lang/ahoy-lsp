package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/uri"
)

func writeProgram(t *testing.T, files map[string]string, mainPath string) *Document {
	t.Helper()
	for path, src := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	_, doc := loadServerDoc(t, mainPath)
	return doc
}

const memberTypesSrc = `program p
struct Inner:
	anchor_y: float
	label: string
$
struct Node:
	phys: Inner*
	id: int
$
struct Assets:
	play_scene_path: string
	nodes: array[Node]
	mode: string
$
`

const memberMainSrc = `program p
@ play |a:Assets, fr:Node, fresh:array[Node]| void do
	guard a.play_scene_path is not "" else return $
	if fr.phys.anchor_y > 0.0 then
		print(fr.phys.label)
	$
	loop i:0 to fresh.length do
		n: Node = fresh[i]
		print(n.phys.anchor_y)
	$
$
`

func TestMemberResolverFollowsChainsAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.ahoy")
	doc := writeProgram(t, map[string]string{
		filepath.Join(dir, "types.ahoy"): memberTypesSrc,
		mainPath:                         memberMainSrc,
	}, mainPath)

	if doc.PackageSymbols == nil {
		t.Fatal("package context did not load")
	}
	r := newMemberResolver(doc)

	cases := map[string]string{
		"a":                     "Assets",
		"a.play_scene_path":     "string",
		"fr":                    "Node",
		"fr.phys":               "Inner*",
		"fr.phys.anchor_y":      "float",
		"fresh[i]":              "Node",
		"a.nodes[0].phys.label": "string",
	}
	for expr, want := range cases {
		if got := r.resolve(expr, 2, 8); got != want {
			t.Errorf("resolve(%q) = %q, want %q", expr, got, want)
		}
	}
	if got := r.resolve("n.phys.anchor_y", 8, 8); got != "float" {
		t.Errorf("resolve(n.phys.anchor_y) = %q, want float", got)
	}

	if f, ok := r.fieldInfo("Assets", "play_scene_path"); !ok || f.Type != "string" || !strings.HasSuffix(string(f.URI), "types.ahoy") {
		t.Errorf("Assets.play_scene_path = %+v, ok=%v", f, ok)
	}
	if f, ok := r.fieldInfo("Inner", "anchor_y"); !ok || f.Type != "float" || f.Line != 3 {
		t.Errorf("Inner.anchor_y = %+v, ok=%v", f, ok)
	}

	// Go-to-definition uses the same type resolution and must find the field
	// in the sibling file, not the parameter or a same-named local.
	defURI, defLine, ok := findAhoyMemberDefinition(doc, "Inner", "anchor_y")
	if !ok || !strings.HasSuffix(string(defURI), "types.ahoy") || defLine != 3 {
		t.Errorf("definition of Inner.anchor_y = %s:%d, ok=%v", defURI, defLine, ok)
	}

	// The old Lookup("a") path returned nothing because parameters live in a
	// function scope, not the global scope.
	if got := inferTypeFromExpression(doc, "a", 2); got != "Assets" {
		t.Errorf("inferTypeFromExpression(a) = %q, want Assets", got)
	}
}

func TestComputeHoverShowsParameterAndFields(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.ahoy")
	doc := writeProgram(t, map[string]string{
		filepath.Join(dir, "types.ahoy"): memberTypesSrc,
		mainPath:                         memberMainSrc,
	}, mainPath)

	// `a` in `guard a.play_scene_path`: hover must report the parameter type.
	line := "\tguard a.play_scene_path is not \"\" else return $"
	col := strings.Index(line, "a.play") + 0
	hover := computeHover(doc, 2, col)
	if hover == nil || !strings.Contains(hover.Contents.Value, "a: Assets") {
		t.Fatalf("hover on parameter a = %+v", hover)
	}

	// Field hover on the struct declared in the sibling file.
	col = strings.Index(line, "play_scene_path") + 2
	hover = computeHover(doc, 2, col)
	if hover == nil || !strings.Contains(hover.Contents.Value, "play_scene_path: string") {
		t.Fatalf("hover on Assets.play_scene_path = %+v", hover)
	}

	// Nested pointer field chain: fr.phys.anchor_y.
	line2 := "\tif fr.phys.anchor_y > 0.0 then"
	col = strings.Index(line2, "anchor_y") + 2
	hover = computeHover(doc, 3, col)
	if hover == nil || !strings.Contains(hover.Contents.Value, "anchor_y: float") {
		t.Fatalf("hover on Inner.anchor_y = %+v", hover)
	}
}

func TestReceiverExprBeforeWalksChains(t *testing.T) {
	cases := map[string]string{
		"\tif fr.phys.cshape":            "fr.phys",
		"\tprint(a.nodes[0].phys.label)": "a.nodes[0].phys",
		"\tlet x = make_node().value":    "make_node()",
	}
	for line, want := range cases {
		dot := strings.LastIndex(line, ".")
		got, _ := receiverExprBefore(line, dot)
		if got != want {
			t.Errorf("receiverExprBefore(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestApplyTextChangeKeepsASTAndUpdatesLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ed.ahoy")
	src := "program p\n@ main || do\n\tx: 1\n$\n"
	if err := os.WriteFile(path, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	docURI := uri.URI("file://" + path)

	doc := &Document{
		URI:     docURI,
		Content: src,
		Lines:   strings.Split(src, "\n"),
		Version: 1,
	}
	s := NewServer(&stubConn{done: make(chan struct{})})
	s.documents[docURI] = doc

	newText := "program p\n@ main || do\n\tmath.\n$\n"
	s.applyTextChange(docURI, newText, 2)

	got := s.documents[docURI]
	if got.Version != 2 {
		t.Fatalf("version = %d, want 2", got.Version)
	}
	if len(got.Lines) != len(strings.Split(newText, "\n")) || got.Lines[2] != "\tmath." {
		t.Fatalf("lines not updated: %#v", got.Lines)
	}
	if got.AST != doc.AST || got.SymbolTable != doc.SymbolTable {
		t.Fatalf("semantic model should stay until the debounced pass")
	}
}
