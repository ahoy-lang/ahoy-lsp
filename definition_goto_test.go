package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Goto on a struct callback field must land on the field declaration, even
// when the struct lives in another file of the program. Regression test:
// the old lookup only matched NODE_TYPE children, but regular struct fields
// are direct NODE_IDENTIFIER children, so field goto never hit.
func TestGotoCallbackFieldAcrossFiles(t *testing.T) {
	dir := t.TempDir()

	typesSrc := `program p
struct Renderer:
	clear: fn|int| -> int
	name: string
$
`
	methodsSrc := `program p
@ (r Renderer) shout |text:string| string do
	return text
$
`
	mainSrc := `program p
@ main || void do
	r: Renderer = Renderer{clear: &c1, name: "h"}
	a: r.clear(1)
	b: r.shout("hi")
	print(a)
	print(b)
$

@ c1 |x:int| int do
	return x
$
`
	typesPath := filepath.Join(dir, "types.ahoy")
	methodsPath := filepath.Join(dir, "methods.ahoy")
	mainPath := filepath.Join(dir, "main.ahoy")
	for path, src := range map[string]string{
		typesPath:   typesSrc,
		methodsPath: methodsSrc,
		mainPath:    mainSrc,
	} {
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}

	_, doc := loadServerDoc(t, mainPath)

	// Callback field declared in another file of the same program.
	gotURI, gotLine, ok := findAhoyMemberDefinition(doc, "Renderer", "clear")
	if !ok {
		t.Fatal("goto on callback field r.clear found nothing")
	}
	if string(gotURI) != "file://"+typesPath {
		t.Errorf("callback field resolved to wrong file: %s, want %s", gotURI, typesPath)
	}
	if gotLine != 3 {
		t.Errorf("callback field resolved to line %d, want 3", gotLine)
	}

	// User-defined method declared in another file.
	gotURI, gotLine, ok = findAhoyMemberDefinition(doc, "Renderer", "shout")
	if !ok {
		t.Fatal("goto on method r.shout found nothing")
	}
	if string(gotURI) != "file://"+methodsPath {
		t.Errorf("method resolved to wrong file: %s, want %s", gotURI, methodsPath)
	}
	if gotLine != 2 {
		t.Errorf("method resolved to line %d, want 2", gotLine)
	}

	// Misspelled member resolves nowhere (checker reports it instead).
	if _, _, ok = findAhoyMemberDefinition(doc, "Renderer", "cleer"); ok {
		t.Errorf("misspelled member should not resolve")
	}
}

// Goto on a same-named local must prefer the current file's declaration over
// same-named symbols in other package files. Regression test: jumping to
// `cur` used to land on a `cur` parameter in another file.
func TestGotoPrefersCurrentFileLocal(t *testing.T) {
	dir := t.TempDir()

	otherSrc := `program p
@ button_fit_w |r:int, cur:int| int do
	return cur
$
`
	mainSrc := `program p
@ main || void do
	items: [1, 2, 3]
	cur: items[0]
	print(cur)
	print(cur)
$
`
	otherPath := filepath.Join(dir, "other.ahoy")
	mainPath := filepath.Join(dir, "main.ahoy")
	for path, src := range map[string]string{
		otherPath: otherSrc,
		mainPath:  mainSrc,
	} {
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}

	_, doc := loadServerDoc(t, mainPath)

	// Cursor on the second `print(cur)` (line 6): must resolve to the local
	// `cur` declared on line 4 of main.ahoy, not other's parameter.
	targetURI, sym := findDefinitionTarget(doc, "cur", 6, 8)
	if sym == nil {
		t.Fatal("goto on local cur found nothing")
	}
	if string(targetURI) != "file://"+mainPath {
		t.Errorf("local resolved to wrong file: %s, want %s", targetURI, mainPath)
	}
	if sym.Line != 4 {
		t.Errorf("local resolved to line %d, want 4", sym.Line)
	}
}

// Goto on a local must not jump to a same-named parameter of another
// function in the SAME file (the reported bell/editor case: local `cur`
// vs `button_fit_w`'s `cur` parameter). Locals and parameters belong to
// their function.
func TestGotoSameFileDifferentFunction(t *testing.T) {
	dir := t.TempDir()

	mainSrc := `program p
@ button_fit_w |r:int, cur:int| int do
	return cur
$
@ draw_sensor_node |nodes:int, id:int| void do
	cur: nodes
	print(cur)
	print(cur)
$
`
	mainPath := filepath.Join(dir, "main.ahoy")
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0644); err != nil {
		t.Fatal(err)
	}

	_, doc := loadServerDoc(t, mainPath)

	// Cursor on the second `print(cur)` (line 8): must resolve to the local
	// `cur` declared on line 6, not button_fit_w's parameter on line 2.
	targetURI, sym := findDefinitionTarget(doc, "cur", 8, 8)
	if sym == nil {
		t.Fatal("goto on local cur found nothing")
	}
	if string(targetURI) != "file://"+mainPath {
		t.Errorf("local resolved to wrong file: %s, want %s", targetURI, mainPath)
	}
	if sym.Line != 6 {
		t.Errorf("local resolved to line %d, want 6", sym.Line)
	}
	if sym.Kind == SymbolKindParameter {
		t.Errorf("resolved to a parameter instead of the local variable")
	}
}

// Regression test for the reported editor case: goto on `base` inside a
// function with guard/early-return must land on the local `base`, not on a
// same-named local in another function of the same file.
func TestGotoSameFileGuardEarlyReturn(t *testing.T) {
	dir := t.TempDir()

	mainSrc := `program p
@ editor_convert_scene |src:string| void do
	dir: path_parent(src)
	base: gi_base(src)
	print(dir)
	print(base)
$
@ editor_sprite_name |path:string| string do
	base: path_name(path)
	parts: array[string] = base.split(".")
	guard parts.length <= 0 else return parts[0] $
	return base
$
`
	mainPath := filepath.Join(dir, "main.ahoy")
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0644); err != nil {
		t.Fatal(err)
	}

	_, doc := loadServerDoc(t, mainPath)

	// `return base` is line 12; the local is declared on line 9.
	targetURI, sym := findDefinitionTarget(doc, "base", 12, 8)
	if sym == nil {
		t.Fatal("goto on base found nothing")
	}
	if string(targetURI) != "file://"+mainPath {
		t.Errorf("base resolved to wrong file: %s", targetURI)
	}
	if sym.Line != 9 {
		t.Errorf("base resolved to line %d, want 9 (local decl)", sym.Line)
	}
	if sym.Kind == SymbolKindParameter {
		t.Errorf("resolved to a parameter instead of the local variable")
	}
}

// Import statements must resolve to the imported file, not to a same-named
// variable. Both the quoted path and the optional namespace are clickable.
func TestGotoImportPathAndNamespace(t *testing.T) {
	dir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(dir, "engine"), 0755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(dir, "lib.ahoy"):            "program p\n@ lib_fn || int do\n\treturn 1\n$\n",
		filepath.Join(dir, "raylib.h"):            "int rl_test(void);\n",
		filepath.Join(dir, "engine", "core.ahoy"): "program p\n@ engine_fn || int do\n\treturn 1\n$\n",
		filepath.Join(dir, "main.ahoy"): `program p
import "./lib.ahoy"
import rl "./raylib.h"
import "./engine"

@ main || void do
	print(lib_fn())
	print(rl.rl_test())
	print(engine_fn())
$
`,
	}
	for path, src := range files {
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}

	_, doc := loadServerDoc(t, filepath.Join(dir, "main.ahoy"))

	cases := []struct {
		name      string
		line, col int
		want      string
	}{
		{"plain path", 1, 10, filepath.Join(dir, "lib.ahoy")},
		{"namespace", 2, 8, filepath.Join(dir, "raylib.h")},
		{"namespaced path", 2, 15, filepath.Join(dir, "raylib.h")},
		{"directory package", 3, 12, filepath.Join(dir, "engine", "core.ahoy")},
	}
	for _, tc := range cases {
		loc := importDefinitionLocation(doc, tc.line, tc.col)
		if loc == nil {
			t.Errorf("%s: goto on import returned nothing", tc.name)
			continue
		}
		if got := string(loc.URI); got != "file://"+tc.want {
			t.Errorf("%s: got %s, want file://%s", tc.name, got, tc.want)
		}
	}

	// The `import` keyword itself is not a definition.
	if loc := importDefinitionLocation(doc, 1, 2); loc != nil {
		t.Errorf("goto on the import keyword should not resolve, got %s", loc.URI)
	}
}

// The reported Bell case: goto on the raylib import path must open the
// header, not report "no definition".
func TestGotoBellRaylibImport(t *testing.T) {
	path := filepath.Join("..", "bell", "editor", "settings.ahoy")
	if _, err := os.Stat(path); err != nil {
		t.Skip("bell editor not present")
	}
	_, doc := loadServerDoc(t, path)

	// Line 3: import "../../ahoy/repos/raylib/src/raylib.h"
	loc := importDefinitionLocation(doc, 2, 10)
	if loc == nil {
		t.Fatal("goto on the raylib import path found nothing")
	}
	want := filepath.Join("..", "ahoy", "repos", "raylib", "src", "raylib.h")
	if !strings.HasSuffix(string(loc.URI), want) {
		t.Errorf("import resolved to %s, want suffix %s", loc.URI, want)
	}
}
