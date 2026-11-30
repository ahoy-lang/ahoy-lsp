package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Built-ins declared in the compiler's stdlib registry are callable without
// a local declaration. The LSP used to keep a hand-copied list that drifted,
// so working calls such as sb_add/sb_add_float were reported as undefined.
func TestStdlibBuilderCallsAreNotFlagged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.ahoy")
	src := `program p

@ main || void do
	sb: sb_new()
	sb_add(sb, "hello")
	sb_add_int(sb, 42)
	sb_add_float(sb, 1.5)
	out: string = sb_text(sb)
	print(out)
$
`
	if err := os.WriteFile(path, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	_, doc := loadServerDoc(t, path)
	for _, diag := range collectDiagnostics(doc) {
		msg := strings.ToLower(diag.Message)
		if strings.Contains(msg, "sb_") || strings.Contains(msg, "not found") || strings.Contains(msg, "not defined") {
			t.Errorf("false diagnostic at line %d: %s", diag.Range.Start.Line+1, diag.Message)
		}
	}
}
