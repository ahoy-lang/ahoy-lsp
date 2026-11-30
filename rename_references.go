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

// handlePrepareRename checks if renaming is possible at the cursor position
func (s *Server) handlePrepareRename(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.PrepareRenameParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in rename_references.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.AST == nil {
		return reply(ctx, nil, nil)
	}

	// Find the symbol at the cursor position
	symbol := s.findSymbolAtPosition(doc, params.Position)
	if symbol == nil {
		return reply(ctx, nil, nil)
	}

	// Get the exact word boundaries from the line
	lineText := doc.Lines[params.Position.Line]
	params.Position.Character = uint32(lspCharacterToByte(lineText, int(params.Position.Character), doc.PositionEncoding))
	start := int(params.Position.Character)
	end := int(params.Position.Character)

	// Move start backward to find word start (including underscores)
	for start > 0 && isIdentifierCharRename(rune(lineText[start-1])) {
		start--
	}

	// Move end forward to find word end (including underscores)
	for end < len(lineText) && isIdentifierCharRename(rune(lineText[end])) {
		end++
	}

	// Return the range of the complete symbol
	result := protocol.Range{
		Start: protocol.Position{
			Line:      params.Position.Line,
			Character: uint32(byteOffsetToLSPCharacter(lineText, start, doc.PositionEncoding)),
		},
		End: protocol.Position{
			Line:      params.Position.Line,
			Character: uint32(byteOffsetToLSPCharacter(lineText, end, doc.PositionEncoding)),
		},
	}

	return reply(ctx, result, nil)
}

// handleRename performs the rename operation
func (s *Server) handleRename(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.RenameParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in rename_references.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.AST == nil {
		return reply(ctx, nil, nil)
	}

	baseReply := reply
	reply = func(ctx context.Context, result interface{}, err error) error {
		s.localizeNavigationResult(result)
		return baseReply(ctx, result, err)
	}

	// Find the symbol at the cursor position
	symbol := s.findSymbolAtPosition(doc, params.Position)
	if symbol == nil {
		return reply(ctx, nil, nil)
	}

	// Find all references to this symbol across the current document and
	// same-program files (includes declaration).
	locations := s.findAllReferencesForSymbol(doc, symbol, params.Position)

	// Deduplicate locations
	seen := make(map[string]bool)
	uniqueLocations := []protocol.Location{}
	for _, loc := range locations {
		key := fmt.Sprintf("%s:%d:%d", loc.URI, loc.Range.Start.Line, loc.Range.Start.Character)
		if !seen[key] {
			seen[key] = true
			uniqueLocations = append(uniqueLocations, loc)
		}
	}

	// Build workspace edit with sorted edits (reverse order to avoid offset issues)
	changes := make(map[protocol.DocumentURI][]protocol.TextEdit)
	for _, loc := range uniqueLocations {
		changes[loc.URI] = append(changes[loc.URI], protocol.TextEdit{
			Range:   loc.Range,
			NewText: params.NewName,
		})
	}

	// Sort edits from end to start for each URI.
	for docURI := range changes {
		edits := changes[docURI]
		sort.Slice(edits, func(i, j int) bool {
			if edits[i].Range.Start.Line != edits[j].Range.Start.Line {
				return edits[i].Range.Start.Line > edits[j].Range.Start.Line
			}
			return edits[i].Range.Start.Character > edits[j].Range.Start.Character
		})
		changes[docURI] = edits
	}

	result := protocol.WorkspaceEdit{
		Changes: changes,
	}

	return reply(ctx, result, nil)
}

// handleReferences finds all references to a symbol
func (s *Server) handleReferences(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.ReferenceParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in rename_references.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.AST == nil {
		return reply(ctx, []protocol.Location{}, nil)
	}

	baseReply := reply
	reply = func(ctx context.Context, result interface{}, err error) error {
		s.localizeNavigationResult(result)
		return baseReply(ctx, result, err)
	}

	// Find the symbol at the cursor position
	symbol := s.findSymbolAtPosition(doc, params.Position)
	if symbol == nil {
		return reply(ctx, []protocol.Location{}, nil)
	}

	// Find all references across the document and its package files.
	locations := s.findAllReferencesForSymbol(doc, symbol, params.Position)

	if !params.Context.IncludeDeclaration {
		if target, ok := identityForRequest(doc, symbol, params.Position); ok {
			filtered := locations[:0]
			for _, location := range locations {
				if location.URI == protocol.URI(target.URI) && int(location.Range.Start.Line) == target.Line-1 {
					continue
				}
				filtered = append(filtered, location)
			}
			locations = filtered
		}
	}

	seen := make(map[string]bool)
	unique := make([]protocol.Location, 0, len(locations))
	for _, loc := range locations {
		key := fmt.Sprintf("%s:%d:%d", loc.URI, loc.Range.Start.Line, loc.Range.Start.Character)
		if !seen[key] {
			seen[key] = true
			unique = append(unique, loc)
		}
	}
	return reply(ctx, unique, nil)
}

// findSymbolAtPosition finds the symbol at a given cursor position
func (s *Server) findSymbolAtPosition(doc *Document, pos protocol.Position) *Symbol {
	if doc.SymbolTable == nil {
		return nil
	}

	line := int(pos.Line) + 1
	col := int(pos.Character) + 1

	// Get the word at the cursor position
	if int(pos.Line) >= len(doc.Lines) {
		return nil
	}

	lineText := doc.Lines[pos.Line]
	pos.Character = uint32(lspCharacterToByte(lineText, int(pos.Character), doc.PositionEncoding))
	if int(pos.Character) >= len(lineText) {
		return nil
	}

	// Find word boundaries (including underscores)
	start := int(pos.Character)
	end := int(pos.Character)

	// Move start backward to find word start
	for start > 0 && isIdentifierCharRename(rune(lineText[start-1])) {
		start--
	}

	// Move end forward to find word end
	for end < len(lineText) && isIdentifierCharRename(rune(lineText[end])) {
		end++
	}

	if start == end {
		return nil
	}

	word := lineText[start:end]

	// Search the current file first, then program-wide declarations.
	if sym := doc.SymbolTable.LookupAtPosition(word, line, col); sym != nil {
		return sym
	}
	_, sym := findDefinitionTarget(doc, word, line, col)
	return sym
}

// findAllReferencesInPackage includes other files resolved from the same
// program directory. The LSP may not have them open as documents, so their
// cached PackageFile AST/content is used directly.
func (s *Server) findAllReferencesInPackage(doc *Document, name string, kind SymbolKind) []protocol.Location {
	if doc == nil {
		return nil
	}
	locations := s.findAllReferences(doc, name, kind)
	for uri, pf := range doc.PackageFiles {
		if pf == nil || pf.AST == nil || uri == doc.URI {
			continue
		}
		mirror := &Document{
			URI:     uri,
			Content: pf.Content,
			Lines:   strings.Split(pf.Content, "\n"),
			AST:     pf.AST,
		}
		locations = append(locations, s.findAllReferences(mirror, name, kind)...)
	}
	sort.Slice(locations, func(i, j int) bool {
		if locations[i].URI != locations[j].URI {
			return locations[i].URI < locations[j].URI
		}
		if locations[i].Range.Start.Line != locations[j].Range.Start.Line {
			return locations[i].Range.Start.Line < locations[j].Range.Start.Line
		}
		return locations[i].Range.Start.Character < locations[j].Range.Start.Character
	})
	return locations
}

// findAllReferences finds all references to a symbol in the document
func (s *Server) findAllReferences(doc *Document, name string, kind SymbolKind) []protocol.Location {
	var locations []protocol.Location

	// Track which positions we've already added to avoid duplicates
	addedPositions := make(map[string]bool)
	// Track which lines we've fully searched (when no column info)
	searchedLines := make(map[int]bool)

	// Walk the AST to find all uses of the symbol
	var walk func(*ahoy.ASTNode, int)
	walk = func(node *ahoy.ASTNode, depth int) {
		if node == nil || depth > maxASTDepth {
			return
		}

		// Check various node types that can reference the symbol
		shouldAdd := false

		switch node.Type {
		case ahoy.NODE_IDENTIFIER:
			// Variable/function references
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_CALL, ahoy.NODE_SPAWN:
			// Direct calls are not NODE_IDENTIFIER nodes, so rename/references
			// previously missed every function use while finding only its
			// declaration.
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_MEMBER_ACCESS:
			// Struct member access (obj.field)
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_FUNCTION:
			// Function declarations
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_STRUCT_DECLARATION:
			// Struct declarations
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_ENUM_DECLARATION:
			// Enum declarations
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_CONSTANT_DECLARATION:
			// Constant declarations
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_ASSIGNMENT:
			// Variable assignments - check the left side
			if node.Value == name {
				shouldAdd = true
			}

		case ahoy.NODE_VARIABLE_DECLARATION:
			// Variable declarations
			if node.Value == name {
				shouldAdd = true
			}
		}

		if shouldAdd && node.Line > 0 && node.Line <= len(doc.Lines) {
			// Find the actual position of the name in the source line
			lineIndex := node.Line - 1
			line := doc.Lines[lineIndex]

			// Use the node's column if available, otherwise search for all occurrences
			if node.Column > 0 {
				// Node has column information, use it directly
				// Column is 1-based, LSP expects 0-based
				charPos := node.Column - 1
				posKey := fmt.Sprintf("%d:%d", lineIndex, charPos)

				if !addedPositions[posKey] {
					addedPositions[posKey] = true
					locations = append(locations, protocol.Location{
						URI: doc.URI,
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(lineIndex), Character: uint32(charPos)},
							End:   protocol.Position{Line: uint32(lineIndex), Character: uint32(charPos + len(name))},
						},
					})
				}
			} else if !searchedLines[lineIndex] {
				// No column info, search for ALL occurrences on this line
				// Only do this once per line to avoid duplicates
				searchedLines[lineIndex] = true

				for i := 0; i <= len(line)-len(name); i++ {
					if strings.HasPrefix(line[i:], name) {
						// Verify it's a complete word (check boundaries including underscores)
						isWordStart := i == 0 || !isIdentifierCharRename(rune(line[i-1]))
						isWordEnd := i+len(name) >= len(line) || !isIdentifierCharRename(rune(line[i+len(name)]))

						if isWordStart && isWordEnd {
							// Create unique key for this position
							posKey := fmt.Sprintf("%d:%d", lineIndex, i)

							// Only add if we haven't added this position yet
							if !addedPositions[posKey] {
								addedPositions[posKey] = true
								locations = append(locations, protocol.Location{
									URI: doc.URI,
									Range: protocol.Range{
										Start: protocol.Position{Line: uint32(lineIndex), Character: uint32(i)},
										End:   protocol.Position{Line: uint32(lineIndex), Character: uint32(i + len(name))},
									},
								})
							}
						}
					}
				}
			}
		}

		// Recurse into children
		for _, child := range node.Children {
			walk(child, depth+1)
		}
	}

	walk(doc.AST, 0)
	return locations
}

// isIdentifierCharRename checks if a rune is valid in an identifier (including underscores)
func isIdentifierCharRename(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

// handleTypeDefinition navigates to the type definition
func (s *Server) handleTypeDefinition(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.TypeDefinitionParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in rename_references.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.AST == nil {
		return reply(ctx, nil, nil)
	}
	baseReply := reply
	reply = func(ctx context.Context, result interface{}, err error) error {
		s.localizeNavigationResult(result)
		return baseReply(ctx, result, err)
	}
	// Find the symbol at the cursor position
	symbol := s.findSymbolAtPosition(doc, params.Position)
	if symbol == nil {
		return reply(ctx, nil, nil)
	}

	// If the symbol has a type, resolve the named type through the whole
	// program graph (including pointers and container element types).
	if symbol.Type != "" {
		typeName := namedTypeFrom(symbol.Type)
		targetURI, typeSymbol := findDefinitionTarget(doc, typeName, int(params.Position.Line)+1, int(params.Position.Character))
		if typeSymbol != nil && typeSymbol.Line > 0 {
			defCol := uint32(typeSymbol.Column - 1)
			if typeSymbol.Column == 0 {
				defCol = 0
			}
			location := protocol.Location{
				URI: protocol.URI(targetURI),
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(typeSymbol.Line - 1), Character: defCol},
					End:   protocol.Position{Line: uint32(typeSymbol.Line - 1), Character: defCol + uint32(len(typeSymbol.Name))},
				},
			}
			return reply(ctx, location, nil)
		}
	}

	return reply(ctx, nil, nil)
}

func namedTypeFrom(typeName string) string {
	typeName = strings.TrimSpace(typeName)
	typeName = strings.TrimPrefix(typeName, "struct:")
	typeName = strings.TrimSpace(strings.TrimPrefix(typeName, "const "))
	for strings.HasSuffix(typeName, "*") {
		typeName = strings.TrimSpace(strings.TrimSuffix(typeName, "*"))
	}
	for _, prefix := range []string{"array[", "array<", "buffer[", "dict[", "dict<"} {
		if strings.HasPrefix(typeName, prefix) {
			inner := strings.TrimSpace(typeName[len(prefix):])
			inner = strings.TrimSuffix(inner, "]")
			inner = strings.TrimSuffix(inner, ">")
			if comma := strings.LastIndex(inner, ","); comma >= 0 {
				inner = inner[comma+1:]
			}
			return namedTypeFrom(inner)
		}
	}
	return normalizeTypeKey(typeName)
}

// handleDeclaration navigates to the declaration (same as definition for now)
func (s *Server) handleDeclaration(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	// For Ahoy, declaration and definition are the same
	// Just delegate to handleDefinition
	return s.handleDefinition(ctx, reply, req)
}

// handleFormatting formats the document
func (s *Server) handleFormatting(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DocumentFormattingParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in rename_references.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, []protocol.TextEdit{}, nil)
	}

	// Use the shared formatter implementation (ahoy.FormatSource) so the LSP
	// and `ahoy-bin -format` produce identical output.
	edits := formattingEdits(doc.Content)
	for i := range edits {
		if int(edits[i].Range.End.Line) < len(doc.Lines) {
			edits[i].Range.End.Character = uint32(byteOffsetToLSPCharacter(doc.Lines[edits[i].Range.End.Line], int(edits[i].Range.End.Character), doc.PositionEncoding))
		}
	}
	debugf("Format requested: %d edit(s)", len(edits))
	return reply(ctx, edits, nil)
}
