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
	"go.lsp.dev/uri"
)

type callHierarchyData struct {
	URI  uri.URI `json:"uri"`
	Name string  `json:"name"`
	Line int     `json:"line"`
}

func (s *Server) handlePrepareCallHierarchy(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.CallHierarchyPrepareParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.CallHierarchyItem{}, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, []protocol.CallHierarchyItem{}, nil)
	}
	symbol := s.findSymbolAtPosition(doc, params.Position)
	if symbol == nil || symbol.Kind != SymbolKindFunction {
		return reply(ctx, []protocol.CallHierarchyItem{}, nil)
	}
	targetURI, defined := findDefinitionTarget(doc, symbol.Name, int(params.Position.Line)+1, int(params.Position.Character))
	if defined == nil {
		targetURI = doc.URI
	}
	item := s.callHierarchyItem(doc, targetURI, symbol)
	return reply(ctx, []protocol.CallHierarchyItem{item}, nil)
}

func (s *Server) callHierarchyItem(contextDoc *Document, targetURI uri.URI, symbol *Symbol) protocol.CallHierarchyItem {
	doc := s.getDocument(targetURI)
	if doc == nil {
		for _, pf := range contextDoc.PackageFiles {
			if pf.URI == targetURI {
				lines := pf.Lines
				if lines == nil {
					lines = strings.Split(pf.Content, "\n")
				}
				doc = &Document{URI: targetURI, Content: pf.Content, Lines: lines, AST: pf.AST, PositionEncoding: contextDoc.PositionEncoding}
				break
			}
		}
	}
	if doc == nil {
		doc = contextDoc
	}
	doc.blockOnce.Do(doc.buildBlockMatches)
	start := symbol.Line - 1
	end := start
	for endLine, startLine := range doc.blockMatches {
		if startLine == start && endLine > end {
			end = endLine
		}
	}
	selection := protocol.Range{Start: protocol.Position{Line: uint32(start), Character: uint32(maxInt(symbol.Column-1, 0))}, End: protocol.Position{Line: uint32(start), Character: uint32(maxInt(symbol.Column-1, 0) + len(symbol.Name))}}
	full := protocol.Range{Start: protocol.Position{Line: uint32(start)}, End: protocol.Position{Line: uint32(end)}}
	if end < len(doc.Lines) {
		full.End.Character = uint32(byteOffsetToLSPCharacter(doc.Lines[end], len(doc.Lines[end]), doc.PositionEncoding))
	}
	return protocol.CallHierarchyItem{
		Name: symbol.Name, Kind: protocol.SymbolKindFunction, Detail: symbol.Type,
		URI: protocol.URI(targetURI), Range: full, SelectionRange: selection,
		Data: callHierarchyData{URI: targetURI, Name: symbol.Name, Line: symbol.Line},
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func decodeCallHierarchyData(item protocol.CallHierarchyItem) (callHierarchyData, bool) {
	data, ok := item.Data.(map[string]interface{})
	if !ok {
		return callHierarchyData{}, false
	}
	raw, _ := json.Marshal(data)
	var decoded callHierarchyData
	if json.Unmarshal(raw, &decoded) != nil || decoded.Name == "" {
		return callHierarchyData{}, false
	}
	return decoded, true
}

func (s *Server) handleCallHierarchyOutgoing(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.CallHierarchyOutgoingCallsParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.CallHierarchyOutgoingCall{}, nil)
	}
	data, ok := decodeCallHierarchyData(params.Item)
	if !ok {
		return reply(ctx, []protocol.CallHierarchyOutgoingCall{}, nil)
	}
	doc := s.getDocument(data.URI)
	if doc == nil {
		return reply(ctx, []protocol.CallHierarchyOutgoingCall{}, nil)
	}
	var function *ahoy.ASTNode
	var find func(*ahoy.ASTNode)
	find = func(node *ahoy.ASTNode) {
		if node == nil || function != nil {
			return
		}
		if node.Type == ahoy.NODE_FUNCTION && node.Value == data.Name && node.Line == data.Line {
			function = node
			return
		}
		for _, child := range node.Children {
			find(child)
		}
	}
	find(doc.AST)
	if function == nil {
		return reply(ctx, []protocol.CallHierarchyOutgoingCall{}, nil)
	}
	groups := make(map[string]protocol.CallHierarchyOutgoingCall)
	var walk func(*ahoy.ASTNode)
	walk = func(node *ahoy.ASTNode) {
		if node == nil {
			return
		}
		if node.Type == ahoy.NODE_CALL && node.Value != "" {
			if targetURI, sym := findDefinitionTarget(doc, node.Value, node.Line, node.Column); sym != nil {
				item := s.callHierarchyItem(doc, targetURI, sym)
				key := fmt.Sprintf("%s:%d", item.URI, sym.Line)
				call := groups[key]
				call.To = item
				call.FromRanges = append(call.FromRanges, nodeNameRange(doc, node))
				groups[key] = call
			}
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	walk(function)
	out := make([]protocol.CallHierarchyOutgoingCall, 0, len(groups))
	for _, call := range groups {
		out = append(out, call)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].To.Name < out[j].To.Name })
	return reply(ctx, out, nil)
}

func (s *Server) handleCallHierarchyIncoming(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.CallHierarchyIncomingCallsParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, []protocol.CallHierarchyIncomingCall{}, nil)
	}
	data, ok := decodeCallHierarchyData(params.Item)
	if !ok {
		return reply(ctx, []protocol.CallHierarchyIncomingCall{}, nil)
	}
	groups := make(map[string]protocol.CallHierarchyIncomingCall)
	var walkRoot func(*Document)
	walkRoot = func(root *Document) {
		if root == nil || root.AST == nil {
			return
		}
		var current *ahoy.ASTNode
		var walk func(*ahoy.ASTNode)
		walk = func(node *ahoy.ASTNode) {
			if node == nil {
				return
			}
			if node.Type == ahoy.NODE_FUNCTION {
				previous := current
				current = node
				defer func() { current = previous }()
			}
			if node.Type == ahoy.NODE_CALL && node.Value == data.Name && current != nil {
				symbol := &Symbol{Name: current.Value, Kind: SymbolKindFunction, Type: current.DataType, Line: current.Line, Column: current.Column}
				item := s.callHierarchyItem(root, root.URI, symbol)
				key := fmt.Sprintf("%s:%d", item.URI, current.Line)
				call := groups[key]
				call.From = item
				call.FromRanges = append(call.FromRanges, nodeNameRange(root, node))
				groups[key] = call
			}
			for _, child := range node.Children {
				walk(child)
			}
		}
		walk(root.AST)
	}
	s.mu.RLock()
	docs := make([]*Document, 0, len(s.documents))
	for _, doc := range s.documents {
		docs = append(docs, doc)
	}
	s.mu.RUnlock()
	for _, doc := range docs {
		walkRoot(doc)
		for _, pf := range doc.PackageFiles {
			if pf != nil {
				lines := pf.Lines
				if lines == nil {
					lines = strings.Split(pf.Content, "\n")
				}
				walkRoot(&Document{URI: pf.URI, Content: pf.Content, Lines: lines, AST: pf.AST, PositionEncoding: doc.PositionEncoding})
			}
		}
	}
	out := make([]protocol.CallHierarchyIncomingCall, 0, len(groups))
	for _, call := range groups {
		out = append(out, call)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From.Name < out[j].From.Name })
	return reply(ctx, out, nil)
}

func nodeNameRange(doc *Document, node *ahoy.ASTNode) protocol.Range {
	line := node.Line - 1
	column := maxInt(node.Column-1, 0)
	if line >= 0 && line < len(doc.Lines) {
		if node.Column <= 0 {
			if idx := strings.Index(doc.Lines[line], node.Value); idx >= 0 {
				column = idx
			}
		}
		column = byteOffsetToLSPCharacter(doc.Lines[line], column, doc.PositionEncoding)
	}
	return protocol.Range{
		Start: protocol.Position{Line: uint32(line), Character: uint32(column)},
		End:   protocol.Position{Line: uint32(line), Character: uint32(column + len(node.Value))},
	}
}
