package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ahoy"
	"go.lsp.dev/uri"
)

type cHeaderCacheEntry struct {
	modTime time.Time
	size    int64
	info    *ahoy.CHeaderInfo
}

const maxCachedCHeaders = 128

type cHeaderExtractEntry struct {
	headers map[string]*ahoy.CHeaderInfo
	global  *ahoy.CHeaderInfo
}

func resolveHeaderPath(path string, docURI uri.URI) string {
	resolved := path
	if docURI != "" && !filepath.IsAbs(path) {
		docPath := strings.TrimPrefix(string(docURI), "file://")
		resolved = filepath.Clean(filepath.Join(filepath.Dir(docPath), path))
	}
	return resolved
}

func (s *Server) cHeaderExtractionKey(ast *ahoy.ASTNode, docURI uri.URI) string {
	if ast == nil {
		return string(docURI)
	}
	var parts []string
	for _, child := range ast.Children {
		if child == nil || child.Type != ahoy.NODE_IMPORT_STATEMENT || !strings.HasSuffix(child.Value, ".h") {
			continue
		}
		path := resolveHeaderPath(child.Value, docURI)
		if info, err := os.Stat(path); err == nil {
			parts = append(parts, fmt.Sprintf("%s|%s|%d|%d", child.DataType, path, info.Size(), info.ModTime().UnixNano()))
		} else {
			parts = append(parts, child.DataType+"|"+path+"|missing")
		}
	}
	return strings.Join(parts, ";")
}

func (s *Server) cachedCHeaderExtraction(ast *ahoy.ASTNode, docURI uri.URI) (map[string]*ahoy.CHeaderInfo, *ahoy.CHeaderInfo, bool) {
	key := s.cHeaderExtractionKey(ast, docURI)
	s.cHeaderMu.Lock()
	entry := s.cHeaderExtractCache[key]
	s.cHeaderMu.Unlock()
	if entry == nil {
		return nil, nil, false
	}
	return entry.headers, entry.global, true
}

func (s *Server) rememberCHeaderExtraction(ast *ahoy.ASTNode, docURI uri.URI, headers map[string]*ahoy.CHeaderInfo, global *ahoy.CHeaderInfo) {
	key := s.cHeaderExtractionKey(ast, docURI)
	s.cHeaderMu.Lock()
	if s.cHeaderExtractCache == nil {
		s.cHeaderExtractCache = make(map[string]*cHeaderExtractEntry)
	}
	if len(s.cHeaderExtractCache) >= maxCachedCHeaders {
		for existing := range s.cHeaderExtractCache {
			delete(s.cHeaderExtractCache, existing)
			break
		}
	}
	s.cHeaderExtractCache[key] = &cHeaderExtractEntry{headers: headers, global: global}
	s.cHeaderMu.Unlock()
}

func (s *Server) cachedCHeaderView(key string) (map[string]*ahoy.CHeaderInfo, *ahoy.CHeaderInfo, bool) {
	s.cHeaderMu.Lock()
	entry := s.cHeaderExtractCache[key]
	s.cHeaderMu.Unlock()
	if entry == nil {
		return nil, nil, false
	}
	return entry.headers, entry.global, true
}

func (s *Server) rememberCHeaderView(key string, headers map[string]*ahoy.CHeaderInfo, global *ahoy.CHeaderInfo) {
	s.cHeaderMu.Lock()
	if s.cHeaderExtractCache == nil {
		s.cHeaderExtractCache = make(map[string]*cHeaderExtractEntry)
	}
	if len(s.cHeaderExtractCache) >= maxCachedCHeaders {
		for existing := range s.cHeaderExtractCache {
			delete(s.cHeaderExtractCache, existing)
			break
		}
	}
	s.cHeaderExtractCache[key] = &cHeaderExtractEntry{headers: headers, global: global}
	s.cHeaderMu.Unlock()
}

func hasCHeaderSymbols(headers map[string]*ahoy.CHeaderInfo, global *ahoy.CHeaderInfo) bool {
	if len(headers) > 0 || global == nil {
		return len(headers) > 0
	}
	return len(global.Functions) > 0 || len(global.Enums) > 0 || len(global.Defines) > 0 ||
		len(global.Structs) > 0 || len(global.Typedefs) > 0 || len(global.FuncPtrTypedefs) > 0
}

func cloneCHeaderInfo(info *ahoy.CHeaderInfo) *ahoy.CHeaderInfo {
	if info == nil {
		return nil
	}
	clone := &ahoy.CHeaderInfo{
		Functions: make(map[string]*ahoy.CFunction, len(info.Functions)),
		Enums:     make(map[string]*ahoy.CEnum, len(info.Enums)),
		Defines:   make(map[string]*ahoy.CDefine, len(info.Defines)),
		Structs:   make(map[string]*ahoy.CStruct, len(info.Structs)),
		Typedefs:  make(map[string]*ahoy.CTypedef, len(info.Typedefs)),
	}
	for key, value := range info.Functions {
		clone.Functions[key] = value
	}
	for key, value := range info.Enums {
		clone.Enums[key] = value
	}
	for key, value := range info.Defines {
		clone.Defines[key] = value
	}
	for key, value := range info.Structs {
		clone.Structs[key] = value
	}
	for key, value := range info.Typedefs {
		clone.Typedefs[key] = value
	}
	return clone
}

func (s *Server) loadCHeader(path string) (*ahoy.CHeaderInfo, error) {
	path = filepath.Clean(path)
	before, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	s.cHeaderMu.Lock()
	if entry := s.cHeaderCache[path]; entry != nil && entry.size == before.Size() && entry.modTime.Equal(before.ModTime()) {
		s.cHeaderMu.Unlock()
		return entry.info, nil
	}
	s.cHeaderMu.Unlock()

	info, err := ahoy.ParseCHeader(path)
	after, statErr := os.Stat(path)
	if statErr != nil {
		after = before
	}
	if err != nil {
		return nil, err
	}
	s.cHeaderMu.Lock()
	if s.cHeaderCache == nil {
		s.cHeaderCache = make(map[string]*cHeaderCacheEntry)
	}
	if len(s.cHeaderCache) >= maxCachedCHeaders {
		for key := range s.cHeaderCache {
			delete(s.cHeaderCache, key)
			break
		}
	}
	s.cHeaderCache[path] = &cHeaderCacheEntry{modTime: after.ModTime(), size: after.Size(), info: info}
	s.cHeaderMu.Unlock()
	return info, nil
}

func (doc *Document) buildCHeaderIndexes() {
	doc.cFunctionNames = make(map[string]bool)
	doc.cSymbolNames = make(map[string]bool)
	add := func(info *ahoy.CHeaderInfo) {
		if info == nil {
			return
		}
		for name := range info.Functions {
			doc.cFunctionNames[ahoy.PascalToSnake(name)] = true
		}
		for _, enum := range info.Enums {
			for name := range enum.Values {
				doc.cSymbolNames[name] = true
			}
		}
		for name := range info.Defines {
			doc.cSymbolNames[name] = true
		}
	}
	add(doc.CHeaderGlobal)
	for _, info := range doc.CHeaders {
		add(info)
	}
}

func (doc *Document) cHeaderFunctionIndex() map[string]bool {
	if doc == nil {
		return nil
	}
	doc.cIndexOnce.Do(doc.buildCHeaderIndexes)
	return doc.cFunctionNames
}

func (doc *Document) cHeaderSymbolIndex() map[string]bool {
	if doc == nil {
		return nil
	}
	doc.cIndexOnce.Do(doc.buildCHeaderIndexes)
	return doc.cSymbolNames
}

func (s *Server) invalidateCHeader(path string) {
	s.cHeaderMu.Lock()
	delete(s.cHeaderCache, filepath.Clean(path))
	s.cHeaderExtractCache = make(map[string]*cHeaderExtractEntry)
	s.cHeaderMu.Unlock()
}
