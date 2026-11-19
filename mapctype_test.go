package main

import "testing"

// C's free(void*) takes a generic pointer. Mapping void* to ahoy void made
// every free(someString) call warn "expected [void] got [string]".
func TestMapCTypeVoidPointerIsAny(t *testing.T) {
	if got := mapCTypeToAhoyType("void*"); got != "any" {
		t.Errorf("void* should map to any, got %q", got)
	}
	if got := mapCTypeToAhoyType("const void*"); got != "any" {
		t.Errorf("const void* should map to any, got %q", got)
	}
	if got := mapCTypeToAhoyType("void"); got != "void" {
		t.Errorf("bare void must stay void, got %q", got)
	}
	if got := mapCTypeToAhoyType("char*"); got != "string" {
		t.Errorf("char* must stay string, got %q", got)
	}
}
