package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Contract method names and parameters are declarations, not uses. The LSP
// used to walk into the contract declaration and report every method
// (open, draw_rect, ...) and every generated parameter name (p0, p1, ...) as
// an unresolved variable. This is the regression guard for that noise.
func TestContractDeclarationsAreNotIdentifierErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.ahoy")
	src := `program p

contract Backend:
	open |(p0, p1: int), p2: string| void
	shade |(p0, p1, p2: float), p3: int| void
	close || void
$

struct S:
	n: int
$

@ (self S) open |(p0, p1: int), p2: string| void:
	print(p0 + p1)
$

@ (self S) shade |(p0, p1, p2: float), p3: int| void:
	print(p0 + p1 + p2)
$

@ (self S) close || void:
	print("close")
$

@ main ||:
	s: S = S{n: 1}
	b: Backend = Backend.from(s)
	b.open(1, 2, "x")
	b.shade(0.5, 1.5, 2.5, 3)
	b.close()
$
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	_, doc := loadServerDoc(t, path)
	for _, diag := range collectDiagnostics(doc) {
		msg := strings.ToLower(diag.Message)
		if strings.Contains(msg, "not found") || strings.Contains(msg, "not declared") {
			t.Errorf("false diagnostic at line %d: %s", diag.Range.Start.Line+1, diag.Message)
		}
	}
}
