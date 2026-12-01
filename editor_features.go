package main

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func (s *Server) handleFoldingRange(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.FoldingRangeParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.FoldingRange{}, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, []protocol.FoldingRange{}, nil)
	}
	doc.blockOnce.Do(doc.buildBlockMatches)
	ranges := make([]protocol.FoldingRange, 0, len(doc.blockMatches))
	for end, start := range doc.blockMatches {
		if end > start {
			ranges = append(ranges, protocol.FoldingRange{StartLine: uint32(start), EndLine: uint32(end - 1)})
		}
	}
	// Fold consecutive comment blocks as a unit. Block comments are already
	// one region from `/?` through `?/`, including their interior lines.
	isCommentStart := func(s string) bool {
		t := strings.TrimSpace(s)
		return strings.HasPrefix(t, "?") || strings.HasPrefix(t, "/?")
	}
	inBlock := false
	for i := 0; i < len(doc.Lines); {
		start := i
		_, after := maskBlockCommentLine(doc.Lines[i], inBlock)
		if !inBlock && !isCommentStart(doc.Lines[i]) {
			i++
			inBlock = after
			continue
		}
		inBlock = after
		for i+1 < len(doc.Lines) && (inBlock || isCommentStart(doc.Lines[i+1])) {
			_, inBlock = maskBlockCommentLine(doc.Lines[i+1], inBlock)
			i++
		}
		if i > start {
			ranges = append(ranges, protocol.FoldingRange{StartLine: uint32(start), EndLine: uint32(i), Kind: protocol.CommentFoldingRange})
		}
		i++
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].StartLine < ranges[j].StartLine })
	return reply(ctx, ranges, nil)
}

func (s *Server) handleDocumentHighlight(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DocumentHighlightParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.DocumentHighlight{}, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.AST == nil {
		return reply(ctx, []protocol.DocumentHighlight{}, nil)
	}
	symbol := s.findSymbolAtPosition(doc, params.Position)
	if symbol == nil {
		return reply(ctx, []protocol.DocumentHighlight{}, nil)
	}
	locations := s.findAllReferencesForSymbol(doc, symbol, params.Position)
	highlights := make([]protocol.DocumentHighlight, 0, len(locations))
	for _, location := range locations {
		localizeLocationWithDoc(&location, doc)
		kind := protocol.DocumentHighlightKindRead
		if location.Range.Start.Line == uint32(symbol.Line-1) {
			kind = protocol.DocumentHighlightKindWrite
		}
		highlights = append(highlights, protocol.DocumentHighlight{Range: location.Range, Kind: kind})
	}
	return reply(ctx, highlights, nil)
}

func (s *Server) handleWorkspaceSymbol(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.WorkspaceSymbolParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.SymbolInformation{}, nil)
	}
	query := strings.ToLower(params.Query)
	type key struct {
		uri, name string
		line      int
	}
	seen := make(map[key]bool)
	results := []protocol.SymbolInformation{}
	addDoc := func(doc *Document, pkgURI uri.URI, symbols *SymbolTable) {
		if symbols == nil || symbols.GlobalScope == nil {
			return
		}
		for _, sym := range symbols.GlobalScope.Symbols {
			if sym == nil || sym.Line <= 0 || sym.Kind == SymbolKindParameter || sym.Kind == SymbolKindStructField || sym.Kind == SymbolKindEnumValue {
				continue
			}
			if query != "" && !strings.Contains(strings.ToLower(sym.Name), query) {
				continue
			}
			docURI := pkgURI
			if docURI == "" {
				docURI = doc.URI
			}
			k := key{string(docURI), sym.Name, sym.Line}
			if seen[k] {
				continue
			}
			seen[k] = true
			line := doc.Lines
			if pkgURI != "" {
				if pf := doc.PackageFiles[pkgURI]; pf != nil {
					line = strings.Split(pf.Content, "\n")
				}
			}
			startCol := sym.Column
			if startCol < 0 {
				startCol = 0
			}
			endCol := startCol + len(sym.Name)
			encoding := doc.PositionEncoding
			if len(line) >= sym.Line {
				startCol = byteOffsetToLSPCharacter(line[sym.Line-1], startCol, encoding)
				endCol = byteOffsetToLSPCharacter(line[sym.Line-1], endCol, encoding)
			}
			results = append(results, protocol.SymbolInformation{
				Name: sym.Name, Kind: symbolKindToProtocol(sym.Kind),
				Location: protocol.Location{URI: protocol.URI(docURI), Range: protocol.Range{
					Start: protocol.Position{Line: uint32(sym.Line - 1), Character: uint32(startCol)},
					End:   protocol.Position{Line: uint32(sym.Line - 1), Character: uint32(endCol)},
				}},
				ContainerName: extractProgramName(doc.AST),
			})
		}
	}
	s.mu.RLock()
	docs := make([]*Document, 0, len(s.documents))
	for _, doc := range s.documents {
		docs = append(docs, doc)
	}
	s.mu.RUnlock()
	for _, doc := range docs {
		addDoc(doc, "", doc.SymbolTable)
		for pkgURI, pf := range doc.PackageFiles {
			if pf != nil {
				addDoc(doc, pkgURI, pf.Symbols)
			}
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Name != results[j].Name {
			return results[i].Name < results[j].Name
		}
		return results[i].Location.URI < results[j].Location.URI
	})
	if len(results) > 500 {
		results = results[:500]
	}
	return reply(ctx, results, nil)
}

func (s *Server) handleSelectionRange(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.SelectionRangeParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.SelectionRange{}, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, []protocol.SelectionRange{}, nil)
	}
	doc.blockOnce.Do(doc.buildBlockMatches)
	results := make([]protocol.SelectionRange, 0, len(params.Positions))
	for _, position := range params.Positions {
		if int(position.Line) >= len(doc.Lines) {
			continue
		}
		line := doc.Lines[position.Line]
		character := lspCharacterToByte(line, int(position.Character), doc.PositionEncoding)
		start, end := character, character
		for start > 0 && isWordChar(rune(line[start-1])) {
			start--
		}
		for end < len(line) && isWordChar(rune(line[end])) {
			end++
		}
		if start == end {
			start, end = 0, len(line)
		}
		wordRange := protocol.Range{
			Start: protocol.Position{Line: position.Line, Character: uint32(byteOffsetToLSPCharacter(line, start, doc.PositionEncoding))},
			End:   protocol.Position{Line: position.Line, Character: uint32(byteOffsetToLSPCharacter(line, end, doc.PositionEncoding))},
		}
		lineRange := protocol.Range{Start: protocol.Position{Line: position.Line}, End: protocol.Position{Line: position.Line, Character: uint32(byteOffsetToLSPCharacter(line, len(line), doc.PositionEncoding))}}
		selection := &protocol.SelectionRange{Range: wordRange, Parent: &protocol.SelectionRange{Range: lineRange}}
		type interval struct{ start, end int }
		intervals := make([]interval, 0)
		for endLine, startLine := range doc.blockMatches {
			if startLine <= int(position.Line) && int(position.Line) <= endLine {
				intervals = append(intervals, interval{startLine, endLine})
			}
		}
		sort.Slice(intervals, func(i, j int) bool { return intervals[i].end-intervals[i].start < intervals[j].end-intervals[j].start })
		parent := selection.Parent
		for _, block := range intervals {
			next := &protocol.SelectionRange{Range: protocol.Range{
				Start: protocol.Position{Line: uint32(block.start)},
				End:   protocol.Position{Line: uint32(block.end), Character: uint32(byteOffsetToLSPCharacter(doc.Lines[block.end], len(doc.Lines[block.end]), doc.PositionEncoding))},
			}}
			parent.Parent = next
			parent = next
		}
		results = append(results, *selection)
	}
	return reply(ctx, results, nil)
}
