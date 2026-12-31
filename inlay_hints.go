package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

// InlayHint types for LSP (not in protocol library yet)
type InlayHintParams struct {
	TextDocument protocol.TextDocumentIdentifier `json:"textDocument"`
	Range        protocol.Range                  `json:"range"`
}

type InlayHint struct {
	Position     protocol.Position `json:"position"`
	Label        string            `json:"label"`
	Kind         int               `json:"kind,omitempty"`
	PaddingLeft  bool              `json:"paddingLeft,omitempty"`
	PaddingRight bool              `json:"paddingRight,omitempty"`
}

const (
	InlayHintKindType      = 1
	InlayHintKindParameter = 2
)

func (s *Server) handleInlayHint(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params InlayHintParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal inlay hint params: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, []InlayHint{}, nil)
	}

	var hints []InlayHint

	// Find all $ characters in the visible range and add hints for them
	startLine := int(params.Range.Start.Line)
	endLine := int(params.Range.End.Line)

	if startLine < 0 {
		startLine = 0
	}
	if endLine >= len(doc.Lines) {
		endLine = len(doc.Lines) - 1
	}

	for lineNum := startLine; lineNum <= endLine; lineNum++ {
		line := doc.Lines[lineNum]

		// Find all $ characters on this line
		for charPos, ch := range line {
			if ch == '$' {
				// Find the block start for this $
				if blockStart := findBlockStart(doc, lineNum); blockStart != nil {
					startLineNum := int(blockStart.Range.Start.Line)
					if startLineNum >= 0 && startLineNum < len(doc.Lines) {
						startLineContent := strings.TrimSpace(doc.Lines[startLineNum])

						// Create inlay hint text
						hintText := fmt.Sprintf(" %s (line %d)", startLineContent, startLineNum+1)

						// Add hint right after the $
						hint := InlayHint{
							Position: protocol.Position{
								Line:      uint32(lineNum),
								Character: uint32(byteOffsetToLSPCharacter(line, charPos+1, doc.PositionEncoding)),
							},
							Label:        hintText,
							Kind:         InlayHintKindType,
							PaddingLeft:  false,
							PaddingRight: false,
						}

						hints = append(hints, hint)
					}
				}
			}
		}
	}

	// Type hints for inferred declarations and parameter-name hints for
	// local function calls. These make hidden typing visible without
	// changing the document.
	if doc.AST != nil {
		funcParams := map[string][]string{}
		var collectParams func(*ahoy.ASTNode)
		collectParams = func(n *ahoy.ASTNode) {
			if n == nil {
				return
			}
			if n.Type == ahoy.NODE_FUNCTION && n.Method == nil && len(n.Children) > 0 && n.Children[0] != nil {
				var names []string
				for _, p := range n.Children[0].Children {
					if p != nil {
						names = append(names, p.Value)
					}
				}
				funcParams[n.Value] = names
			}
			for _, c := range n.Children {
				collectParams(c)
			}
		}
		collectParams(doc.AST)

		hintPos := func(lineIdx, byteCol int) (protocol.Position, string, bool) {
			if lineIdx < 0 || lineIdx >= len(doc.Lines) {
				return protocol.Position{}, "", false
			}
			lineText := doc.Lines[lineIdx]
			if byteCol < 0 {
				byteCol = 0
			}
			if byteCol > len(lineText) {
				byteCol = len(lineText)
			}
			return protocol.Position{
				Line:      uint32(lineIdx),
				Character: uint32(byteOffsetToLSPCharacter(lineText, byteCol, doc.PositionEncoding)),
			}, lineText, true
		}

		var walk func(*ahoy.ASTNode)
		walk = func(n *ahoy.ASTNode) {
			if n == nil {
				return
			}
			if n.Line > 0 && n.Line-1 >= startLine && n.Line-1 <= endLine {
				switch n.Type {
				case ahoy.NODE_VARIABLE_DECLARATION:
					if n.DataType == "" && n.Value != "" && n.Value != "_" && len(n.Children) == 1 && n.Column > 0 {
						if t := inferExpressionType(n.Children[0], doc); t != "" && t != "unknown" && t != "any" {
							if pos, _, ok := hintPos(n.Line-1, n.Column-1+len(n.Value)); ok {
								hints = append(hints, InlayHint{
									Position: pos,
									Label:    ": " + t,
									Kind:     InlayHintKindType,
								})
							}
						}
					}
				case ahoy.NODE_CALL:
					params := funcParams[n.Value]
					if len(params) == 0 || len(n.Children) == 0 || len(n.Children) > len(params) {
						break
					}
					for i, arg := range n.Children {
						if arg == nil || arg.Line <= 0 || arg.Column <= 0 {
							continue
						}
						if arg.Type == ahoy.NODE_BINARY_OP && arg.Value == "named_arg" {
							continue
						}
						if arg.Line-1 < startLine || arg.Line-1 > endLine {
							continue
						}
						if pos, _, ok := hintPos(arg.Line-1, arg.Column-1); ok {
							hints = append(hints, InlayHint{
								Position:     pos,
								Label:        params[i] + ":",
								Kind:         InlayHintKindParameter,
								PaddingRight: true,
							})
						}
					}
				}
			}
			for _, c := range n.Children {
				walk(c)
			}
		}
		walk(doc.AST)
	}

	sort.SliceStable(hints, func(i, j int) bool {
		if hints[i].Position.Line != hints[j].Position.Line {
			return hints[i].Position.Line < hints[j].Position.Line
		}
		return hints[i].Position.Character < hints[j].Position.Character
	})
	return reply(ctx, hints, nil)
}
