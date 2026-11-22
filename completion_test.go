package main

import (
	"strings"
	"testing"

	"ahoy"
)

func TestCallParamsUsesParens(t *testing.T) {
	cases := map[string]string{
		"||":          "()",
		"|a, b|":      "(a, b)",
		"|substring|": "(substring)",
	}
	for in, want := range cases {
		if got := callParams(in); got != want {
			t.Errorf("callParams(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStdlibNamespaceRegistry(t *testing.T) {
	for _, ns := range ahoy.StdlibNamespaces() {
		members := ahoy.StdlibNamespaceMembers(ns)
		if len(members) == 0 {
			t.Errorf("namespace %q has no members", ns)
		}
		for member, canonical := range members {
			got, ok := ahoy.StdlibNamespaceFunction(ns, member)
			if !ok || got != canonical {
				t.Errorf("%s.%s resolved to %q,%v; want %q", ns, member, got, ok, canonical)
			}
		}
	}
	if !ahoy.IsStdlibNamespace("reflect") || ahoy.IsStdlibNamespace("not_a_namespace") {
		t.Error("namespace recognition is wrong")
	}
	// Ungrouped built-ins live under std; existing groups keep their names.
	if canonical, ok := ahoy.StdlibNamespaceFunction("std", "sb_add"); !ok || canonical != "sb_add" {
		t.Errorf("std.sb_add resolved to %q,%v", canonical, ok)
	}
	if _, ok := ahoy.StdlibNamespaceFunction("std", "math"); ok {
		t.Error("std.math must not exist; math is its own namespace")
	}
	// The reflect namespace has no stdlib functions; it folds at compile time.
	if _, ok := ahoy.StdlibNamespaceFunction("reflect", "field_count"); ok {
		t.Error("reflect calls must not resolve as stdlib calls")
	}
}

func TestStdlibParamsToCallArgs(t *testing.T) {
	if got := callArgsFromStdlibParams("x:float, y:float"); got != "(x, y)" {
		t.Errorf("got %q", got)
	}
	if got := callArgsFromStdlibParams(""); got != "()" {
		t.Errorf("got %q", got)
	}
	if strings.Contains(callArgsFromStdlibParams("path:string"), ":") {
		t.Error("type annotations must be stripped from insert text")
	}
}
