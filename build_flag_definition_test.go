package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/uri"
)

// Build flags have no Ahoy declaration. Go-to-definition may point at the
// build script that passes -D FLAG, but never at documentation: matching
// `-D RELEASE` in a design note used to send `when RELEASE` to an unrelated
// Markdown file.
func TestFindBuildFlagDocLocation(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	scriptDir := filepath.Join(dir, "project")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(scriptDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("Pass -D DOC_ONLY for this design.\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scriptDir, "build.sh"), []byte("cc -D BUILD_ONLY main.c\n"), 0644); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(scriptDir, "main.ahoy")
	doc := &Document{URI: uri.URI("file://" + docPath)}

	if _, ok := findBuildFlagDocLocation("DOC_ONLY", doc); ok {
		t.Fatal("documentation must not be used as a build-flag definition")
	}
	loc, ok := findBuildFlagDocLocation("BUILD_ONLY", doc)
	if !ok {
		t.Fatal("expected the build script definition for BUILD_ONLY")
	}
	if !strings.HasSuffix(string(loc.URI), "build.sh") {
		t.Fatalf("expected build.sh, got %s", loc.URI)
	}
}

// A real project flag resolves to the run script, not to a document that
// happens to mention it.
func TestFindBuildFlagSkipsMarkdownInRepository(t *testing.T) {
	docPath := filepath.Join("..", "bell", "editor", "main.ahoy")
	if _, err := os.Stat(docPath); err != nil {
		t.Skip("bell editor not present")
	}
	doc := &Document{URI: uri.URI("file://" + filepath.Clean(docPath))}

	if loc, ok := findBuildFlagDocLocation("BACKEND_RAYLIB", doc); ok {
		if strings.HasSuffix(string(loc.URI), ".md") {
			t.Fatalf("build flag resolved to Markdown: %s", loc.URI)
		}
		if !strings.HasSuffix(string(loc.URI), "run.sh") {
			t.Fatalf("expected bell/run.sh, got %s", loc.URI)
		}
	}
	if _, ok := findBuildFlagDocLocation("EDITOR_EXPORT_BARS", doc); ok {
		// It is only mentioned in HANDOFF.md; that is not a definition.
		t.Fatal("doc-only flag must not resolve")
	}
}
