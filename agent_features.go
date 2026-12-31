package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// ---------------------------------------------------------------------------
// Pull diagnostics (textDocument/diagnostic, workspace/diagnostic)
// ---------------------------------------------------------------------------

type documentDiagnosticParams struct {
	TextDocument     protocol.TextDocumentIdentifier `json:"textDocument"`
	PreviousResultID string                          `json:"previousResultId,omitempty"`
}

type fullDocumentDiagnosticReport struct {
	Kind     string                `json:"kind"`
	ResultID string                `json:"resultId,omitempty"`
	Items    []protocol.Diagnostic `json:"items"`
}

type unchangedDocumentDiagnosticReport struct {
	Kind     string `json:"kind"`
	ResultID string `json:"resultId,omitempty"`
}

type workspaceDiagnosticParams struct {
	PreviousResultIDs []struct {
		URI   string `json:"uri"`
		Value string `json:"value"`
	} `json:"previousResultIds"`
}

type workspaceDocumentReport struct {
	URI      string                `json:"uri"`
	Version  int32                 `json:"version,omitempty"`
	Kind     string                `json:"kind"`
	ResultID string                `json:"resultId,omitempty"`
	Items    []protocol.Diagnostic `json:"items"`
}

type workspaceDiagnosticReport struct {
	Items []workspaceDocumentReport `json:"items"`
}

func diagnosticResultID(doc *Document) string {
	if doc == nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", doc.Version, doc.ModelVersion)
}

// diagnosticsForDocumentSync returns diagnostics for an open document,
// running the analysis synchronously only when no pass has completed yet.
func (s *Server) diagnosticsForDocumentSync(ctx context.Context, doc *Document) []protocol.Diagnostic {
	if doc == nil {
		return []protocol.Diagnostic{}
	}
	if doc.ModelVersion == 0 && doc.AST == nil {
		// Analyze a private copy so a pull request cannot race with the
		// background pass mutating the shared document snapshot.
		cp := newDocumentSnapshot(doc.URI, doc.Content, doc.Version, doc.Incarnation)
		cp.PositionEncoding = doc.PositionEncoding
		cp.WorkspaceRoot = doc.WorkspaceRoot
		s.analyzeDocument(ctx, cp)
		doc = cp
	}
	diags := collectDiagnostics(doc)
	if diags == nil {
		diags = []protocol.Diagnostic{}
	}
	return diags
}

func (s *Server) handlePullDiagnostic(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params documentDiagnosticParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, fullDocumentDiagnosticReport{Kind: "full", Items: []protocol.Diagnostic{}}, nil)
	}
	resultID := diagnosticResultID(doc)
	if params.PreviousResultID != "" && params.PreviousResultID == resultID {
		return reply(ctx, unchangedDocumentDiagnosticReport{Kind: "unchanged", ResultID: resultID}, nil)
	}
	items := s.diagnosticsForDocumentSync(ctx, doc)
	return reply(ctx, fullDocumentDiagnosticReport{Kind: "full", ResultID: resultID, Items: items}, nil)
}

func (s *Server) handleWorkspaceDiagnostic(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params workspaceDiagnosticParams
	_ = json.Unmarshal(req.Params(), &params)
	previous := map[string]string{}
	for _, p := range params.PreviousResultIDs {
		previous[p.URI] = p.Value
	}

	// Open documents first (authoritative text).
	s.mu.RLock()
	open := make([]*Document, 0, len(s.documents))
	for _, d := range s.documents {
		open = append(open, d)
	}
	roots := append([]string(nil), s.workspaceRoots...)
	s.mu.RUnlock()
	sort.Slice(open, func(i, j int) bool { return open[i].URI < open[j].URI })

	report := workspaceDiagnosticReport{Items: []workspaceDocumentReport{}}
	seenPaths := map[string]bool{}
	for _, doc := range open {
		rid := diagnosticResultID(doc)
		if prev, ok := previous[string(doc.URI)]; ok && prev == rid {
			report.Items = append(report.Items, workspaceDocumentReport{
				URI: string(doc.URI), Version: doc.Version, Kind: "unchanged", ResultID: rid,
			})
			continue
		}
		items := s.diagnosticsForDocumentSync(ctx, doc)
		report.Items = append(report.Items, workspaceDocumentReport{
			URI: string(doc.URI), Version: doc.Version, Kind: "full", ResultID: rid, Items: items,
		})
		if p, err := documentPath(doc); err == nil {
			seenPaths[p] = true
		}
	}

	// Unopened workspace files (bounded) so editors can show errors in
	// sibling files of a program without opening each one.
	const maxWorkspaceFiles = 100
	checkedUnopened := 0
	seenFile := map[string]bool{}
	for _, root := range roots {
		if checkedUnopened >= maxWorkspaceFiles || ctx.Err() != nil {
			break
		}
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || ctx.Err() != nil || checkedUnopened >= maxWorkspaceFiles {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if path != root && (strings.HasPrefix(name, ".") || name == "output" || name == "build" ||
					name == "repos" || name == "node_modules" || name == "target") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".ahoy") || seenPaths[path] || seenFile[path] {
				return nil
			}
			if _, err := os.Stat(path); err != nil {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil || len(data) > maxDocumentBytes {
				return nil
			}
			seenFile[path] = true
			checkedUnopened++
			u := uri.URI("file://" + path)
			doc := newDocumentSnapshot(u, string(data), 0, 0)
			doc.PositionEncoding = s.positionEncoding
			doc.WorkspaceRoot = root
			s.analyzeDocument(ctx, doc)
			items := collectDiagnostics(doc)
			if items == nil {
				items = []protocol.Diagnostic{}
			}
			rid := diagnosticResultID(doc)
			if prev, ok := previous[string(u)]; ok && prev == rid {
				report.Items = append(report.Items, workspaceDocumentReport{
					URI: string(u), Kind: "unchanged", ResultID: rid,
				})
				return nil
			}
			report.Items = append(report.Items, workspaceDocumentReport{
				URI: string(u), Kind: "full", ResultID: rid, Items: items,
			})
			return nil
		})
	}
	return reply(ctx, report, nil)
}

// ---------------------------------------------------------------------------
// Range and on-type formatting
// ---------------------------------------------------------------------------

func (s *Server) fullDocumentFormatEdits(doc *Document) []protocol.TextEdit {
	if doc == nil {
		return []protocol.TextEdit{}
	}
	edits := formattingEdits(doc.Content)
	for i := range edits {
		if int(edits[i].Range.End.Line) < len(doc.Lines) {
			edits[i].Range.End.Character = uint32(byteOffsetToLSPCharacter(doc.Lines[edits[i].Range.End.Line], int(edits[i].Range.End.Character), doc.PositionEncoding))
		}
	}
	return edits
}

func (s *Server) handleRangeFormatting(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DocumentRangeFormattingParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, []protocol.TextEdit{}, nil)
	}
	// The formatter is whole-file; return its edits. The canonical style is
	// idempotent, so formatting a range also normalises the file once.
	return reply(ctx, s.fullDocumentFormatEdits(doc), nil)
}

func (s *Server) handleOnTypeFormatting(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DocumentOnTypeFormattingParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		return reply(ctx, nil, nil)
	}
	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || (params.Ch != "$" && params.Ch != "\n") {
		return reply(ctx, []protocol.TextEdit{}, nil)
	}
	return reply(ctx, s.fullDocumentFormatEdits(doc), nil)
}

// ---------------------------------------------------------------------------
// Completion item resolve
// ---------------------------------------------------------------------------

func (s *Server) handleCompletionResolve(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var item protocol.CompletionItem
	if err := json.Unmarshal(req.Params(), &item); err != nil {
		return reply(ctx, nil, nil)
	}
	if item.Documentation == nil && item.Detail != "" {
		item.Documentation = item.Detail
	}
	return reply(ctx, item, nil)
}

// Find type-import completion candidates. Kept here next to the other
// editor-surface helpers; completion.go calls it.
func importPathCompletions(doc *Document, typed string) []protocol.CompletionItem {
	if doc == nil {
		return nil
	}
	baseDir := "."
	if path, err := documentPath(doc); err == nil && path != "" {
		baseDir = filepath.Dir(path)
	}
	dirPart := ""
	namePrefix := typed
	if i := strings.LastIndex(typed, "/"); i >= 0 {
		dirPart = typed[:i+1]
		namePrefix = typed[i+1:]
	}
	searchDir := filepath.Join(baseDir, dirPart)
	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return nil
	}
	var items []protocol.CompletionItem
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		isDir := e.IsDir()
		if !isDir && !strings.HasSuffix(name, ".ahoy") && !strings.HasSuffix(name, ".h") && !strings.HasSuffix(name, ".c") {
			continue
		}
		if namePrefix != "" && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(namePrefix)) {
			continue
		}
		insert := dirPart + name
		detail := "file"
		if isDir {
			insert += "/"
			detail = "directory"
		}
		items = append(items, protocol.CompletionItem{
			Label:      name,
			Kind:       protocol.CompletionItemKindFile,
			Detail:     detail,
			InsertText: insert,
		})
		if len(items) >= 100 {
			break
		}
	}
	return items
}
