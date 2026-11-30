package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

func (s *Server) registerWatchedFiles() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = s.conn.Call(ctx, "client/registerCapability", map[string]interface{}{
		"registrations": []interface{}{map[string]interface{}{
			"id": "ahoy-watch-files", "method": protocol.MethodWorkspaceDidChangeWatchedFiles,
			"registerOptions": map[string]interface{}{"watchers": []interface{}{map[string]interface{}{
				"globPattern": "**/*.{ahoy,h}", "kind": 7,
			}}},
		}},
	}, nil)
}

func (s *Server) handleDidSave(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params struct {
		TextDocument protocol.TextDocumentIdentifier `json:"textDocument"`
		Text         *string                         `json:"text,omitempty"`
	}
	if json.Unmarshal(req.Params(), &params) != nil {
		return reply(ctx, nil, nil)
	}
	docURI := params.TextDocument.URI
	if path, err := documentPath(&Document{URI: docURI}); err == nil {
		s.invalidatePath(path)
	}
	if params.Text != nil {
		s.applyTextChange(docURI, *params.Text, s.documentVersion(docURI))
	}
	s.mu.RLock()
	doc := s.documents[docURI]
	var content string
	var version int32
	if doc != nil {
		content, version = doc.Content, doc.Version
	}
	s.mu.RUnlock()
	if doc != nil {
		s.scheduleSyntaxPass(docURI, content, version, doc.Incarnation, doc.PositionEncoding)
		s.scheduleFullPass(docURI, content, version, 0)
	}
	s.scheduleDependentDocs(docURI, 50*time.Millisecond)
	return reply(ctx, nil, nil)
}

func (s *Server) documentVersion(docURI uri.URI) int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if doc := s.documents[docURI]; doc != nil {
		return doc.Version
	}
	return 0
}

func (s *Server) handleDidChangeWatchedFiles(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params struct {
		Changes []struct {
			URI  uri.URI `json:"uri"`
			Type int     `json:"type"`
		} `json:"changes"`
	}
	if json.Unmarshal(req.Params(), &params) != nil {
		return reply(ctx, nil, nil)
	}
	for _, change := range params.Changes {
		if path, err := documentPath(&Document{URI: change.URI}); err == nil {
			s.invalidatePath(path)
		}
		s.scheduleDependentDocs(change.URI, 50*time.Millisecond)
	}
	return reply(ctx, nil, nil)
}

func (s *Server) handleDidChangeConfiguration(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	// Configuration currently only controls editor presentation; invalidating
	// derived file caches is harmless and ensures a future setting change sees
	// fresh compiler/stdlib data.
	s.contextMu.Lock()
	s.contextCache = make(map[string]*contextFileData)
	s.contextMu.Unlock()
	s.programIndexMu.Lock()
	s.programIndexCache = make(map[string]*programContextIndex)
	s.programIndexMu.Unlock()
	s.cHeaderMu.Lock()
	s.cHeaderCache = make(map[string]*cHeaderCacheEntry)
	s.cHeaderMu.Unlock()
	return reply(ctx, nil, nil)
}

func (s *Server) handleDidChangeWorkspaceFolders(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params struct {
		Event struct {
			Added   []protocol.WorkspaceFolder `json:"added"`
			Removed []protocol.WorkspaceFolder `json:"removed"`
		} `json:"event"`
	}
	if json.Unmarshal(req.Params(), &params) != nil {
		return reply(ctx, nil, nil)
	}
	s.workspaceMu.Lock()
	for _, folder := range params.Event.Removed {
		s.removeWorkspaceRoot(string(folder.URI))
	}
	for _, folder := range params.Event.Added {
		s.addWorkspaceRoot(string(folder.URI))
	}
	s.workspaceMu.Unlock()
	return reply(ctx, nil, nil)
}

func (s *Server) workspaceRootFor(doc *Document) string {
	path, err := documentPath(doc)
	if err != nil {
		return ""
	}
	s.workspaceMu.Lock()
	defer s.workspaceMu.Unlock()
	best := ""
	for _, root := range s.workspaceRoots {
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && len(root) > len(best) {
			best = root
		}
	}
	return best
}

func (s *Server) addWorkspaceRoot(raw string) {
	path := strings.TrimPrefix(raw, "file://")
	if path == "" {
		return
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	for _, existing := range s.workspaceRoots {
		if existing == path {
			return
		}
	}
	s.workspaceRoots = append(s.workspaceRoots, path)
}

func (s *Server) removeWorkspaceRoot(raw string) {
	path := strings.TrimPrefix(raw, "file://")
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	for i, existing := range s.workspaceRoots {
		if existing == path {
			s.workspaceRoots = append(s.workspaceRoots[:i], s.workspaceRoots[i+1:]...)
			return
		}
	}
}

func (s *Server) invalidatePath(path string) {
	path = filepath.Clean(path)
	s.contextMu.Lock()
	delete(s.contextCache, path)
	s.contextMu.Unlock()
	s.invalidateCHeader(path)
	if strings.HasPrefix(filepath.Base(path), "ahoy_stdlib.") {
		resetStdlibCache()
	}
}

func (s *Server) scheduleDependentDocs(changedURI uri.URI, delay time.Duration) {
	changedPath, err := documentPath(&Document{URI: changedURI})
	if err != nil {
		return
	}
	s.mu.RLock()
	type dependent struct {
		uri     uri.URI
		content string
		version int32
	}
	var docs []dependent
	for docURI, doc := range s.documents {
		if docURI == changedURI {
			continue
		}
		for pkgURI := range doc.PackageFiles {
			if path, err := documentPath(&Document{URI: pkgURI}); err == nil && path == changedPath {
				docs = append(docs, dependent{docURI, doc.Content, doc.Version})
				break
			}
		}
	}
	s.mu.RUnlock()
	for _, doc := range docs {
		s.scheduleFullPass(doc.uri, doc.content, doc.version, delay)
	}
}
