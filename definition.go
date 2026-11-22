package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// StdlibMethod represents a method definition from the stdlib
type StdlibMethod struct {
	Name       string // Method name (e.g., "length", "push")
	Category   string // "array", "dict", "string", or "builtin"
	Line       int    // Line number in stdlib file
	ReturnType string
	Params     string
	Doc        string
}

var (
	stdlibMethods  map[string]StdlibMethod
	stdlibPath     string
	stdlibLoadOnce sync.Once
	stdlibLoadErr  error
)

// getStdlibPath returns the path to the stdlib file in the ahoy cache directory
func getStdlibPath() string {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		cacheDir = filepath.Join(homeDir, ".cache")
	}

	// Prefer .ahoy file for better goto definition support
	ahoyPath := filepath.Join(cacheDir, "ahoy", "ahoy_stdlib.ahoy")
	if _, err := os.Stat(ahoyPath); err == nil {
		return ahoyPath
	}

	// Fallback to .c file for backwards compatibility
	cachedPath := filepath.Join(cacheDir, "ahoy", "ahoy_stdlib.c")
	if _, err := os.Stat(cachedPath); err == nil {
		return cachedPath
	}

	return ""
}

// loadStdlib loads and parses the stdlib file
func loadStdlib() {
	stdlibLoadOnce.Do(func() {
		stdlibMethods = make(map[string]StdlibMethod)
		stdlibPath = getStdlibPath()

		if stdlibPath == "" {
			debugLog.Printf("Stdlib not found")
			return
		}

		content, err := os.ReadFile(stdlibPath)
		if err != nil {
			stdlibLoadErr = err
			debugLog.Printf("Failed to read stdlib: %v", err)
			return
		}

		lines := strings.Split(string(content), "\n")
		var currentCategory string
		inAPISection := false

		for i, line := range lines {
			lineNum := i + 1
			trimmed := strings.TrimSpace(line)

			// Check if we're entering API reference section
			if strings.Contains(trimmed, "? API REFERENCE") {
				inAPISection = true
				continue
			}

			// Check if we're leaving API section
			if inAPISection && strings.Contains(trimmed, "? IMPLEMENTATIONS") {
				inAPISection = false
				continue
			}

			// Track category sections in API reference
			if inAPISection {
				if strings.HasPrefix(trimmed, "? Arrays") {
					currentCategory = "array"
					continue
				} else if strings.HasPrefix(trimmed, "? Dictionaries") {
					currentCategory = "dict"
					continue
				} else if strings.HasPrefix(trimmed, "? Strings") {
					currentCategory = "string"
					continue
				} else if strings.HasPrefix(trimmed, "? Built-in Functions") {
					currentCategory = "builtin"
					continue
				}

				// Parse method definitions in API section
				// Format: array.push|arr:array, value:any| ? -> array
				// Format: print|value:any| ? -> void
				// Signature lines are `? `-prefixed doc comments (file stays valid
				// Ahoy); strip one marker before reading. Unprefixed lines from
				// older caches still parse as before.
				if sig := strings.TrimSpace(strings.TrimPrefix(trimmed, "?")); sig != "" && strings.Contains(sig, "|") {
					parseAPIMethodLine(sig, currentCategory, lineNum)
				}
			}
		}
	})
}

// parseAPIMethodLine parses a single method definition line from the API reference
func parseAPIMethodLine(line string, category string, lineNum int) {
	// Format: array.push|params| ? -> returnType
	// Format: print|params| ? -> returnType

	// Split by |
	parts := strings.Split(line, "|")
	if len(parts) < 2 {
		return
	}

	// Extract method name (before first |)
	methodPart := strings.TrimSpace(parts[0])
	var methodName string

	if strings.Contains(methodPart, ".") {
		// Category method: array.push -> push
		dotParts := strings.Split(methodPart, ".")
		if len(dotParts) == 2 {
			methodName = dotParts[1]
		}
	} else {
		// Builtin function: print
		methodName = methodPart
	}

	// Extract params (between first and second |)
	params := ""
	if len(parts) >= 2 {
		params = strings.TrimSpace(parts[1])
	}

	// Extract return type (after ? ->)
	returnType := ""
	if len(parts) >= 3 {
		remaining := parts[2]
		if idx := strings.Index(remaining, "? ->"); idx != -1 {
			returnType = strings.TrimSpace(remaining[idx+4:])
		}
	}

	// Store the method
	method := StdlibMethod{
		Name:       methodName,
		Category:   category,
		Line:       lineNum,
		ReturnType: returnType,
		Params:     params,
		Doc:        "",
	}

	// Store with category.method key for easy lookup
	key := category + "." + methodName
	stdlibMethods[key] = method

	// Also store by just method name for builtin functions
	if category == "builtin" {
		stdlibMethods[methodName] = method
	}
}

// getStdlibMethodLocation returns the location of a stdlib method
func getStdlibMethodLocation(methodName string, objectType string) *protocol.Location {
	loadStdlib()

	if stdlibPath == "" || len(stdlibMethods) == 0 {
		return nil
	}

	// Determine category based on object type
	category := ""
	switch {
	case objectType == "array" || strings.HasPrefix(objectType, "array[") || objectType == "AhoyArray*":
		category = "array"
	case objectType == "dict" || strings.HasPrefix(objectType, "dict<") || objectType == "HashMap*":
		category = "dict"
	case objectType == "string" || objectType == "char*":
		category = "string"
	case objectType == "builtin":
		category = "builtin"
	}

	// Try category-specific lookup first. When the receiver type is known,
	// do not fall back to other categories: a string `.length` must not land
	// on the array method of the same name.
	if category != "" {
		key := category + "." + methodName
		if method, ok := stdlibMethods[key]; ok {
			return &protocol.Location{
				URI: protocol.URI("file://" + stdlibPath),
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(method.Line - 1), Character: 0},
					End:   protocol.Position{Line: uint32(method.Line - 1), Character: diagnosticLineEnd},
				},
			}
		}
		// Also try with category prefix
		prefixedName := category + "_" + methodName
		if method, ok := stdlibMethods[prefixedName]; ok {
			return &protocol.Location{
				URI: protocol.URI("file://" + stdlibPath),
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(method.Line - 1), Character: 0},
					End:   protocol.Position{Line: uint32(method.Line - 1), Character: diagnosticLineEnd},
				},
			}
		}
		return nil
	}

	// Unknown receiver: keep the legacy all-category fallback so bare
	// `sin`/`load` names and namespace calls still resolve. A known but
	// non-container receiver (a struct, enum, ...) must not fall through to
	// an unrelated array/string method with the same name.
	if objectType != "" {
		return nil
	}

	// Try all categories
	for _, cat := range []string{"array", "dict", "string", "builtin"} {
		key := cat + "." + methodName
		if method, ok := stdlibMethods[key]; ok {
			return &protocol.Location{
				URI: protocol.URI("file://" + stdlibPath),
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(method.Line - 1), Character: 0},
					End:   protocol.Position{Line: uint32(method.Line - 1), Character: diagnosticLineEnd},
				},
			}
		}
		prefixedName := cat + "_" + methodName
		if method, ok := stdlibMethods[prefixedName]; ok {
			return &protocol.Location{
				URI: protocol.URI("file://" + stdlibPath),
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(method.Line - 1), Character: 0},
					End:   protocol.Position{Line: uint32(method.Line - 1), Character: diagnosticLineEnd},
				},
			}
		}
	}

	return nil
}

// resolveImportPath resolves a relative import path relative to the document URI
func resolveImportPath(importPath string, docURI protocol.URI) string {
	if filepath.IsAbs(importPath) {
		return importPath
	}

	docPath := string(docURI)
	if strings.HasPrefix(docPath, "file://") {
		docPath = docPath[7:]
	}
	docDir := filepath.Dir(docPath)
	resolved := filepath.Join(docDir, importPath)
	return filepath.Clean(resolved)
}

// importDefinitionLocation maps a cursor on an import statement to the file
// the import names. Both the quoted path and the optional namespace (the `rl`
// in `import rl "raylib.h"`) resolve to the imported file. Directory imports
// open the package's entry file so goto never lands on a directory URI.
func importDefinitionLocation(doc *Document, line, character int) *protocol.Location {
	if doc == nil || doc.AST == nil || line < 0 || line >= len(doc.Lines) {
		return nil
	}

	var importNode *ahoy.ASTNode
	for _, child := range doc.AST.Children {
		if child.Type == ahoy.NODE_IMPORT_STATEMENT && child.Line == line+1 {
			importNode = child
			break
		}
	}
	if importNode == nil {
		return nil
	}

	lineText := doc.Lines[line]
	firstQuote := strings.IndexByte(lineText, '"')
	lastQuote := strings.LastIndexByte(lineText, '"')
	onPath := firstQuote >= 0 && lastQuote > firstQuote &&
		character >= firstQuote && character <= lastQuote+1

	if !onPath {
		// Namespace: only treat the cursor as the import alias when it is on
		// the exact identifier token, not on the `import` keyword.
		if importNode.DataType == "" {
			return nil
		}
		word := getWordAtPosition(doc, line, character)
		if word != importNode.DataType {
			return nil
		}
	}

	target := resolveImportTarget(importNode.Value, doc.URI)
	if target == "" {
		return nil
	}
	debugLog.Printf("Go to definition: import %q -> %s", importNode.Value, target)
	return &protocol.Location{
		URI: protocol.URI("file://" + target),
		Range: protocol.Range{
			Start: protocol.Position{Line: 0, Character: 0},
			End:   protocol.Position{Line: 0, Character: 0},
		},
	}
}

// resolveImportTarget returns a concrete file for an import path. Missing
// system headers are looked up in the same include directories the compiler
// uses; directories resolve to the package entry file.
func resolveImportTarget(importPath string, docURI protocol.URI) string {
	resolved := resolveImportPath(importPath, docURI)
	if info, err := os.Stat(resolved); err == nil {
		if !info.IsDir() {
			return resolved
		}
		return packageEntryFile(resolved)
	}

	// System C headers (`import "dirent.h"`, `import "sys/stat.h"`).
	if strings.HasSuffix(importPath, ".h") && !filepath.IsAbs(importPath) {
		for _, includeDir := range []string{
			"/usr/include",
			"/usr/local/include",
			"/usr/include/x86_64-linux-gnu",
		} {
			candidate := filepath.Join(includeDir, importPath)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

// packageEntryFile picks a deterministic entry file for a directory import.
// `core.ahoy` and `main.ahoy` are the usual package roots in Ahoy projects;
// when neither exists, the first .ahoy file in name order is used.
func packageEntryFile(dir string) string {
	base := filepath.Base(dir)
	for _, name := range []string{"index.ahoy", "main.ahoy", base + ".ahoy", "core.ahoy"} {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ahoy") {
			continue
		}
		return filepath.Join(dir, entry.Name())
	}
	return ""
}

func (s *Server) handleDefinition(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DefinitionParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugLog.Printf("Failed to unmarshal params in definition.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, nil, nil)
	}

	// Import statements are not symbols: the quoted path and the optional
	// namespace both point at the imported file. Handle them before the
	// general word/symbol lookup, which would otherwise look for a variable
	// named after the path's last component or the namespace.
	if location := importDefinitionLocation(doc, int(params.Position.Line), int(params.Position.Character)); location != nil {
		return reply(ctx, *location, nil)
	}

	// Check if cursor is on a $ (block end)
	charAtPos := getCharAtPosition(doc, int(params.Position.Line), int(params.Position.Character))
	if charAtPos == '$' {
		// Find the matching block start
		if blockStart := findBlockStart(doc, int(params.Position.Line)); blockStart != nil {
			return reply(ctx, *blockStart, nil)
		}
	}

	// Get the word at the cursor position
	word := getWordAtPosition(doc, int(params.Position.Line), int(params.Position.Character))
	if word == "" {
		return reply(ctx, nil, nil)
	}

	// A `when FLAG then` name is checked at the end: a real symbol (constant,
	// enum member, ...) must win over the build-flag fallback.
	lineText := ""
	if int(params.Position.Line) < len(doc.Lines) {
		lineText = doc.Lines[params.Position.Line]
	}

	// First check if it's a C function/enum/define
	if doc.CHeaderGlobal != nil {
		// Check if it's a C function (snake_case name)
		for cFuncName, cFunc := range doc.CHeaderGlobal.Functions {
			if ahoy.PascalToSnake(cFuncName) == word {
				// Use the File field directly from the function
				if cFunc.File != "" {
					location := protocol.Location{
						URI: protocol.URI("file://" + cFunc.File),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(cFunc.Line - 1), Character: 0},
							End:   protocol.Position{Line: uint32(cFunc.Line - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: C function %s -> %s:%d", word, cFunc.File, cFunc.Line)
					return reply(ctx, location, nil)
				}
			}
		}

		// Check if it's a C enum VALUE (not enum name)
		for _, cEnum := range doc.CHeaderGlobal.Enums {
			if _, ok := cEnum.Values[word]; ok {
				// Try to get the specific line for this enum value
				enumLineNum := cEnum.Line
				if cEnum.ValueLines != nil {
					if valueLine, exists := cEnum.ValueLines[word]; exists {
						enumLineNum = valueLine
					}
				}
				// Use the File field directly from the enum
				if cEnum.File != "" {
					location := protocol.Location{
						URI: protocol.URI("file://" + cEnum.File),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(enumLineNum - 1), Character: 0},
							End:   protocol.Position{Line: uint32(enumLineNum - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: C enum value %s -> %s:%d", word, cEnum.File, enumLineNum)
					return reply(ctx, location, nil)
				}
			}
		}

		if cDefine, ok := doc.CHeaderGlobal.Defines[word]; ok {
			// Use the File field directly from the define
			if cDefine.File != "" {
				location := protocol.Location{
					URI: protocol.URI("file://" + cDefine.File),
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(cDefine.Line - 1), Character: 0},
						End:   protocol.Position{Line: uint32(cDefine.Line - 1), Character: diagnosticLineEnd},
					},
				}
				debugLog.Printf("Go to definition: C define %s -> %s:%d", word, cDefine.File, cDefine.Line)
				return reply(ctx, location, nil)
			}
		}

		// Check C structs (exact case — `Vector3` is a type, `vector3` is not)
		for structName, cStruct := range doc.CHeaderGlobal.Structs {
			if structName == word {
				// Use the File field directly from the struct
				if cStruct.File != "" {
					location := protocol.Location{
						URI: protocol.URI("file://" + cStruct.File),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(cStruct.Line - 1), Character: 0},
							End:   protocol.Position{Line: uint32(cStruct.Line - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: C struct %s -> %s:%d", word, cStruct.File, cStruct.Line)
					return reply(ctx, location, nil)
				}
			}
		}

		// Check C typedef aliases - go to the typedef line itself
		if doc.CHeaderGlobal.Typedefs != nil {
			if typedef, isAlias := doc.CHeaderGlobal.Typedefs[word]; isAlias {
				if typedef.File != "" && typedef.Line > 0 {
					location := protocol.Location{
						URI: protocol.URI("file://" + typedef.File),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(typedef.Line - 1), Character: 0},
							End:   protocol.Position{Line: uint32(typedef.Line - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: C typedef alias %s at %s:%d", word, typedef.File, typedef.Line)
					return reply(ctx, location, nil)
				}
			}
		}
	}

	// Check namespaced C headers
	for namespace, headerInfo := range doc.CHeaders {
		// Check functions
		for cFuncName, cFunc := range headerInfo.Functions {
			if ahoy.PascalToSnake(cFuncName) == word {
				for _, child := range doc.AST.Children {
					if child.Type == ahoy.NODE_IMPORT_STATEMENT && child.DataType == namespace && strings.HasSuffix(child.Value, ".h") {
						resolvedPath := resolveImportPath(child.Value, params.TextDocument.URI)
						location := protocol.Location{
							URI: protocol.URI("file://" + resolvedPath),
							Range: protocol.Range{
								Start: protocol.Position{Line: uint32(cFunc.Line - 1), Character: 0},
								End:   protocol.Position{Line: uint32(cFunc.Line - 1), Character: diagnosticLineEnd},
							},
						}
						debugLog.Printf("Go to definition: namespaced C function %s -> %s:%d", word, resolvedPath, cFunc.Line)
						return reply(ctx, location, nil)
					}
				}
			}
		}

		// Check enum values
		for _, cEnum := range headerInfo.Enums {
			if _, ok := cEnum.Values[word]; ok {
				for _, child := range doc.AST.Children {
					if child.Type == ahoy.NODE_IMPORT_STATEMENT && child.DataType == namespace {
						resolvedPath := resolveImportPath(child.Value, params.TextDocument.URI)
						lineNum := cEnum.Line
						if cEnum.ValueLines != nil {
							if valueLine, exists := cEnum.ValueLines[word]; exists {
								lineNum = valueLine
							}
						}
						location := protocol.Location{
							URI: protocol.URI("file://" + resolvedPath),
							Range: protocol.Range{
								Start: protocol.Position{Line: uint32(lineNum - 1), Character: 0},
								End:   protocol.Position{Line: uint32(lineNum - 1), Character: diagnosticLineEnd},
							},
						}
						debugLog.Printf("Go to definition: namespaced C enum value %s -> %s:%d", word, resolvedPath, lineNum)
						return reply(ctx, location, nil)
					}
				}
			}
		}

		// Check defines
		if cDefine, ok := headerInfo.Defines[word]; ok {
			for _, child := range doc.AST.Children {
				if child.Type == ahoy.NODE_IMPORT_STATEMENT && child.DataType == namespace {
					resolvedPath := resolveImportPath(child.Value, params.TextDocument.URI)
					location := protocol.Location{
						URI: protocol.URI("file://" + resolvedPath),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(cDefine.Line - 1), Character: 0},
							End:   protocol.Position{Line: uint32(cDefine.Line - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: namespaced C define %s -> %s:%d", word, resolvedPath, cDefine.Line)
					return reply(ctx, location, nil)
				}
			}
		}

		// Check structs
		for structName, cStruct := range headerInfo.Structs {
			if structName == word {
				for _, child := range doc.AST.Children {
					if child.Type == ahoy.NODE_IMPORT_STATEMENT && child.DataType == namespace {
						resolvedPath := resolveImportPath(child.Value, params.TextDocument.URI)
						location := protocol.Location{
							URI: protocol.URI("file://" + resolvedPath),
							Range: protocol.Range{
								Start: protocol.Position{Line: uint32(cStruct.Line - 1), Character: 0},
								End:   protocol.Position{Line: uint32(cStruct.Line - 1), Character: diagnosticLineEnd},
							},
						}
						debugLog.Printf("Go to definition: namespaced C struct %s -> %s:%d", word, resolvedPath, cStruct.Line)
						return reply(ctx, location, nil)
					}
				}
			}
		}

		// Check typedef aliases - go to the typedef line itself
		if headerInfo.Typedefs != nil {
			if typedef, isAlias := headerInfo.Typedefs[word]; isAlias {
				for _, child := range doc.AST.Children {
					if child.Type == ahoy.NODE_IMPORT_STATEMENT && child.DataType == namespace {
						resolvedPath := resolveImportPath(child.Value, params.TextDocument.URI)
						if typedef.Line > 0 {
							location := protocol.Location{
								URI: protocol.URI("file://" + resolvedPath),
								Range: protocol.Range{
									Start: protocol.Position{Line: uint32(typedef.Line - 1), Character: 0},
									End:   protocol.Position{Line: uint32(typedef.Line - 1), Character: diagnosticLineEnd},
								},
							}
							debugLog.Printf("Go to definition: namespaced typedef alias %s at %s:%d", word, resolvedPath, typedef.Line)
							return reply(ctx, location, nil)
						}
					}
				}
			}
		}
	}

	// Check for struct field access or method calls.
	// Look for context by checking if the cursor is after a dot.
	line := ""
	if int(params.Position.Line) < len(doc.Lines) {
		line = doc.Lines[int(params.Position.Line)]
	}

	charPos := int(params.Position.Character)
	if charPos > 0 && charPos <= len(line) {
		beforeCursor := line[:charPos]
		if dotIdx := strings.LastIndex(beforeCursor, "."); dotIdx >= 0 {
			exprPart := strings.TrimSpace(beforeCursor[:dotIdx])
			resolver := newMemberResolver(doc)
			objectType := resolver.resolve(exprPart, int(params.Position.Line), charPos)

			// Older fallback for expressions the chain resolver does not
			// understand: use the identifier immediately before the dot.
			if objectType == "" {
				if recv, _ := receiverExprBefore(line, dotIdx); recv != "" {
					objectType = resolver.resolve(recv, int(params.Position.Line), charPos)
				}
			}

			// Struct fields and user-defined methods, possibly in another
			// file of the same program.
			if objectType != "" {
				if defURI, defLine, ok := findAhoyMemberDefinition(doc, objectType, word); ok {
					location := protocol.Location{
						URI: protocol.URI(defURI),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(defLine - 1), Character: 0},
							End:   protocol.Position{Line: uint32(defLine - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: member %s.%s -> %s:%d", objectType, word, defURI, defLine)
					return reply(ctx, location, nil)
				}

				// C struct fields (global and namespaced headers).
				if f, ok := resolver.fieldInfo(objectType, word); ok && f.URI != "" {
					location := protocol.Location{
						URI: protocol.URI(f.URI),
						Range: protocol.Range{
							Start: protocol.Position{Line: uint32(f.Line - 1), Character: 0},
							End:   protocol.Position{Line: uint32(f.Line - 1), Character: diagnosticLineEnd},
						},
					}
					debugLog.Printf("Go to definition: C struct field %s.%s -> %s:%d", objectType, word, f.URI, f.Line)
					return reply(ctx, location, nil)
				}
			}

			// Stdlib methods: use the receiver type to pick the right
			// category instead of matching the first same-named method.
			if location := getStdlibMethodLocation(word, objectType); location != nil {
				debugLog.Printf("Go to definition: stdlib method %s -> %s:%d", word, stdlibPath, location.Range.Start.Line+1)
				return reply(ctx, *location, nil)
			}
		}
	}

	// Also check if the word itself is a builtin function like print, log, panic
	builtinFuncs := []string{"print", "log", "panic", "assert", "free"}
	for _, builtin := range builtinFuncs {
		if word == builtin {
			if location := getStdlibMethodLocation(word, "builtin"); location != nil {
				debugLog.Printf("Go to definition: builtin function %s -> %s:%d", word, stdlibPath, location.Range.Start.Line+1)
				return reply(ctx, *location, nil)
			}
		}
	}

	// Look up the symbol in the symbol table (for Ahoy symbols).
	// findDefinitionTarget prefers a positional match in the current file;
	// see its comment for why the merged package table alone is not enough.
	targetURI, bestSymbol := findDefinitionTarget(doc, word, int(params.Position.Line)+1, int(params.Position.Character))
	if bestSymbol == nil || bestSymbol.Line <= 0 {
		// Build flags have no Ahoy declaration. Resolve them only after all
		// real symbols missed, and only to a build script that passes -D.
		// Documentation files used to win here, which sent `when RELEASE`
		// to an unrelated .md file.
		if looksLikeWhenFlag(lineText, word) {
			if loc, ok := findBuildFlagDocLocation(word, doc); ok {
				return reply(ctx, loc, nil)
			}
		}
		return reply(ctx, nil, nil)
	}

	// Return the definition location
	location := protocol.Location{
		URI: targetURI,
		Range: protocol.Range{
			Start: protocol.Position{
				Line:      uint32(bestSymbol.Line - 1),
				Character: uint32(bestSymbol.Column),
			},
			End: protocol.Position{
				Line:      uint32(bestSymbol.Line - 1),
				Character: uint32(bestSymbol.Column + len(bestSymbol.Name)),
			},
		},
	}

	debugLog.Printf("Go to definition: %s -> %s:%d", word, targetURI, bestSymbol.Line)
	return reply(ctx, location, nil)
}

// findDefinitionTarget resolves a name at a cursor position to the file
// and symbol that defines it.
//
// Priority is deliberately narrow:
//
//  1. A positional match in the CURRENT file always wins. Merged package
//     scopes overlap in line numbers across files, so a merged-table hit
//     alone can point at another file's same-named local (e.g. jumping to
//     a `cur` parameter in another function instead of the local `cur`
//     under the cursor). The current file's own table has exact ranges.
//  2. Otherwise, an exact-name match in a package file, but only for
//     file-locality-independent kinds (functions, structs, enums,
//     constants, ...). Locals and parameters belong to their own function:
//     jumping to another file's same-named local is never right.
//  3. Otherwise, no definition (a misspelled/undefined name is reported by
//     diagnostics instead of jumping somewhere misleading).
func findDefinitionTarget(doc *Document, word string, line, col int) (uri.URI, *Symbol) {
	if doc == nil || word == "" {
		return "", nil
	}
	currentURI := doc.URI

	if doc.SymbolTable != nil {
		if currentSym := doc.SymbolTable.LookupAtPosition(word, line, col); currentSym != nil {
			return currentURI, currentSym
		}
	}

	if doc.PackageFiles != nil {
		var pkgURIs []string
		for pkgURI := range doc.PackageFiles {
			pkgURIs = append(pkgURIs, string(pkgURI))
		}
		sort.Strings(pkgURIs)
		for _, pkgURI := range pkgURIs {
			pkgFile := doc.PackageFiles[uri.URI(pkgURI)]
			if pkgFile == nil || pkgFile.Symbols == nil {
				continue
			}
			if pkgSym := pkgFile.Symbols.Lookup(word); pkgSym != nil {
				switch pkgSym.Kind {
				case SymbolKindVariable, SymbolKindParameter:
					// Locals belong to their function; never jump
					// across files to someone else's local.
					continue
				}
				return uri.URI(pkgURI), pkgSym
			}
		}
	}
	return "", nil
}

// getWordAtPosition extracts the word at the given position
// Uses cached document.Lines to avoid repeated string splitting
func getWordAtPosition(doc *Document, line, character int) string {
	if doc == nil || doc.Lines == nil {
		return ""
	}

	if line < 0 || line >= len(doc.Lines) {
		return ""
	}

	currentLine := doc.Lines[line]
	if character < 0 || character >= len(currentLine) {
		return ""
	}

	// Safety check on line length
	if len(currentLine) > maxLineLength {
		return ""
	}

	// Find word boundaries
	start := character
	end := character

	// Move start backwards to beginning of word
	for start > 0 && isWordChar(rune(currentLine[start-1])) {
		start--
	}

	// Move end forwards to end of word
	for end < len(currentLine) && isWordChar(rune(currentLine[end])) {
		end++
	}

	if start >= end {
		return ""
	}

	return currentLine[start:end]
}

// isWordChar checks if a character is part of an identifier
func isWordChar(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') ||
		(ch >= 'A' && ch <= 'Z') ||
		(ch >= '0' && ch <= '9') ||
		ch == '_'
}

// inferTypeFromExpression tries to determine the type of a complex expression
// Handles array access like card_grid[0][0] and member chains like fr.phys.
func inferTypeFromExpression(doc *Document, expr string, line int) string {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return ""
	}
	if typ := newMemberResolver(doc).resolve(expr, line, 0); typ != "" {
		return typ
	}

	// Simple identifier - look it up directly in the current file first.
	if !strings.ContainsAny(expr, "[]().") {
		if doc.SymbolTable != nil {
			if sym := doc.SymbolTable.LookupAtPosition(expr, line+1, 0); sym != nil {
				return sym.Type
			}
			if sym := doc.SymbolTable.GlobalScope.Lookup(expr); sym != nil {
				return sym.Type
			}
		}
	}

	return ""
}

// findAhoyMemberDefinition locates an Ahoy struct field (including fn-valued
// callback fields such as Renderer lights2d_composite) or a user-defined
// method / associated function for a `recv.name` access. It searches the
// document and every package file, so engine types and methods declared in
// another file of the program resolve. Returns the defining file URI and
// 1-based line.
func findAhoyMemberDefinition(doc *Document, objectType, word string) (uri.URI, int, bool) {
	if doc == nil || word == "" {
		return "", 0, false
	}
	normWant := ahoy.NormalizeReceiverType(objectType)
	// Pointers to structs (Node*) still name the struct for navigation.
	normWant = strings.TrimSuffix(normWant, "*")
	type root struct {
		ast *ahoy.ASTNode
		uri uri.URI
	}
	roots := []root{}
	if doc.AST != nil {
		roots = append(roots, root{doc.AST, doc.URI})
	}
	for pkgURI, pf := range doc.PackageFiles {
		if pf != nil && pf.AST != nil {
			roots = append(roots, root{pf.AST, pkgURI})
		}
	}
	// 1. Struct fields. Regular fields are direct NODE_IDENTIFIER children
	// of the declaration (verified against the parser); nested `type X:`
	// blocks hold NODE_TYPE nodes.
	for _, r := range roots {
		var def *ahoy.ASTNode
		var walkDef func(n *ahoy.ASTNode)
		walkDef = func(n *ahoy.ASTNode) {
			if n == nil || def != nil {
				return
			}
			if n.Type == ahoy.NODE_STRUCT_DECLARATION && (n.Value == objectType || ahoy.NormalizeReceiverType(n.Value) == normWant) {
				def = n
				return
			}
			for _, c := range n.Children {
				walkDef(c)
			}
		}
		walkDef(r.ast)
		if def == nil {
			continue
		}
		for _, ch := range def.Children {
			if ch == nil {
				continue
			}
			if ch.Type == ahoy.NODE_IDENTIFIER && ch.Value == word && ch.Line > 0 {
				return r.uri, ch.Line, true
			}
			if ch.Type == ahoy.NODE_TYPE {
				for _, f := range ch.Children {
					if f != nil && f.Type == ahoy.NODE_IDENTIFIER && f.Value == word && f.Line > 0 {
						return r.uri, f.Line, true
					}
				}
			}
		}
	}
	// 2. User-defined methods and associated functions.
	for _, r := range roots {
		var hit *ahoy.ASTNode
		var walkFn func(n *ahoy.ASTNode)
		walkFn = func(n *ahoy.ASTNode) {
			if n == nil || hit != nil {
				return
			}
			if n.Type == ahoy.NODE_FUNCTION && n.Method != nil && n.Method.Name == word &&
				ahoy.NormalizeReceiverType(n.Method.Receiver) == normWant && n.Line > 0 {
				hit = n
				return
			}
			for _, c := range n.Children {
				walkFn(c)
			}
		}
		walkFn(r.ast)
		if hit != nil {
			return r.uri, hit.Line, true
		}
	}
	return "", 0, false
}

// findStructDefinition finds a struct declaration in the AST by name
// findBuildFlagDocLocation resolves a `when FLAG` name to the build script
// line that passes `-D FLAG`. Build flags have no Ahoy declaration, so this
// is the only meaningful source location. Markdown files are deliberately
// excluded: they document flags but are not definitions, and matching
// `-D RELEASE` in a design note sent go-to-definition to an unrelated .md.
func findBuildFlagDocLocation(flag string, doc *Document) (protocol.Location, bool) {
	path := strings.TrimPrefix(string(doc.URI), "file://")
	// Flags are usually passed from the project root, one level above the
	// source folder (bell/run.sh builds bell/engine and bell/editor).
	dir := filepath.Dir(filepath.Dir(path))
	found := false
	var result protocol.Location
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if found || err != nil {
			if found {
				return filepath.SkipAll
			}
			return nil
		}
		if info.IsDir() {
			name := info.Name()
			if name == "target" || name == "output" || name == "node_modules" || name == ".git" || name == "build" || name == "repos" {
				return filepath.SkipDir
			}
			return nil
		}
		if !isBuildScriptFile(p) {
			return nil
		}
		b, readErr := os.ReadFile(p)
		if readErr != nil {
			return nil
		}
		for i, line := range strings.Split(string(b), "\n") {
			if !linePassesDefineFlag(line, flag) {
				continue
			}
			result = protocol.Location{
				URI: protocol.URI("file://" + p),
				Range: protocol.Range{
					Start: protocol.Position{Line: uint32(i), Character: 0},
					End:   protocol.Position{Line: uint32(i), Character: uint32(len(line))},
				},
			}
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return result, found
}

func isBuildScriptFile(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	switch filepath.Ext(base) {
	case ".sh", ".bash", ".zsh", ".toml", ".mk", ".yaml", ".yml":
		return true
	}
	return base == "makefile" || base == "justfile" || base == "build" || base == "build.sh"
}

func linePassesDefineFlag(line, flag string) bool {
	for _, prefix := range []string{"-D ", "-D"} {
		idx := 0
		for {
			j := strings.Index(line[idx:], prefix+flag)
			if j < 0 {
				break
			}
			end := idx + j + len(prefix) + len(flag)
			// Reject `-D RELEASEX`.
			if end >= len(line) || !isIdentTextChar(line[end]) {
				return true
			}
			idx = end
		}
	}
	return false
}

// looksLikeWhenFlag reports whether word is a standalone identifier in a
// `when ...` condition. It keeps the build-flag fallback from hijacking
// ordinary identifiers on unrelated lines.
func looksLikeWhenFlag(line, word string) bool {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "when ") {
		return false
	}
	for i := 0; i < len(t); {
		if !isIdentTextChar(t[i]) {
			i++
			continue
		}
		start := i
		for i < len(t) && isIdentTextChar(t[i]) {
			i++
		}
		if t[start:i] == word {
			return true
		}
	}
	return false
}

func findStructDefinition(ast *ahoy.ASTNode, structName string) *ahoy.ASTNode {
	if ast == nil {
		return nil
	}

	// Check if this node is the struct we're looking for
	if ast.Type == ahoy.NODE_STRUCT_DECLARATION && ast.Value == structName {
		return ast
	}

	// Recursively search children
	for _, child := range ast.Children {
		if result := findStructDefinition(child, structName); result != nil {
			return result
		}
	}

	return nil
}

// getCharAtPosition gets the single character at the given position
func getCharAtPosition(doc *Document, line, character int) rune {
	if doc == nil || doc.Lines == nil {
		return 0
	}

	if line < 0 || line >= len(doc.Lines) {
		return 0
	}

	currentLine := doc.Lines[line]
	if character < 0 || character >= len(currentLine) {
		return 0
	}

	return rune(currentLine[character])
}

// findBlockStart finds the start line of the block that ends at the given line
// Returns a Location pointing to the block start keyword
func findBlockStart(doc *Document, endLine int) *protocol.Location {
	if doc == nil || doc.Lines == nil || endLine < 0 || endLine >= len(doc.Lines) {
		return nil
	}

	// Stack-based approach: track all block starts and match them with ends
	// Block start keywords: @, if, loop, switch, when, label, struct, enum
	// Note: anif and else don't start new blocks, they're part of if chain
	// Block end: $

	blockDepth := 1 // We're looking for the block that matches *this* specific $

	// Scan backwards from the line BEFORE endLine (skip the $ line itself)
	for lineNum := endLine - 1; lineNum >= 0; lineNum-- {
		line := strings.TrimSpace(doc.Lines[lineNum])

		// Count $ on this line (block ends) - these increase depth as we go backwards
		dollarCount := strings.Count(line, "$")
		blockDepth += dollarCount

		// Check for block start keywords
		startsBlock := false
		shouldContinueToIf := false

		if strings.HasPrefix(line, "@") && strings.Contains(line, ":") {
			// Function declaration
			startsBlock = true
		} else if strings.HasPrefix(line, "if ") && strings.Contains(line, "then") {
			startsBlock = true
		} else if strings.HasPrefix(line, "anif ") && strings.Contains(line, "then") {
			// anif is part of if chain - this $ belongs to the original if
			shouldContinueToIf = true
		} else if line == "else" || (strings.HasPrefix(line, "else") && strings.HasSuffix(line, ":")) {
			// else is part of if chain - this $ belongs to the original if
			shouldContinueToIf = true
		} else if strings.HasPrefix(line, "loop ") || strings.HasPrefix(line, "loop:") {
			startsBlock = true
		} else if strings.HasPrefix(line, "switch ") && strings.Contains(line, ":") {
			startsBlock = true
		} else if strings.HasPrefix(line, "when ") && strings.Contains(line, ":") {
			startsBlock = true
		} else if strings.HasPrefix(line, "struct ") && strings.HasSuffix(line, ":") {
			startsBlock = true
		} else if strings.HasPrefix(line, "enum ") && strings.HasSuffix(line, ":") {
			startsBlock = true
		} else if !strings.HasPrefix(line, "?") && strings.HasSuffix(line, ":") && !strings.Contains(line, " ") {
			// Label (single word followed by :)
			startsBlock = true
		}

		// If we hit anif/else, skip it and continue to find the original if
		if shouldContinueToIf {
			continue
		}

		if startsBlock {
			blockDepth--
			if blockDepth == 0 {
				// Found the matching block start!
				return &protocol.Location{
					URI: doc.URI,
					Range: protocol.Range{
						Start: protocol.Position{Line: uint32(lineNum), Character: 0},
						End:   protocol.Position{Line: uint32(lineNum), Character: uint32(len(doc.Lines[lineNum]))},
					},
				}
			}
		}
	}

	return nil
}
