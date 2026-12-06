package main

// Member/expression type resolution shared by go-to-definition, hover and
// completion.
//
// The symbol table is file-local for position-sensitive names (locals and
// parameters) and program-wide for declarations. Earlier code looked up
// receiver expressions in the merged package table with Scope.Lookup, which
// only searches the global scope, so `a.field` inside a function never found
// the parameter `a`, and struct field lookups never found types declared in
// another file of the program. Everything here takes the current document's
// table first (with LookupAtPosition) and then falls back to package globals.

import (
	"strings"

	"ahoy"
	"go.lsp.dev/uri"
)

// structFieldDecl is one field of a user struct, with enough source
// information to navigate to it.
type structFieldDecl struct {
	Name     string
	Type     string
	Line     int
	URI      uri.URI
	IsStatic bool
	// Nested is true for a `type X:` block inside a struct. Those are types,
	// not values, so value completion skips them.
	Nested bool
}

// structDeclInfo ties a struct/nested-type AST node to its file.
type structDeclInfo struct {
	node   *ahoy.ASTNode
	parent *ahoy.ASTNode
	uri    uri.URI
}

// methodDeclInfo is a user-defined method or associated function.
type methodDeclInfo struct {
	info *ahoy.MethodInfo
	sig  *ahoy.FunctionSignature
	node *ahoy.ASTNode
	uri  uri.URI
}

// memberResolver resolves expression types and member information for one
// document snapshot. It is built per request so package edits are picked up.
type memberResolver struct {
	doc     *Document
	structs map[string]structDeclInfo            // normalized type name -> decl
	methods map[string]map[string]methodDeclInfo // normalized receiver -> name
	enums   map[string]*Symbol
}

func normalizeTypeKey(t string) string {
	t = strings.TrimSpace(t)
	t = strings.TrimPrefix(t, "struct:")
	t = strings.TrimSpace(t)
	t = strings.TrimPrefix(t, "const ")
	t = strings.TrimSpace(t)
	for strings.HasSuffix(t, "*") {
		t = strings.TrimSpace(strings.TrimSuffix(t, "*"))
	}
	if i := strings.Index(t, "<"); i >= 0 {
		// struct:json<...> keeps only the base name for field lookups.
		t = t[:i]
	}
	return ahoy.NormalizeReceiverType(t)
}

func (doc *Document) memberResolverSnapshot() *memberResolver {
	if doc == nil {
		return newMemberResolver(nil)
	}
	doc.memberOnce.Do(func() { doc.memberIndex = newMemberResolver(doc) })
	return doc.memberIndex
}

func newMemberResolver(doc *Document) *memberResolver {
	r := &memberResolver{
		doc:     doc,
		structs: map[string]structDeclInfo{},
		methods: map[string]map[string]methodDeclInfo{},
		enums:   map[string]*Symbol{},
	}
	if doc == nil {
		return r
	}
	r.indexSymbols(doc.SymbolTable)
	if doc.PackageSymbols != nil {
		r.indexSymbols(doc.PackageSymbols)
	}
	for _, pf := range doc.PackageFiles {
		if pf != nil {
			r.indexSymbols(pf.Symbols)
		}
	}
	r.indexAST(doc.AST, doc.URI)
	for u, pf := range doc.PackageFiles {
		if pf != nil {
			r.indexAST(pf.AST, u)
		}
	}
	return r
}

// indexSymbols records enums. Structs and methods are indexed from the ASTs,
// because Symbol.Fields does not carry field source lines and nested types.
func (r *memberResolver) indexSymbols(st *SymbolTable) {
	if st == nil || st.GlobalScope == nil {
		return
	}
	for name, sym := range st.GlobalScope.Symbols {
		if sym == nil {
			continue
		}
		if sym.Kind == SymbolKindEnum {
			if _, exists := r.enums[normalizeTypeKey(name)]; !exists {
				r.enums[normalizeTypeKey(name)] = sym
			}
		}
	}
}

func (r *memberResolver) indexAST(ast *ahoy.ASTNode, u uri.URI) {
	if ast == nil {
		return
	}
	var walk func(n *ahoy.ASTNode)
	walk = func(n *ahoy.ASTNode) {
		if n == nil {
			return
		}
		switch n.Type {
		case ahoy.NODE_STRUCT_DECLARATION:
			if n.Value != "" {
				key := normalizeTypeKey(n.Value)
				if _, exists := r.structs[key]; !exists {
					r.structs[key] = structDeclInfo{node: n, uri: u}
				}
				for _, ch := range n.Children {
					if ch == nil || ch.Type != ahoy.NODE_TYPE || ch.Value == "" {
						continue
					}
					nestedKey := normalizeTypeKey(n.Value + "." + ch.Value)
					if _, exists := r.structs[nestedKey]; !exists {
						r.structs[nestedKey] = structDeclInfo{node: ch, parent: n, uri: u}
					}
					// Nested types are also addressable by their bare name in
					// the current codebase, but only when unambiguous.
					bareKey := normalizeTypeKey(ch.Value)
					if _, exists := r.structs[bareKey]; !exists {
						r.structs[bareKey] = structDeclInfo{node: ch, parent: n, uri: u}
					}
				}
			}
		case ahoy.NODE_FUNCTION:
			if n.Method != nil && n.Method.Name != "" {
				recv := normalizeTypeKey(n.Method.Receiver)
				if recv == "" {
					recv = normalizeTypeKey(n.Method.Name)
				}
				if r.methods[recv] == nil {
					r.methods[recv] = map[string]methodDeclInfo{}
				}
				// The current document wins over package files; roots are
				// indexed in current-document-first order.
				if _, exists := r.methods[recv][n.Method.Name]; !exists {
					r.methods[recv][n.Method.Name] = methodDeclInfo{
						info: n.Method,
						sig:  signatureFromNode(n),
						node: n,
						uri:  u,
					}
				}
			}
		}
		for _, ch := range n.Children {
			walk(ch)
		}
	}
	walk(ast)
}

func signatureFromNode(n *ahoy.ASTNode) *ahoy.FunctionSignature {
	sig := &ahoy.FunctionSignature{Name: n.Value, Line: n.Line, FunctionNode: n}
	if len(n.Children) > 0 && n.Children[0] != nil && n.Children[0].Type == ahoy.NODE_BLOCK {
		for _, p := range n.Children[0].Children {
			if p == nil {
				continue
			}
			sig.Parameters = append(sig.Parameters, ahoy.ParameterInfo{Name: p.Value, Type: p.DataType})
		}
	}
	if n.DataType != "" && n.DataType != "void" {
		for _, rt := range strings.Split(n.DataType, ",") {
			if rt = strings.TrimSpace(rt); rt != "" {
				sig.ReturnTypes = append(sig.ReturnTypes, rt)
			}
		}
	}
	return sig
}

// lookupSymbolAt resolves a name for code at line0/column. Current-file
// position-sensitive symbols win; package globals are the fallback for
// functions, types and constants declared in another file.
func (r *memberResolver) lookupSymbolAt(name string, line0, column int) *Symbol {
	if r == nil || r.doc == nil || name == "" {
		return nil
	}
	if r.doc.SymbolTable != nil {
		if sym := r.doc.SymbolTable.LookupAtPosition(name, line0+1, column); sym != nil {
			return sym
		}
		if r.doc.SymbolTable.GlobalScope != nil {
			if sym := r.doc.SymbolTable.GlobalScope.Lookup(name); sym != nil {
				return sym
			}
		}
	}
	if r.doc.PackageSymbols != nil && r.doc.PackageSymbols.GlobalScope != nil {
		if sym := r.doc.PackageSymbols.GlobalScope.Lookup(name); sym != nil {
			return sym
		}
	}
	for _, pf := range r.doc.PackageFiles {
		if pf == nil || pf.Symbols == nil || pf.Symbols.GlobalScope == nil {
			continue
		}
		if sym := pf.Symbols.GlobalScope.Lookup(name); sym != nil {
			return sym
		}
	}
	return nil
}

// lookupGlobalSymbol finds declarations visible program-wide, never a
// position-scoped local. Type-name and return-type resolution must not be
// fooled by a same-named local in whatever function happens to contain line 1.
func (r *memberResolver) lookupGlobalSymbol(name string) *Symbol {
	if r == nil || r.doc == nil || name == "" {
		return nil
	}
	if r.doc.SymbolTable != nil && r.doc.SymbolTable.GlobalScope != nil {
		if sym := r.doc.SymbolTable.GlobalScope.Lookup(name); sym != nil {
			return sym
		}
	}
	if r.doc.PackageSymbols != nil && r.doc.PackageSymbols.GlobalScope != nil {
		if sym := r.doc.PackageSymbols.GlobalScope.Lookup(name); sym != nil {
			return sym
		}
	}
	for _, pf := range r.doc.PackageFiles {
		if pf == nil || pf.Symbols == nil || pf.Symbols.GlobalScope == nil {
			continue
		}
		if sym := pf.Symbols.GlobalScope.Lookup(name); sym != nil {
			return sym
		}
	}
	return nil
}

func (r *memberResolver) cStruct(typeName string) *ahoy.CStruct {
	if r == nil || r.doc == nil || typeName == "" {
		return nil
	}
	base := normalizeTypeKey(typeName)
	lookup := func(m map[string]*ahoy.CStruct) *ahoy.CStruct {
		if m == nil {
			return nil
		}
		if cs, ok := m[base]; ok {
			return cs
		}
		lower := strings.ToLower(base)
		for name, cs := range m {
			if strings.ToLower(name) == lower {
				return cs
			}
		}
		return nil
	}
	if r.doc.CHeaderGlobal != nil {
		if cs := lookup(r.doc.CHeaderGlobal.Structs); cs != nil {
			return cs
		}
	}
	for _, h := range r.doc.CHeaders {
		if h != nil {
			if cs := lookup(h.Structs); cs != nil {
				return cs
			}
		}
	}
	return nil
}

func (r *memberResolver) isTypeName(name string) bool {
	key := normalizeTypeKey(name)
	if key == "" {
		return false
	}
	if _, ok := r.structs[key]; ok {
		return true
	}
	if _, ok := r.enums[key]; ok {
		return true
	}
	if r.cStruct(name) != nil {
		return true
	}
	switch key {
	case "int", "float", "string", "bool", "char", "f32", "buffer",
		"buffer_int", "dict", "array", "any", "void":
		return true
	}
	// Aliases declared in the program.
	if sym := r.lookupGlobalSymbol(name); sym != nil && sym.Kind == SymbolKindAlias {
		return true
	}
	return false
}

// fieldInfo finds a struct field, following pointers and aliases. It returns
// source position information for hover/definition.
func (r *memberResolver) fieldInfo(typeName, fieldName string) (structFieldDecl, bool) {
	if r == nil || fieldName == "" {
		return structFieldDecl{}, false
	}
	key := normalizeTypeKey(typeName)
	if info, ok := r.structs[key]; ok {
		// Nested types inherit the parent's plain fields, like the symbol table.
		if info.parent != nil {
			if f, ok := structFieldInNode(info.parent, fieldName, info.uri); ok {
				return f, true
			}
		}
		if f, ok := structFieldInNode(info.node, fieldName, info.uri); ok {
			return f, true
		}
	}
	if cs := r.cStruct(typeName); cs != nil {
		for _, f := range cs.Fields {
			if f.Name == fieldName {
				return structFieldDecl{
					Name: f.Name,
					Type: mapCFieldType(f.Type),
					Line: cs.Line,
					URI:  uri.URI("file://" + cs.File),
				}, true
			}
		}
	}
	return structFieldDecl{}, false
}

func structFieldInNode(node *ahoy.ASTNode, fieldName string, u uri.URI) (structFieldDecl, bool) {
	if node == nil {
		return structFieldDecl{}, false
	}
	for _, ch := range node.Children {
		if ch == nil {
			continue
		}
		if ch.Type == ahoy.NODE_IDENTIFIER && ch.Value == fieldName {
			return structFieldDecl{
				Name:     ch.Value,
				Type:     ch.DataType,
				Line:     ch.Line,
				URI:      u,
				IsStatic: ch.IsStatic,
			}, true
		}
		if ch.Type == ahoy.NODE_TYPE && ch.Value == fieldName {
			return structFieldDecl{
				Name:   ch.Value,
				Type:   node.Value + "." + ch.Value,
				Line:   ch.Line,
				URI:    u,
				Nested: true,
			}, true
		}
	}
	return structFieldDecl{}, false
}

// fieldsOf lists the value fields of a struct (or C struct), excluding
// static fields and nested types unless includeTypes is set.
func (r *memberResolver) fieldsOf(typeName string, includeTypes bool) []structFieldDecl {
	var out []structFieldDecl
	key := normalizeTypeKey(typeName)
	if info, ok := r.structs[key]; ok {
		seen := map[string]bool{}
		if info.parent != nil {
			for _, f := range structFieldsInNode(info.parent, info.uri) {
				if !seen[f.Name] {
					seen[f.Name] = true
					out = append(out, f)
				}
			}
		}
		for _, f := range structFieldsInNode(info.node, info.uri) {
			if seen[f.Name] {
				continue
			}
			seen[f.Name] = true
			out = append(out, f)
		}
	}
	if cs := r.cStruct(typeName); cs != nil {
		for _, f := range cs.Fields {
			out = append(out, structFieldDecl{
				Name: f.Name,
				Type: mapCFieldType(f.Type),
				Line: cs.Line,
				URI:  uri.URI("file://" + cs.File),
			})
		}
	}
	if !includeTypes {
		filtered := out[:0]
		for _, f := range out {
			if f.IsStatic || f.Nested {
				continue
			}
			filtered = append(filtered, f)
		}
		out = filtered
	}
	return out
}

func structFieldsInNode(node *ahoy.ASTNode, u uri.URI) []structFieldDecl {
	if node == nil {
		return nil
	}
	var out []structFieldDecl
	for _, ch := range node.Children {
		if ch == nil {
			continue
		}
		switch ch.Type {
		case ahoy.NODE_IDENTIFIER:
			out = append(out, structFieldDecl{
				Name:     ch.Value,
				Type:     ch.DataType,
				Line:     ch.Line,
				URI:      u,
				IsStatic: ch.IsStatic,
			})
		case ahoy.NODE_TYPE:
			out = append(out, structFieldDecl{
				Name:   ch.Value,
				Type:   node.Value + "." + ch.Value,
				Line:   ch.Line,
				URI:    u,
				Nested: true,
			})
		}
	}
	return out
}

func (r *memberResolver) methodInfo(typeName, methodName string) (methodDeclInfo, bool) {
	if r == nil || methodName == "" {
		return methodDeclInfo{}, false
	}
	key := normalizeTypeKey(typeName)
	if m, ok := r.methods[key][methodName]; ok {
		return m, true
	}
	// A struct pointer can call methods declared on the value type.
	trimmed := strings.TrimSuffix(strings.TrimSpace(typeName), "*")
	if trimmed != typeName {
		if m, ok := r.methods[normalizeTypeKey(trimmed)][methodName]; ok {
			return m, true
		}
	}
	return methodDeclInfo{}, false
}

func (r *memberResolver) methodsFor(typeName string) []methodDeclInfo {
	var out []methodDeclInfo
	key := normalizeTypeKey(typeName)
	for _, m := range r.methods[key] {
		if !m.info.Associated {
			out = append(out, m)
		}
	}
	return out
}

func firstReturn(sig *ahoy.FunctionSignature) string {
	if sig == nil || len(sig.ReturnTypes) == 0 {
		return ""
	}
	return strings.TrimSpace(sig.ReturnTypes[0])
}

// mapCFieldType maps a C field type to the spelling Ahoy uses while keeping
// struct names exact (Vector2, Texture2D) so chains can continue.
func mapCFieldType(cType string) string {
	t := strings.TrimSpace(cType)
	t = strings.TrimPrefix(t, "const ")
	t = strings.TrimSpace(t)
	if strings.Contains(t, "char") && strings.Contains(t, "*") {
		return "string"
	}
	ptr := strings.Contains(t, "*")
	base := strings.ReplaceAll(t, "*", "")
	base = strings.TrimSpace(strings.TrimPrefix(base, "const "))
	base = strings.TrimSpace(base)
	switch base {
	case "int", "short", "long", "unsigned int", "unsigned short", "unsigned long",
		"int8_t", "int16_t", "int32_t", "int64_t", "uint8_t", "uint16_t",
		"uint32_t", "uint64_t", "size_t":
		return "int"
	case "float", "double":
		return "float"
	case "char":
		return "char"
	case "bool", "_Bool":
		return "bool"
	case "void":
		if ptr {
			return "any"
		}
		return "void"
	}
	if ptr {
		return base + "*"
	}
	return base
}

// canonicalType follows aliases and strips `struct:` spellings.
func (r *memberResolver) canonicalType(t string) string {
	t = strings.TrimSpace(t)
	t = strings.TrimPrefix(t, "struct:")
	t = strings.TrimSpace(t)
	seen := map[string]bool{}
	for t != "" && !seen[t] {
		seen[t] = true
		sym := r.lookupGlobalSymbol(t)
		if sym == nil {
			break
		}
		switch sym.Kind {
		case SymbolKindAlias, SymbolKindDistinct:
			if sym.Type != "" && sym.Type != t {
				t = sym.Type
				continue
			}
		}
		break
	}
	return t
}

// resolve infers the type of a member/index/call chain as it is written in
// source. It is deliberately forgiving: an unknown step returns "" and callers
// fall back to their old heuristics.
func (r *memberResolver) resolve(expr string, line0, column int) string {
	expr = strings.TrimSpace(expr)
	for len(expr) >= 2 && expr[0] == '(' && matchBalanced(expr, 0, '(', ')') == len(expr)-1 {
		expr = strings.TrimSpace(expr[1 : len(expr)-1])
	}
	if expr == "" {
		return ""
	}

	if isStringLiteralText(expr) {
		return "string"
	}
	if isCharLiteralText(expr) {
		return "char"
	}
	if isNumberLiteralText(expr) {
		if strings.Contains(expr, ".") {
			return "float"
		}
		return "int"
	}
	switch expr {
	case "true", "false":
		return "bool"
	case "null":
		return "any"
	}

	var cur string
	pos := 0

	switch expr[0] {
	case '[':
		end := matchBalanced(expr, 0, '[', ']')
		if end < 0 {
			return ""
		}
		cur = "array"
		pos = end + 1
	case '<':
		end := matchBalanced(expr, 0, '<', '>')
		if end < 0 {
			return ""
		}
		cur = "dict"
		pos = end + 1
	default:
		name, next := readIdentText(expr, 0)
		if name == "" {
			return ""
		}
		pos = next
		if sym := r.lookupSymbolAt(name, line0, column); sym != nil {
			cur = r.typeOfSymbol(sym)
		} else if r.isTypeName(name) {
			cur = name
		} else {
			return ""
		}
		// A base call: foo(...). The result is the callee's return type.
		if p := skipSpaceText(expr, pos); p < len(expr) && expr[p] == '(' {
			end := matchBalanced(expr, p, '(', ')')
			if end < 0 {
				return ""
			}
			cur = r.callResult(name)
			pos = end + 1
		}
	}

	for pos < len(expr) {
		pos = skipSpaceText(expr, pos)
		if pos >= len(expr) {
			break
		}
		switch expr[pos] {
		case '.':
			pos++
			pos = skipSpaceText(expr, pos)
			name, next := readIdentText(expr, pos)
			if name == "" {
				return ""
			}
			pos = next
			if p := skipSpaceText(expr, pos); p < len(expr) && expr[p] == '(' {
				end := matchBalanced(expr, p, '(', ')')
				if end < 0 {
					return ""
				}
				pos = end + 1
				cur = r.methodResult(cur, name)
			} else {
				if name == "type" {
					cur = "string"
					continue
				}
				if enum, ok := r.enums[normalizeTypeKey(cur)]; ok {
					if f, exists := enum.Fields[name]; exists {
						cur = f.Type
						continue
					}
				}
				f, ok := r.fieldInfo(cur, name)
				if !ok {
					return ""
				}
				cur = f.Type
			}
		case '[':
			end := matchBalanced(expr, pos, '[', ']')
			if end < 0 {
				return ""
			}
			cur = elementType(cur)
			pos = end + 1
		case '(':
			end := matchBalanced(expr, pos, '(', ')')
			if end < 0 {
				return ""
			}
			cur = ""
			pos = end + 1
		default:
			return ""
		}
	}
	return r.canonicalType(cur)
}

func (r *memberResolver) typeOfSymbol(sym *Symbol) string {
	if sym == nil {
		return ""
	}
	switch sym.Kind {
	case SymbolKindEnum:
		return sym.Name
	case SymbolKindStruct:
		return sym.Name
	case SymbolKindAlias, SymbolKindDistinct:
		if sym.Type != "" {
			return sym.Type
		}
		return sym.Name
	}
	return sym.Type
}

func (r *memberResolver) callResult(name string) string {
	if sym := r.lookupGlobalSymbol(name); sym != nil {
		switch sym.Kind {
		case SymbolKindFunction:
			return sym.Type
		case SymbolKindStruct:
			return sym.Name
		case SymbolKindAlias:
			return sym.Type
		}
	}
	switch name {
	case "int", "i8", "i16", "i32", "i64", "u8", "u16", "u32", "u64":
		return "int"
	case "float", "f32":
		return "float"
	case "string", "str":
		return "string"
	case "bool":
		return "bool"
	case "buffer":
		return "buffer[f32]"
	case "buffer_int":
		return "buffer[int]"
	case "to_bytes":
		return "array"
	case "from_bytes":
		return "buffer[f32]"
	case "from_bytes_int":
		return "buffer[int]"
	case "from_bytes_ok":
		return "bool"
	}
	loadStdlib()
	if m, ok := stdlibMethod("builtin." + name); ok && m.ReturnType != "" {
		return m.ReturnType
	}
	if m, ok := stdlibMethod(name); ok && m.ReturnType != "" {
		return m.ReturnType
	}
	return ""
}

func (r *memberResolver) methodResult(recvType, methodName string) string {
	if m, ok := r.methodInfo(recvType, methodName); ok {
		return firstReturn(m.sig)
	}
	if ret, ok := builtinMethodReturn(recvType, methodName); ok {
		return ret
	}
	return ""
}

// builtinMethodReturn returns the result type of a stdlib method on a builtin
// receiver (string, array, dict, buffer).
func builtinMethodReturn(recvType, methodName string) (string, bool) {
	category := builtinCategory(recvType)
	if category == "" {
		return "", false
	}
	loadStdlib()
	if m, ok := stdlibMethod(category + "." + methodName); ok && m.ReturnType != "" {
		return m.ReturnType, true
	}
	switch category {
	case "string":
		switch methodName {
		case "length", "count", "byte_len", "utf8_len", "byte_at":
			if methodName == "byte_at" {
				return "int", true
			}
			return "int", true
		case "upper", "lower", "replace", "camel_case", "snake_case",
			"pascal_case", "kebab_case", "lpad", "rpad", "pad", "strip",
			"get_file", "dup", "dupe", "prefix", "delete_range", "insert_at":
			return "string", true
		case "contains", "contains_ci", "match":
			return "bool", true
		case "split":
			return "array[string]", true
		}
	case "array":
		switch methodName {
		case "length", "total", "index_of", "find":
			return "int", true
		case "pop", "pick":
			if elem := elementType(recvType); elem != "" {
				return elem, true
			}
			return "any", true
		case "push", "append", "insert", "erase", "remove", "sort",
			"sort_strings", "reverse", "shuffle", "fill", "slice", "dup",
			"dupe", "clear":
			return strings.TrimSpace(recvType), true
		case "has", "contains":
			return "bool", true
		case "join":
			return "string", true
		}
	case "dict":
		switch methodName {
		case "size":
			return "int", true
		case "has", "has_all":
			return "bool", true
		case "keys":
			return "array[string]", true
		case "values":
			return "array", true
		case "get":
			return "any", true
		case "merge", "sort", "stable_sort":
			return strings.TrimSpace(recvType), true
		case "remove", "delete":
			return "bool", true
		case "clear":
			return "void", true
		}
	}
	return "", false
}

func builtinCategory(t string) string {
	t = normalizeTypeKey(t)
	switch {
	case t == "string" || t == "char*":
		return "string"
	case t == "array" || strings.HasPrefix(t, "array[") || strings.HasPrefix(t, "array<"):
		return "array"
	case t == "dict" || strings.HasPrefix(t, "dict[") || strings.HasPrefix(t, "dict<"):
		return "dict"
	}
	return ""
}

func elementType(t string) string {
	t = strings.TrimSpace(t)
	if strings.HasPrefix(t, "array[") && strings.HasSuffix(t, "]") {
		return strings.TrimSpace(t[len("array[") : len(t)-1])
	}
	if strings.HasPrefix(t, "array<") && strings.HasSuffix(t, ">") {
		return strings.TrimSpace(t[len("array<") : len(t)-1])
	}
	if strings.HasPrefix(t, "buffer[") && strings.HasSuffix(t, "]") {
		return strings.TrimSpace(t[len("buffer[") : len(t)-1])
	}
	if strings.HasPrefix(t, "dict[") && strings.HasSuffix(t, "]") {
		inner := t[len("dict[") : len(t)-1]
		if i := strings.LastIndex(inner, ","); i >= 0 {
			return strings.TrimSpace(inner[i+1:])
		}
	}
	if strings.HasPrefix(t, "dict<") && strings.HasSuffix(t, ">") {
		inner := t[len("dict<") : len(t)-1]
		if i := strings.LastIndex(inner, ","); i >= 0 {
			return strings.TrimSpace(inner[i+1:])
		}
	}
	switch t {
	case "string":
		return "char"
	case "buffer":
		return "float"
	}
	return ""
}

// ---- small text scanning helpers -----------------------------------------

func readIdentText(s string, pos int) (string, int) {
	start := pos
	for pos < len(s) && isIdentTextChar(s[pos]) {
		pos++
	}
	return s[start:pos], pos
}

func isIdentTextChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func isSimpleIdentText(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isIdentTextChar(s[i]) {
			return false
		}
	}
	return true
}

func skipSpaceText(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos
}

// matchBalanced returns the index of the closing bracket matching the opener
// at open, or -1. Quotes and nested brackets are skipped.
func matchBalanced(s string, open int, openCh, closeCh byte) int {
	if open < 0 || open >= len(s) || s[open] != openCh {
		return -1
	}
	depth := 0
	inQuote := byte(0)
	for i := open; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inQuote = c
		case openCh:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isStringLiteralText(s string) bool {
	if len(s) < 2 {
		return false
	}
	quote := s[0]
	if quote != '"' && quote != '\'' {
		return false
	}
	return s[len(s)-1] == quote
}

func isCharLiteralText(s string) bool {
	return len(s) >= 3 && s[0] == '\'' && s[len(s)-1] == '\''
}

func isNumberLiteralText(s string) bool {
	if s == "" {
		return false
	}
	seenDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			seenDigit = true
			continue
		}
		if c == '.' || c == '_' || c == 'x' || c == 'X' ||
			(c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return seenDigit
}

// receiverExprBefore extracts the receiver expression ending just before the
// dot at dotPos. It walks back over identifiers, member dots, calls and
// indexing so `fr.phys`, `a.models[i]` and `make_node().` all work.
func receiverExprBefore(line string, dotPos int) (string, string) {
	if dotPos <= 0 || dotPos > len(line) {
		return "", ""
	}
	i := dotPos - 1
	for i >= 0 {
		c := line[i]
		if isIdentTextChar(c) || c == '_' || c == '.' {
			i--
			continue
		}
		switch c {
		case ']':
			open := matchBalancedBackward(line, i, '[', ']')
			if open < 0 {
				return strings.TrimSpace(line[i+1 : dotPos]), ""
			}
			i = open - 1
			continue
		case ')':
			open := matchBalancedBackward(line, i, '(', ')')
			if open < 0 {
				return strings.TrimSpace(line[i+1 : dotPos]), ""
			}
			i = open - 1
			continue
		case '"', '\'':
			quote := c
			open := i - 1
			for open >= 0 {
				if line[open] == quote && (open == 0 || line[open-1] != '\\') {
					break
				}
				open--
			}
			if open < 0 {
				return "", ""
			}
			return line[open:dotPos], "string"
		case '>':
			open := matchBalancedBackward(line, i, '<', '>')
			if open >= 0 {
				return line[open:dotPos], "dict"
			}
			return strings.TrimSpace(line[i+1 : dotPos]), ""
		default:
			return strings.TrimSpace(line[i+1 : dotPos]), ""
		}
	}
	return strings.TrimSpace(line[i+1 : dotPos]), ""
}

func matchBalancedBackward(s string, close int, openCh, closeCh byte) int {
	if close < 0 || close >= len(s) || s[close] != closeCh {
		return -1
	}
	depth := 0
	inQuote := byte(0)
	for i := close; i >= 0; i-- {
		c := s[i]
		if inQuote != 0 {
			if c == inQuote && (i == 0 || s[i-1] != '\\') {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			// Scan forward to find whether this quote closes a literal that
			// ends at/after close. Simpler: treat it as a quote boundary.
			inQuote = c
		case closeCh:
			depth++
		case openCh:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}
