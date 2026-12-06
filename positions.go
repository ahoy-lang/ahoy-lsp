package main

import (
	"strings"
	"unicode/utf8"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func lspCharacterToByte(line string, character int, encoding string) int {
	if character <= 0 {
		return 0
	}
	if encoding == "utf-8" {
		if character > len(line) {
			return len(line)
		}
		return character
	}
	units := 0
	for byteIndex := 0; byteIndex < len(line); {
		r, size := utf8.DecodeRuneInString(line[byteIndex:])
		width := 1
		if r > 0xFFFF {
			width = 2
		}
		if units+width > character {
			return byteIndex
		}
		units += width
		byteIndex += size
		if units == character {
			return byteIndex
		}
	}
	return len(line)
}

// symbolNameByteRange converts a symbol's 1-based parser column into the
// 0-based byte range of its name for LSP responses (localizeNavigationResult
// converts byte offsets to the client's encoding afterwards). Symbols
// produced before columns were tracked carry Column 0 and still point at
// the line start.
func symbolNameByteRange(sym *Symbol) (start, end int) {
	start = maxInt(sym.Column-1, 0)
	end = start + len(sym.Name)
	return start, end
}

func byteOffsetToLSPCharacter(line string, offset int, encoding string) int {
	if offset < 0 {
		return 0
	}
	if offset > len(line) {
		offset = len(line)
	}
	if encoding == "utf-8" {
		return offset
	}
	units := 0
	for byteIndex := 0; byteIndex < offset; {
		r, size := utf8.DecodeRuneInString(line[byteIndex:offset])
		units++
		if r > 0xFFFF {
			units++
		}
		byteIndex += size
	}
	return units
}

func positionToOffset(content string, position protocol.Position, encoding string) int {
	lineStart := 0
	for line := uint32(0); line < position.Line; line++ {
		idx := strings.IndexByte(content[lineStart:], '\n')
		if idx < 0 {
			return len(content)
		}
		lineStart += idx + 1
	}
	lineEnd := len(content)
	if idx := strings.IndexByte(content[lineStart:], '\n'); idx >= 0 {
		lineEnd = lineStart + idx
	}
	if lineEnd > lineStart && content[lineEnd-1] == '\r' {
		lineEnd--
	}
	return lineStart + lspCharacterToByte(content[lineStart:lineEnd], int(position.Character), encoding)
}

type contentChange struct {
	Range       *protocol.Range `json:"range,omitempty"`
	RangeLength uint32          `json:"rangeLength,omitempty"`
	Text        string          `json:"text"`
}

func (s *Server) localizeLocation(location *protocol.Location) {
	if location == nil {
		return
	}
	localizeLocationWithDoc(location, s.getDocument(uri.URI(location.URI)))
}

func localizeLocationWithDoc(location *protocol.Location, doc *Document) {
	if location == nil || doc == nil {
		return
	}
	localize := func(position *protocol.Position) {
		if int(position.Line) < len(doc.Lines) {
			position.Character = uint32(byteOffsetToLSPCharacter(doc.Lines[position.Line], int(position.Character), doc.PositionEncoding))
		}
	}
	localize(&location.Range.Start)
	localize(&location.Range.End)
}

func (s *Server) localizeNavigationResult(result interface{}) {
	switch value := result.(type) {
	case protocol.Location:
		s.localizeLocation(&value)
	case *protocol.Location:
		s.localizeLocation(value)
	case []protocol.Location:
		for i := range value {
			s.localizeLocation(&value[i])
		}
	case protocol.WorkspaceEdit:
		for docURI, edits := range value.Changes {
			for i := range edits {
				location := protocol.Location{URI: docURI, Range: edits[i].Range}
				s.localizeLocation(&location)
				edits[i].Range = location.Range
			}
			value.Changes[docURI] = edits
		}
	}
}

func applyContentChanges(content string, changes []contentChange, encoding string) (string, bool) {
	next := content
	for _, change := range changes {
		if change.Range == nil {
			next = change.Text
			continue
		}
		start := positionToOffset(next, change.Range.Start, encoding)
		end := positionToOffset(next, change.Range.End, encoding)
		if end < start {
			return content, false
		}
		next = next[:start] + change.Text + next[end:]
	}
	return next, true
}
