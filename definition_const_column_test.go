package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Go to definition on a member of a grouped constant declaration must land
// the cursor on the name itself, not just its line. Regression test: every
// member of `(A, B = 15, C, D)::int = 5` resolved to the right line but the
// symbol carried Column 0, so the cursor stayed at character 0 instead of
// moving to the keyword (char 77 for the last member below).
func TestGotoGroupedConstantLandsOnName(t *testing.T) {
	dir := t.TempDir()

	declLine := `(INITIAL_HAND_SIZE, INITIAL_DECK_COUNT = 15, ENEMY_INITIAL_PLACEMENT_COUNT, MAX_ENEMY_PLACEMENT_ATTEMPTS)::int = 5`
	mainSrc := "program p\n" + declLine + "\n\n@ main || void do\n\tprint(MAX_ENEMY_PLACEMENT_ATTEMPTS)\n\tprint(INITIAL_HAND_SIZE)\n$\n"
	mainPath := filepath.Join(dir, "main.ahoy")
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0644); err != nil {
		t.Fatal(err)
	}

	_, doc := loadServerDoc(t, mainPath)

	for _, name := range []string{"INITIAL_HAND_SIZE", "INITIAL_DECK_COUNT", "ENEMY_INITIAL_PLACEMENT_COUNT", "MAX_ENEMY_PLACEMENT_ATTEMPTS"} {
		_, sym := findDefinitionTarget(doc, name, 5, 8)
		if sym == nil {
			t.Fatalf("goto on %s found nothing", name)
		}
		if sym.Line != 2 {
			t.Errorf("%s resolved to line %d, want 2", name, sym.Line)
		}
		// Parser columns are 1-based byte offsets into the declaration line.
		wantCol := strings.Index(declLine, name) + 1
		if sym.Column != wantCol {
			t.Errorf("%s resolved to column %d, want %d", name, sym.Column, wantCol)
		}
		// The range go-to-definition reports is 0-based: the last member
		// must start exactly at character 77 of its line.
		start, end := symbolNameByteRange(sym)
		if start != strings.Index(declLine, name) {
			t.Errorf("%s goto starts at character %d, want %d", name, start, strings.Index(declLine, name))
		}
		if end != start+len(name) {
			t.Errorf("%s goto ends at character %d, want %d", name, end, start+len(name))
		}
	}
}

// Plain `NAME::type = value` constants carry their column too, so they land
// on the name as well.
func TestGotoPlainConstantLandsOnName(t *testing.T) {
	dir := t.TempDir()

	declLine := `MAX_RETRIES::int = 3`
	mainSrc := "program p\n" + declLine + "\n\n@ main || void do\n\tprint(MAX_RETRIES)\n$\n"
	mainPath := filepath.Join(dir, "main.ahoy")
	if err := os.WriteFile(mainPath, []byte(mainSrc), 0644); err != nil {
		t.Fatal(err)
	}

	_, doc := loadServerDoc(t, mainPath)

	_, sym := findDefinitionTarget(doc, "MAX_RETRIES", 5, 8)
	if sym == nil {
		t.Fatal("goto on MAX_RETRIES found nothing")
	}
	if sym.Line != 2 {
		t.Errorf("MAX_RETRIES resolved to line %d, want 2", sym.Line)
	}
	if wantCol := strings.Index(declLine, "MAX_RETRIES") + 1; sym.Column != wantCol {
		t.Errorf("MAX_RETRIES resolved to column %d, want %d", sym.Column, wantCol)
	}
}

func TestSymbolNameByteRange(t *testing.T) {
	// 1-based parser column -> 0-based LSP character.
	s := &Symbol{Name: "MAX_ENEMY_PLACEMENT_ATTEMPTS", Column: 78}
	if start, end := symbolNameByteRange(s); start != 77 || end != 77+len(s.Name) {
		t.Errorf("got range %d-%d, want 77-%d", start, end, 77+len(s.Name))
	}
	// Symbols without a recorded column still point at the line start.
	legacy := &Symbol{Name: "SOMETHING", Column: 0}
	if start, end := symbolNameByteRange(legacy); start != 0 || end != len(legacy.Name) {
		t.Errorf("got range %d-%d, want 0-%d", start, end, len(legacy.Name))
	}
}
