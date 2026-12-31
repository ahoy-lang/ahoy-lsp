package main

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

func (s *Server) handleDocumentSymbol(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DocumentSymbolParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.AST == nil {
		return reply(ctx, nil, nil)
	}
	doc.blockOnce.Do(doc.buildBlockMatches)
	symbols := documentSymbolsFromAST(doc)
	return reply(ctx, symbols, nil)
}

func documentSymbolsFromAST(doc *Document) []protocol.DocumentSymbol {
	var symbols []protocol.DocumentSymbol
	endForStart := func(start int) int {
		end := start
		for endLine, startLine := range doc.blockMatches {
			if startLine == start && endLine > end {
				end = endLine
			}
		}
		return end
	}
	lineColumn := func(line0 int, name string) int {
		if line0 < 0 || line0 >= len(doc.Lines) {
			return 0
		}
		idx := strings.Index(doc.Lines[line0], name)
		if idx < 0 {
			return 0
		}
		return byteOffsetToLSPCharacter(doc.Lines[line0], idx, doc.PositionEncoding)
	}
	for _, node := range doc.AST.Children {
		if node == nil || node.Value == "" {
			continue
		}
		var kind protocol.SymbolKind
		switch node.Type {
		case ahoy.NODE_FUNCTION:
			kind = protocol.SymbolKindFunction
		case ahoy.NODE_STRUCT_DECLARATION:
			kind = protocol.SymbolKindStruct
		case ahoy.NODE_ENUM_DECLARATION:
			kind = protocol.SymbolKindEnum
		case ahoy.NODE_CONSTANT_DECLARATION:
			kind = protocol.SymbolKindConstant
		case ahoy.NODE_VARIABLE_DECLARATION, ahoy.NODE_ASSIGNMENT:
			kind = protocol.SymbolKindVariable
		default:
			continue
		}
		startLine := node.Line - 1
		if startLine < 0 {
			continue
		}
		endLine := endForStart(startLine)
		if endLine < startLine {
			endLine = findLastLine(node) - 1
		}
		if endLine < startLine {
			endLine = startLine
		}
		column := lineColumn(startLine, node.Value)
		selection := protocol.Range{
			Start: protocol.Position{Line: uint32(startLine), Character: uint32(column)},
			End:   protocol.Position{Line: uint32(startLine), Character: uint32(column + len(node.Value))},
		}
		full := protocol.Range{Start: protocol.Position{Line: uint32(startLine)}, End: protocol.Position{Line: uint32(endLine)}}
		if endLine < len(doc.Lines) {
			full.End.Character = uint32(byteOffsetToLSPCharacter(doc.Lines[endLine], len(doc.Lines[endLine]), doc.PositionEncoding))
		}
		symbol := protocol.DocumentSymbol{Name: node.Value, Kind: kind, Range: full, SelectionRange: selection, Detail: node.DataType}
		if node.Type == ahoy.NODE_FUNCTION && len(node.Children) > 0 {
			for _, param := range node.Children[0].Children {
				if param == nil || param.Value == "" {
					continue
				}
				line := param.Line - 1
				if line < 0 {
					line = startLine
				}
				col := lineColumn(line, param.Value)
				symbol.Children = append(symbol.Children, protocol.DocumentSymbol{
					Name: param.Value, Kind: protocol.SymbolKindVariable, Detail: param.DataType,
					Range:          protocol.Range{Start: protocol.Position{Line: uint32(line), Character: uint32(col)}, End: protocol.Position{Line: uint32(line), Character: uint32(col + len(param.Value))}},
					SelectionRange: protocol.Range{Start: protocol.Position{Line: uint32(line), Character: uint32(col)}, End: protocol.Position{Line: uint32(line), Character: uint32(col + len(param.Value))}},
				})
			}
		}
		if node.Type == ahoy.NODE_STRUCT_DECLARATION || node.Type == ahoy.NODE_ENUM_DECLARATION {
			for _, child := range node.Children {
				if child == nil || child.Value == "" {
					continue
				}
				line := child.Line - 1
				if line < 0 {
					line = startLine
				}
				col := lineColumn(line, child.Value)
				childKind := protocol.SymbolKindField
				if node.Type == ahoy.NODE_ENUM_DECLARATION {
					childKind = protocol.SymbolKindEnumMember
				}
				rng := protocol.Range{Start: protocol.Position{Line: uint32(line), Character: uint32(col)}, End: protocol.Position{Line: uint32(line), Character: uint32(col + len(child.Value))}}
				symbol.Children = append(symbol.Children, protocol.DocumentSymbol{Name: child.Value, Kind: childKind, Detail: child.DataType, Range: rng, SelectionRange: rng})
			}
		}
		symbols = append(symbols, symbol)
	}
	sort.Slice(symbols, func(i, j int) bool { return symbols[i].Range.Start.Line < symbols[j].Range.Start.Line })
	return symbols
}

func shouldIncludeInOutline(sym *Symbol) bool {
	switch sym.Kind {
	case SymbolKindFunction, SymbolKindEnum, SymbolKindStruct, SymbolKindConstant, SymbolKindVariable:
		return true
	default:
		return false
	}
}

func symbolToDocumentSymbol(sym *Symbol) protocol.DocumentSymbol {
	// Symbol columns are 1-based byte offsets into the full line.
	charCol := sym.Column - 1
	if charCol < 0 {
		charCol = 0
	}
	docSymbol := protocol.DocumentSymbol{
		Name: sym.Name,
		Kind: symbolKindToProtocol(sym.Kind),
		Range: protocol.Range{
			Start: protocol.Position{
				Line:      uint32(sym.Line - 1),
				Character: uint32(charCol),
			},
			End: protocol.Position{
				Line:      uint32(sym.Line - 1),
				Character: uint32(charCol + len(sym.Name)),
			},
		},
		SelectionRange: protocol.Range{
			Start: protocol.Position{
				Line:      uint32(sym.Line - 1),
				Character: uint32(charCol),
			},
			End: protocol.Position{
				Line:      uint32(sym.Line - 1),
				Character: uint32(charCol + len(sym.Name)),
			},
		},
	}

	// Add type detail
	if sym.Type != "" {
		docSymbol.Detail = sym.Type
	}

	// Note: Children handling removed to prevent circular references and memory leaks
	// Symbols are now shown flat without hierarchical nesting

	return docSymbol
}

func shouldIncludeAsChild(sym *Symbol) bool {
	switch sym.Kind {
	case SymbolKindParameter, SymbolKindEnumValue, SymbolKindStructField:
		return true
	default:
		return false
	}
}

func symbolKindToProtocol(kind SymbolKind) protocol.SymbolKind {
	switch kind {
	case SymbolKindFunction:
		return protocol.SymbolKindFunction
	case SymbolKindVariable:
		return protocol.SymbolKindVariable
	case SymbolKindParameter:
		return protocol.SymbolKindVariable
	case SymbolKindEnum:
		return protocol.SymbolKindEnum
	case SymbolKindEnumValue:
		return protocol.SymbolKindEnumMember
	case SymbolKindStruct:
		return protocol.SymbolKindStruct
	case SymbolKindStructField:
		return protocol.SymbolKindField
	case SymbolKindConstant:
		return protocol.SymbolKindConstant
	default:
		return protocol.SymbolKindVariable
	}
}
