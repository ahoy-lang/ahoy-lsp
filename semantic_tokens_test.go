package main

import (
	"strings"
	"testing"

	"ahoy"
)

type decodedSemanticToken struct {
	line, column, length, kind, modifiers int
}

func decodeSemanticTokens(data []uint32) []decodedSemanticToken {
	line, col := 0, 0
	out := make([]decodedSemanticToken, 0, len(data)/5)
	for i := 0; i+4 < len(data); i += 5 {
		line += int(data[i])
		if data[i] == 0 {
			col += int(data[i+1])
		} else {
			col = int(data[i+1])
		}
		out = append(out, decodedSemanticToken{line, col, int(data[i+2]), int(data[i+3]), int(data[i+4])})
	}
	return out
}

func TestSemanticTokensUseRealColumnAndKinds(t *testing.T) {
	src := "program p\n@ main || do\n\tn: int = 42\n\tprint(n)\n$\n"
	doc := &Document{Content: src, Lines: strings.Split(src, "\n")}
	doc.Tokens = ahoy.Tokenize(src)
	tokens := decodeSemanticTokens(semanticTokensForDocument(doc))
	if len(tokens) == 0 {
		t.Fatal("no semantic tokens produced")
	}
	for _, tok := range tokens {
		if tok.line < 0 || tok.column < 0 || tok.length <= 0 {
			t.Fatalf("invalid token: %+v", tok)
		}
	}
	// The literal 42 starts after two tabs+spaces on line 3; the old AST
	// walker emitted column 0 for every token.
	foundNumber := false
	for _, tok := range tokens {
		if tok.line == 2 && tok.length == 2 && tok.kind == semNumber {
			foundNumber = true
			if tok.column < 9 {
				t.Fatalf("number column not source-accurate: %+v", tok)
			}
		}
	}
	if !foundNumber {
		t.Fatalf("missing number token: %+v", tokens)
	}
}

func TestSemanticTokensUseSourceWidthAndUTF16(t *testing.T) {
	src := "program p\n@ main || do\n\tprint(\"é😀\")\n\tx: int = 1_000\n$\n"
	doc := &Document{Content: src, Lines: strings.Split(src, "\n"), PositionEncoding: "utf-16"}
	doc.Tokens = ahoy.Tokenize(src)
	tokens := decodeSemanticTokens(semanticTokensForDocument(doc))
	foundString, foundNumber := false, false
	for _, tok := range tokens {
		if tok.line == 2 && tok.kind == semString {
			foundString = true
			if tok.column != 7 || tok.length != 5 {
				t.Fatalf("string span is not source-accurate UTF-16: %+v", tok)
			}
		}
		if tok.line == 3 && tok.kind == semNumber {
			foundNumber = true
			if tok.length != 5 {
				t.Fatalf("numeric underscore width was lost: %+v", tok)
			}
		}
	}
	if !foundString || !foundNumber {
		t.Fatalf("expected string and number tokens: %+v", tokens)
	}
}

func TestSemanticTokenLegendAdvertised(t *testing.T) {
	cap := semanticTokensProviderCapability()
	legend, ok := cap["legend"].(map[string]interface{})
	if !ok {
		t.Fatal("semantic token legend missing")
	}
	types, ok := legend["tokenTypes"].([]string)
	if !ok || len(types) <= semConstant {
		t.Fatalf("legend token types incomplete: %v", legend)
	}
	mods, ok := legend["tokenModifiers"].([]string)
	if !ok || len(mods) <= 3 {
		t.Fatalf("legend modifiers incomplete: %v", legend)
	}
	if cap["full"] != true {
		t.Fatal("full semantic token requests are not advertised")
	}
}
