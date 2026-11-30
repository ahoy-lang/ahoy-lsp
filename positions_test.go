package main

import (
	"testing"

	"go.lsp.dev/protocol"
)

func TestApplyIncrementalChangesUTF8AndUTF16(t *testing.T) {
	base := "alpha\nbeta\n"
	change := contentChange{Text: "B", Range: &protocol.Range{
		Start: protocol.Position{Line: 1, Character: 0},
		End:   protocol.Position{Line: 1, Character: 1},
	}}
	for _, encoding := range []string{"utf-8", "utf-16"} {
		got, ok := applyContentChanges(base, []contentChange{change}, encoding)
		if !ok || got != "alpha\nBeta\n" {
			t.Fatalf("%s: got %q, %v", encoding, got, ok)
		}
	}

	unicodeBase := "a😀b\n"
	unicodeChange := contentChange{Text: "X", Range: &protocol.Range{
		Start: protocol.Position{Line: 0, Character: 3},
		End:   protocol.Position{Line: 0, Character: 4},
	}}
	got, ok := applyContentChanges(unicodeBase, []contentChange{unicodeChange}, "utf-16")
	if !ok || got != "a😀X\n" {
		t.Fatalf("utf-16 surrogate handling: got %q, %v", got, ok)
	}
}

func TestPositionConversionRoundTrip(t *testing.T) {
	line := "x😀yz"
	for _, offset := range []int{0, 1, 5, 6, len(line)} {
		units := byteOffsetToLSPCharacter(line, offset, "utf-16")
		if got := lspCharacterToByte(line, units, "utf-16"); got != offset {
			t.Fatalf("offset %d round trip = %d (units %d)", offset, got, units)
		}
	}
}
