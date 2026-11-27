package main

import (
	"strings"

	"ahoy"
	"go.lsp.dev/protocol"
)

// formattingEdits formats the document and returns one full-document edit, or
// no edits when the text is already canonical. It uses the same formatter as
// `ahoy-bin -format`, so the CLI and the LSP can never drift apart.
func formattingEdits(content string) []protocol.TextEdit {
	formatted := ahoy.FormatSource(content)
	if formatted == content {
		return []protocol.TextEdit{}
	}

	lines := strings.Split(content, "\n")
	endLine := len(lines) - 1
	endCharacter := 0
	if endLine >= 0 {
		endCharacter = len(lines[endLine])
	}

	return []protocol.TextEdit{
		{
			Range: protocol.Range{
				Start: protocol.Position{Line: 0, Character: 0},
				End: protocol.Position{
					Line:      uint32(endLine),
					Character: uint32(endCharacter),
				},
			},
			NewText: formatted,
		},
	}
}
