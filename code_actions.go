package main

import (
	"context"
	"encoding/json"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

func (s *Server) handleCodeAction(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	baseReply := reply
	reply = func(ctx context.Context, result interface{}, err error) error {
		s.localizeNavigationResult(result)
		return baseReply(ctx, result, err)
	}
	var params protocol.CodeActionParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.CodeAction{}, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.SymbolTable == nil || doc.Content == "" {
		return reply(ctx, []protocol.CodeAction{}, nil)
	}
	actions := []protocol.CodeAction{}
	for i, diagnostic := range params.Context.Diagnostics {
		if i >= 5 || len(actions) >= 10 || ctx.Err() != nil {
			break
		}
		actions = append(actions, generateQuickFixes(doc, diagnostic)...)
	}
	if len(actions) < 8 && ctx.Err() == nil {
		actions = append(actions, generateContextActions(doc, params.Range)...)
	}
	if len(actions) > 15 {
		actions = actions[:15]
	}
	return reply(ctx, actions, nil)
}

// fixFromDiagnosticData decodes the structured fix we attach to compiler
// diagnostics (protocol.Diagnostic.Data). It survives the JSON round-trip
// through the editor, so fixes are driven by data, never by message text.
func fixFromDiagnosticData(doc *Document, data interface{}) *ahoy.DiagnosticFix {
	if data == nil {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	var fix ahoy.DiagnosticFix
	if err := json.Unmarshal(raw, &fix); err != nil || len(fix.Edits) == 0 {
		return nil
	}
	_ = doc
	return &fix
}

func validatePosForEdit(doc *Document, line, col int) protocol.Position {
	if line < 1 {
		line = 1
	}
	if col < 1 {
		col = 1
	}
	lineText := ""
	if doc != nil && line <= len(doc.Lines) {
		lineText = doc.Lines[line-1]
	}
	enc := "utf-16"
	if doc != nil && doc.PositionEncoding != "" {
		enc = doc.PositionEncoding
	}
	return protocol.Position{
		Line:      uint32(line - 1),
		Character: uint32(byteOffsetToLSPCharacter(lineText, col-1, enc)),
	}
}

func codeActionFromFix(doc *Document, diagnostic protocol.Diagnostic, fix *ahoy.DiagnosticFix) []protocol.CodeAction {
	var edits []protocol.TextEdit
	for _, e := range fix.Edits {
		endLine := e.EndLine
		if endLine == 0 {
			endLine = e.Line
		}
		endCol := e.EndColumn
		if endCol == 0 {
			endCol = e.Column
		}
		edits = append(edits, protocol.TextEdit{
			Range: protocol.Range{
				Start: validatePosForEdit(doc, e.Line, e.Column),
				End:   validatePosForEdit(doc, endLine, endCol),
			},
			NewText: e.Text,
		})
	}
	title := fix.Title
	if title == "" {
		title = "Apply fix"
	}
	return []protocol.CodeAction{{
		Title: title,
		Kind:  protocol.QuickFix,
		Edit: &protocol.WorkspaceEdit{
			Changes: map[protocol.DocumentURI][]protocol.TextEdit{
				doc.URI: edits,
			},
		},
		Diagnostics: []protocol.Diagnostic{diagnostic},
	}}
}

func generateQuickFixes(doc *Document, diagnostic protocol.Diagnostic) []protocol.CodeAction {
	actions := []protocol.CodeAction{}
	if doc == nil {
		return actions
	}
	// Structured fixes attached by the compiler (== -> is, && -> and,
	// missing pipes, did-you-mean replacements, etc.).
	if fix := fixFromDiagnosticData(doc, diagnostic.Data); fix != nil {
		actions = append(actions, codeActionFromFix(doc, diagnostic, fix)...)
	}
	// Fix misplaced program declaration (LSP-specific diagnostic).
	if strings.Contains(diagnostic.Message, "Program declaration must be on the first line") ||
		diagnostic.Code == "program-position" {
		if action := createMoveProgramToTopAction(doc, diagnostic); action != nil {
			actions = append(actions, *action)
		}
	}
	return actions
}

func generateContextActions(doc *Document, rng protocol.Range) []protocol.CodeAction {
	actions := []protocol.CodeAction{}
	if doc == nil || doc.Lines == nil {
		return actions
	}
	if int(rng.Start.Line) >= len(doc.Lines) || int(rng.Start.Line) < 0 {
		return actions
	}
	line := doc.Lines[rng.Start.Line]
	if len(line) > maxLineLength || len(line) > maxCodeActionLineLength {
		return actions
	}
	trimmed := strings.TrimSpace(line)
	// Offer to document a real Ahoy declaration (`@ name ...`). This
	// previously matched the removed `func ` keyword and did nothing useful.
	if strings.HasPrefix(trimmed, "@") {
		action := protocol.CodeAction{
			Title: "Add function documentation",
			Kind:  protocol.Refactor,
			Edit: &protocol.WorkspaceEdit{
				Changes: map[protocol.DocumentURI][]protocol.TextEdit{
					doc.URI: {{
						Range: protocol.Range{
							Start: protocol.Position{Line: rng.Start.Line, Character: 0},
							End:   protocol.Position{Line: rng.Start.Line, Character: 0},
						},
						NewText: "? Function description\n",
					}},
				},
			},
		}
		actions = append(actions, action)
	}
	return actions
}

// findSimilarNames finds variable names similar to the given name using Levenshtein distance
func findSimilarNames(symbolTable *SymbolTable, name string) []string {
	if symbolTable == nil {
		return nil
	}

	suggestions := []string{}
	allSymbols := symbolTable.GetAllSymbols()

	// Strict limit to prevent hanging
	maxCheck := 50
	checked := 0

	for _, sym := range allSymbols {
		if checked >= maxCheck {
			break
		}

		if sym == nil {
			continue
		}

		if sym.Kind == SymbolKindVariable || sym.Kind == SymbolKindFunction || sym.Kind == SymbolKindParameter {
			checked++
			// Calculate similarity (simple version)
			if isSimilar(name, sym.Name) {
				suggestions = append(suggestions, sym.Name)
				// Stop early if we have enough
				if len(suggestions) >= 2 {
					break
				}
			}
		}
	}

	return suggestions
}

// isSimilar checks if two names are similar (simple heuristic)
func isSimilar(a, b string) bool {
	// Same length and similar characters
	if len(a) == len(b) {
		diff := 0
		for i := 0; i < len(a); i++ {
			if a[i] != b[i] {
				diff++
			}
		}
		return diff <= 2
	}

	// One character different in length
	if abs(len(a)-len(b)) == 1 {
		// Check if one is substring of other with one char difference
		longer, shorter := a, b
		if len(b) > len(a) {
			longer, shorter = b, a
		}

		for i := 0; i < len(longer); i++ {
			// Try removing character at position i
			test := longer[:i] + longer[i+1:]
			if test == shorter {
				return true
			}
		}
	}

	// Check if names start the same way
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	if minLen >= 3 {
		same := 0
		for i := 0; i < minLen; i++ {
			if a[i] == b[i] {
				same++
			} else {
				break
			}
		}
		// At least 60% of shorter string matches from start
		return float64(same)/float64(minLen) >= 0.6
	}

	return false
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// Helper function to check if a node at a position matches a pattern
func nodeMatchesPattern(node *ahoy.ASTNode, pattern string) bool {
	if node == nil {
		return false
	}

	switch pattern {
	case "assignment":
		return node.Type == ahoy.NODE_ASSIGNMENT || node.Type == ahoy.NODE_VARIABLE_DECLARATION
	case "function":
		return node.Type == ahoy.NODE_FUNCTION
	case "if":
		return node.Type == ahoy.NODE_IF_STATEMENT
	case "loop":
		return node.Type == ahoy.NODE_WHILE_LOOP ||
			node.Type == ahoy.NODE_FOR_LOOP ||
			node.Type == ahoy.NODE_FOR_RANGE_LOOP ||
			node.Type == ahoy.NODE_FOR_COUNT_LOOP
	default:
		return false
	}
}

// createMoveProgramToTopAction creates a code action to move program declaration to line 1
func createMoveProgramToTopAction(doc *Document, diagnostic protocol.Diagnostic) *protocol.CodeAction {
	if doc.AST == nil {
		return nil
	}

	// Find the program declaration node
	var programNode *ahoy.ASTNode
	var programText string
	var findProgram func(*ahoy.ASTNode)
	findProgram = func(node *ahoy.ASTNode) {
		if node == nil {
			return
		}
		if node.Type == ahoy.NODE_PROGRAM_DECLARATION {
			programNode = node
			return
		}
		for _, child := range node.Children {
			if programNode == nil {
				findProgram(child)
			}
		}
	}
	findProgram(doc.AST)

	if programNode == nil {
		return nil
	}

	// Get the program declaration text from the document
	if programNode.Line > 0 && programNode.Line <= len(doc.Lines) {
		programText = strings.TrimSpace(doc.Lines[programNode.Line-1])
	}

	if programText == "" {
		return nil
	}

	// Create text edits to:
	// 1. Remove program declaration from its current location
	// 2. Add it to the top of the file

	edits := []protocol.TextEdit{
		// Remove from current location
		{
			Range: protocol.Range{
				Start: protocol.Position{
					Line:      uint32(programNode.Line - 1),
					Character: 0,
				},
				End: protocol.Position{
					Line:      uint32(programNode.Line), // Include the newline
					Character: 0,
				},
			},
			NewText: "",
		},
		// Add to top of file
		{
			Range: protocol.Range{
				Start: protocol.Position{Line: 0, Character: 0},
				End:   protocol.Position{Line: 0, Character: 0},
			},
			NewText: programText + "\n\n",
		},
	}

	action := &protocol.CodeAction{
		Title:       "Move program declaration to top of file",
		Kind:        protocol.QuickFix,
		Diagnostics: []protocol.Diagnostic{diagnostic},
		Edit: &protocol.WorkspaceEdit{
			Changes: map[protocol.DocumentURI][]protocol.TextEdit{
				doc.URI: edits,
			},
		},
	}

	return action
}
