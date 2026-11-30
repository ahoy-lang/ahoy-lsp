package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Goto definition on a stdlib function with a real C body should land in the
// generated C reference, on the function itself. Compiler builtins without a
// body keep falling back to the .ahoy signature file.
func TestStdlibGotoPrefersCImplementation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	cacheDir := filepath.Join(dir, "ahoy")
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		t.Fatal(err)
	}

	ahoySrc := strings.Join([]string{
		"? Ahoy Standard Library Reference",
		"? API REFERENCE",
		"? Arrays",
		"? array.push|arr:array, value:any| ? -> array",
		"? Built-in Functions",
		"? fs_list|dir:string| ? -> array[string]",
		"? print|value:any| ? -> void",
		"",
	}, "\n")
	cSrc := strings.Join([]string{
		"/* marker */",
		"/*",
		" * @ array_push |arr:array, value:any| array do ",
		" * ? Adds an element",
		" */",
		"AhoyArray* ahoy_array_push(AhoyArray* arr) {",
		"    return arr;",
		"}",
		"",
		"/*",
		" * @ fs_list |dir:string| array[string] do ",
		" * ? Lists a directory",
		" */",
		"AhoyArray* ahoy_std_fs_list(const char* dir) {",
		"    return 0;",
		"}",
		"",
		"/*",
		" * @ print |value:any| void do ",
		" * ? Prints a value",
		" */",
		"/* print is a compiler builtin */",
		"",
	}, "\n")

	ahoyPath := filepath.Join(cacheDir, "ahoy_stdlib.ahoy")
	cPath := filepath.Join(cacheDir, "ahoy_stdlib.c")
	if err := os.WriteFile(ahoyPath, []byte(ahoySrc), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cPath, []byte(cSrc), 0644); err != nil {
		t.Fatal(err)
	}

	// The loader is a sync.Once; reset it for this synthetic cache.
	stdlibLoadOnce = sync.Once{}
	stdlibMethods = nil
	stdlibPath = ""
	stdlibCPath = ""
	stdlibCLocs = nil
	loadStdlib()

	cases := []struct {
		name, objectType, wantLine string
		wantC                      bool
	}{
		{"push", "array", "ahoy_array_push", true},
		{"fs_list", "builtin", "ahoy_std_fs_list", true},
		{"print", "builtin", "? print|value:any|", false},
	}
	for _, tc := range cases {
		loc := getStdlibMethodLocation(tc.name, tc.objectType)
		if loc == nil {
			t.Fatalf("goto %s returned nothing", tc.name)
		}
		uri := string(loc.URI)
		wantFile := ahoyPath
		if tc.wantC {
			wantFile = cPath
		}
		if uri != "file://"+wantFile {
			t.Errorf("goto %s landed in %s, want %s", tc.name, uri, wantFile)
			continue
		}
		content, err := os.ReadFile(wantFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(content), "\n")
		line := lines[int(loc.Range.Start.Line)]
		if !strings.Contains(line, tc.wantLine) {
			t.Errorf("goto %s landed on %q, want a line containing %q", tc.name, line, tc.wantLine)
		}
	}
}
