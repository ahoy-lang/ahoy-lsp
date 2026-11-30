package main

import (
	"sort"
	"strings"

	"ahoy"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

type symbolIdentity struct {
	URI  uri.URI
	Name string
	Kind SymbolKind
	Line int
}

func identityAt(doc *Document, name string, line, column int) (symbolIdentity, bool) {
	return identityAtWithIndex(doc, name, line, column, nil)
}

func identityAtWithIndex(doc *Document, name string, line, column int, programIndex map[string]symbolIdentity) (symbolIdentity, bool) {
	if doc == nil || doc.SymbolTable == nil {
		return symbolIdentity{}, false
	}
	if sym := doc.SymbolTable.LookupAtPosition(name, line, column); sym != nil {
		return symbolIdentity{URI: doc.URI, Name: sym.Name, Kind: sym.Kind, Line: sym.Line}, true
	}
	if targetURI, sym := findDefinitionTarget(doc, name, line, column); sym != nil {
		return symbolIdentity{URI: targetURI, Name: sym.Name, Kind: sym.Kind, Line: sym.Line}, true
	}
	if identity, ok := programIndex[name]; ok {
		return identity, true
	}
	return symbolIdentity{}, false
}

func identityForRequest(doc *Document, symbol *Symbol, position protocol.Position) (symbolIdentity, bool) {
	if doc == nil || symbol == nil || int(position.Line) >= len(doc.Lines) {
		return symbolIdentity{}, false
	}
	column := lspCharacterToByte(doc.Lines[position.Line], int(position.Character), doc.PositionEncoding) + 1
	return identityAt(doc, symbol.Name, int(position.Line)+1, column)
}

func (s *Server) findAllReferencesForSymbol(doc *Document, symbol *Symbol, position protocol.Position) []protocol.Location {
	if doc == nil || symbol == nil || int(position.Line) >= len(doc.Lines) {
		return nil
	}
	target, ok := identityForRequest(doc, symbol, position)
	if !ok {
		return nil
	}
	programIndex := make(map[string]symbolIdentity)
	if doc.SymbolTable != nil && doc.SymbolTable.GlobalScope != nil {
		for name, sym := range doc.SymbolTable.GlobalScope.Symbols {
			if sym != nil {
				programIndex[name] = symbolIdentity{URI: doc.URI, Name: sym.Name, Kind: sym.Kind, Line: sym.Line}
			}
		}
	}
	for pkgURI, pf := range doc.PackageFiles {
		if pf == nil || pf.Symbols == nil || pf.Symbols.GlobalScope == nil {
			continue
		}
		for name, sym := range pf.Symbols.GlobalScope.Symbols {
			if sym != nil {
				if _, exists := programIndex[name]; !exists {
					programIndex[name] = symbolIdentity{URI: pkgURI, Name: sym.Name, Kind: sym.Kind, Line: sym.Line}
				}
			}
		}
	}
	locations := []protocol.Location{}
	seen := make(map[string]bool)
	addRoot := func(root *Document) {
		if root == nil || root.AST == nil {
			return
		}
		var walk func(*ahoy.ASTNode, int)
		walk = func(node *ahoy.ASTNode, depth int) {
			if node == nil || depth > maxASTDepth {
				return
			}
			if node.Value == target.Name && referenceNodeType(node.Type) && node.Line > 0 && node.Line <= len(root.Lines) {
				lineIndex := node.Line - 1
				if node.Column > 0 {
					identity, found := identityAtWithIndex(root, target.Name, node.Line, node.Column, programIndex)
					if found && identity == target {
						start := node.Column - 1
						key := string(root.URI) + ":" + string(rune(lineIndex)) + ":" + string(rune(start))
						if !seen[key] {
							seen[key] = true
							locations = append(locations, protocol.Location{URI: protocol.URI(root.URI), Range: protocol.Range{
								Start: protocol.Position{Line: uint32(lineIndex), Character: uint32(start)},
								End:   protocol.Position{Line: uint32(lineIndex), Character: uint32(start + len(target.Name))},
							}})
						}
					}
				} else {
					line := root.Lines[lineIndex]
					for offset := 0; offset+len(target.Name) <= len(line); {
						idx := strings.Index(line[offset:], target.Name)
						if idx < 0 {
							break
						}
						idx += offset
						startOK := idx == 0 || !isIdentifierCharRename(rune(line[idx-1]))
						end := idx + len(target.Name)
						endOK := end == len(line) || !isIdentifierCharRename(rune(line[end]))
						if startOK && endOK {
							identity, found := identityAtWithIndex(root, target.Name, node.Line, idx+1, programIndex)
							if found && identity == target {
								key := string(root.URI) + ":" + string(rune(lineIndex)) + ":" + string(rune(idx))
								if !seen[key] {
									seen[key] = true
									locations = append(locations, protocol.Location{URI: protocol.URI(root.URI), Range: protocol.Range{
										Start: protocol.Position{Line: uint32(lineIndex), Character: uint32(idx)},
										End:   protocol.Position{Line: uint32(lineIndex), Character: uint32(end)},
									}})
								}
							}
						}
						offset = idx + 1
					}
				}
			}
			for _, child := range node.Children {
				walk(child, depth+1)
			}
		}
		walk(root.AST, 0)
	}
	addRoot(doc)
	for pkgURI, pf := range doc.PackageFiles {
		if pf == nil || pf.AST == nil {
			continue
		}
		lines := pf.Lines
		if lines == nil {
			lines = strings.Split(pf.Content, "\n")
		}
		symbols := pf.Symbols
		if symbols == nil {
			symbols = BuildSymbolTableWithFile(pf.AST, string(pkgURI))
		}
		addRoot(&Document{URI: pkgURI, Content: pf.Content, Lines: lines, AST: pf.AST, SymbolTable: symbols, PositionEncoding: doc.PositionEncoding})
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

func referenceNodeType(nodeType ahoy.NodeType) bool {
	switch nodeType {
	case ahoy.NODE_IDENTIFIER, ahoy.NODE_CALL, ahoy.NODE_SPAWN, ahoy.NODE_MEMBER_ACCESS,
		ahoy.NODE_FUNCTION, ahoy.NODE_STRUCT_DECLARATION, ahoy.NODE_ENUM_DECLARATION,
		ahoy.NODE_CONSTANT_DECLARATION, ahoy.NODE_ASSIGNMENT, ahoy.NODE_VARIABLE_DECLARATION:
		return true
	default:
		return false
	}
}
