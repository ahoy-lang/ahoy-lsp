package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

func (s *Server) handleHover(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.HoverParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal hover params: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil {
		return reply(ctx, nil, nil)
	}

	// Safety check: prevent processing huge files
	if len(doc.Content) > maxHoverBytes {
		return reply(ctx, nil, nil)
	}

	if int(params.Position.Line) < 0 || int(params.Position.Character) < 0 || int(params.Position.Line) >= len(doc.Lines) {
		return reply(ctx, nil, nil)
	}
	character := lspCharacterToByte(doc.Lines[params.Position.Line], int(params.Position.Character), doc.PositionEncoding)
	hover := computeHover(doc, int(params.Position.Line), character)
	if hover == nil {
		return reply(ctx, nil, nil)
	}
	return reply(ctx, *hover, nil)
}

func makeHover(text string) *protocol.Hover {
	return &protocol.Hover{
		Contents: protocol.MarkupContent{Kind: protocol.Markdown, Value: text},
	}
}

// computeHover builds the hover result for a document position. It is kept
// separate from the JSON-RPC handler so hover behaviour is testable.
func computeHover(doc *Document, line0, character int) *protocol.Hover {
	if doc == nil || doc.Lines == nil || line0 < 0 || line0 >= len(doc.Lines) {
		return nil
	}
	line := doc.Lines[line0]
	if character < 0 || character > len(line) {
		return nil
	}

	// Hovering a $ explains the block it closes.
	if getCharAtPosition(doc, line0, character) == '$' {
		if blockStart := findBlockStart(doc, line0); blockStart != nil {
			startLine := int(blockStart.Range.Start.Line)
			if startLine >= 0 && startLine < len(doc.Lines) {
				lineContent := strings.TrimSpace(doc.Lines[startLine])
				return makeHover(fmt.Sprintf("**Block End**\n\nCloses block starting at line %d:\n```ahoy\n%s\n```", startLine+1, lineContent))
			}
		}
	}

	word := getWordAtPosition(doc, line0, character)
	if word == "" {
		return nil
	}
	debugf("Hover word: %s", word)

	resolver := doc.memberResolverSnapshot()

	// Member access context: resolve the receiver expression, not just the
	// identifier immediately before the dot. This makes a.play_scene_path,
	// fr.phys and fr.phys.joint_anchor_y resolve through the struct types.
	beforeCursor := line
	if character < len(beforeCursor) {
		beforeCursor = beforeCursor[:character]
	}
	if dotIdx := strings.LastIndex(beforeCursor, "."); dotIdx >= 0 {
		exprPart := strings.TrimSpace(beforeCursor[:dotIdx])
		objectType := resolver.resolve(exprPart, line0, character)
		if objectType == "" {
			if recv, _ := receiverExprBefore(line, dotIdx); recv != "" && recv != exprPart {
				objectType = resolver.resolve(recv, line0, character)
			}
		}
		if objectType == "" && exprPart != "" {
			objectType = inferTypeFromExpression(doc, exprPart, line0)
		}

		if objectType != "" {
			if f, ok := resolver.fieldInfo(objectType, word); ok {
				return makeHover(fieldHoverText(f, objectType))
			}
			if m, ok := resolver.methodInfo(objectType, word); ok {
				return makeHover(methodHoverText(m, objectType))
			}
			if category := builtinCategory(objectType); category != "" {
				if text := getMethodHoverForCategory(word, category); text != "" {
					return makeHover(text)
				}
			}
			if enum, ok := resolver.enums[normalizeTypeKey(objectType)]; ok {
				if f, exists := enum.Fields[word]; exists {
					return makeHover(fmt.Sprintf("```ahoy\n%s\n```\n\n**Enum Member** `%s.%s`\n\nValue: `%s`", word, enum.Name, word, f.Type))
				}
			}
		} else if exprPart != "" && ahoy.IsStdlibNamespace(exprPart) {
			if text := namespaceMemberHover(exprPart, word); text != "" {
				return makeHover(text)
			}
		}
	}

	// Current-file symbols first (parameters and locals included), then
	// program-wide declarations.
	if sym := resolver.lookupSymbolAt(word, line0, character); sym != nil {
		return makeHover(buildHoverText(sym))
	}

	// C header symbols.
	if text := cHeaderHoverText(doc, word); text != "" {
		return makeHover(text)
	}

	// Built-ins and keywords.
	if text := getBuiltinFunctionHover(word); text != "" {
		return makeHover(text)
	}
	if looksLikeWhenFlag(line, word) {
		return makeHover(buildFlagHover(word))
	}
	if text := getKeywordHover(word); text != "" {
		return makeHover(text)
	}
	return nil
}

func fieldHoverText(f structFieldDecl, objectType string) string {
	text := fmt.Sprintf("```ahoy\n%s: %s\n```\n\n", f.Name, f.Type)
	if f.Nested {
		text += fmt.Sprintf("**Nested Type** `%s.%s`\n\n", objectType, f.Name)
	} else {
		text += fmt.Sprintf("**Field** of `%s`\n\n", objectType)
	}
	if f.Line > 0 {
		file := strings.TrimPrefix(string(f.URI), "file://")
		if file != "" {
			text += fmt.Sprintf("Defined at %s:%d", filepath.Base(file), f.Line)
		} else {
			text += fmt.Sprintf("Defined at line %d", f.Line)
		}
	}
	return text
}

func methodHoverText(m methodDeclInfo, objectType string) string {
	params := []string{}
	recvName := "recv"
	if m.node != nil && len(m.node.Children) > 0 && m.node.Children[0] != nil && len(m.node.Children[0].Children) > 0 {
		if p := m.node.Children[0].Children[0]; p != nil && p.Value != "" {
			recvName = p.Value
		}
	}
	if m.sig != nil {
		for i, p := range m.sig.Parameters {
			if i == 0 && !m.info.Associated {
				continue
			}
			ps := p.Name
			if p.Type != "" && p.Type != "any" && p.Type != "generic" {
				ps += ":" + p.Type
			}
			params = append(params, ps)
		}
	}
	ret := firstReturn(m.sig)
	if ret == "" {
		ret = "void"
	}
	var text string
	if m.info.Associated {
		text = fmt.Sprintf("```ahoy\n@ %s.%s |%s| %s:\n```\n\n", objectType, m.info.Name, strings.Join(params, ", "), ret)
		text += fmt.Sprintf("**Associated Function** `%s.%s`", objectType, m.info.Name)
	} else {
		text = fmt.Sprintf("```ahoy\n@ (%s %s) %s |%s| %s:\n```\n\n", recvName, objectType, m.info.Name, strings.Join(params, ", "), ret)
		text += fmt.Sprintf("**Method** `%s.%s`", objectType, m.info.Name)
	}
	if m.node != nil && m.node.Line > 0 {
		file := strings.TrimPrefix(string(m.uri), "file://")
		if file != "" {
			text += fmt.Sprintf("\n\nDefined at %s:%d", filepath.Base(file), m.node.Line)
		} else {
			text += fmt.Sprintf("\n\nDefined at line %d", m.node.Line)
		}
	}
	return text
}

// namespaceMemberHover shows compile-time namespace members (math.sin,
// reflect.member_count, ...). The reflect namespace folds at compile time and
// has no stdlib entry.
func namespaceMemberHover(namespace, word string) string {
	if namespace == "reflect" {
		switch word {
		case "type_name":
			return "```ahoy\nreflect.type_name(x)\n```\n\n**Compile-time reflection**: string type name of `x`."
		case "field_count":
			return "```ahoy\nreflect.field_count(T)\n```\n\n**Compile-time reflection**: number of fields in struct `T`."
		case "field_name":
			return "```ahoy\nreflect.field_name(T, i)\n```\n\n**Compile-time reflection**: name of field `i` in declaration order."
		case "field_type":
			return "```ahoy\nreflect.field_type(T, i)\n```\n\n**Compile-time reflection**: declared type of field `i`."
		case "member_count":
			return "```ahoy\nreflect.member_count(E)\n```\n\n**Compile-time reflection**: number of members in enum `E`."
		case "member_name":
			return "```ahoy\nreflect.member_name(E, i)\n```\n\n**Compile-time reflection**: member `i` of enum `E`."
		case "variant_count":
			return "```ahoy\nreflect.variant_count(S)\n```\n\n**Compile-time reflection**: number of variants in sum `S`."
		case "variant_name":
			return "```ahoy\nreflect.variant_name(S, i)\n```\n\n**Compile-time reflection**: variant `i` of sum `S`."
		}
		return ""
	}
	canonical, ok := ahoy.StdlibNamespaceFunction(namespace, word)
	if !ok {
		return ""
	}
	loadStdlib()
	text := ""
	if m, found := stdlibMethod("builtin." + word); found {
		text = fmt.Sprintf("```ahoy\n%s.%s|%s| -> %s\n```\n\n", namespace, word, m.Params, m.ReturnType)
	} else if m, found := stdlibMethod(canonical); found {
		text = fmt.Sprintf("```ahoy\n%s.%s|%s| -> %s\n```\n\n", namespace, word, m.Params, m.ReturnType)
	} else {
		text = fmt.Sprintf("```ahoy\n%s.%s(...)\n```\n\n", namespace, word)
	}
	text += fmt.Sprintf("**Stdlib Function** (namespace `%s`)", namespace)
	return text
}

func buildFlagHover(flag string) string {
	switch flag {
	case "RELEASE":
		return "```ahoy\nwhen RELEASE then\n```\n\n**Built-in build flag** `RELEASE`\n\nSet by the compiler's `-release` option. It is not declared in Ahoy source, so it has no source definition; dev builds simply do not see it."
	case "WINDOWS", "LINUX", "MACOS", "WEB", "POSIX", "UNIX":
		return fmt.Sprintf("```ahoy\nwhen %s then\n```\n\n**Built-in platform flag** `%s`\n\nProvided automatically from the build target.", flag, flag)
	}
	return fmt.Sprintf("```ahoy\nwhen %s then\n```\n\n**Build flag** `%s`\n\nPass `-D %s` on the compiler command line, or add it to the build script.", flag, flag, flag)
}

// cHeaderHoverText mirrors the C-header hover descriptions that predate the
// type resolver. It only runs after Ahoy symbols missed, so a user-defined
// name always wins over a same-named C symbol.
func cHeaderHoverText(doc *Document, word string) string {
	if doc == nil || word == "" {
		return ""
	}
	if doc.CHeaderGlobal != nil {
		for cFuncName, cFunc := range doc.CHeaderGlobal.Functions {
			if ahoy.PascalToSnake(cFuncName) == word {
				paramList := ""
				for i, param := range cFunc.Parameters {
					if i > 0 {
						paramList += ", "
					}
					paramList += param.Type
					if param.Name != "" {
						paramList += " " + param.Name
					}
				}
				return fmt.Sprintf("```c\n%s %s(%s)\n```\n\n**C Function** from imported header\n\nCall as: `%s(...)`", cFunc.ReturnType, cFuncName, paramList, word)
			}
		}
		for enumName, cEnum := range doc.CHeaderGlobal.Enums {
			if value, ok := cEnum.Values[word]; ok {
				return fmt.Sprintf("```c\n%s\n```\n\n**C Enum Value** from %s\n\nValue: `%d`", word, enumName, value)
			}
		}
		if cDefine, ok := doc.CHeaderGlobal.Defines[word]; ok {
			return fmt.Sprintf("```c\n#define %s %s\n```\n\n**C Define** from imported header", word, cDefine.Value)
		}
		for structName, cStruct := range doc.CHeaderGlobal.Structs {
			if structName == word {
				text := fmt.Sprintf("```c\ntypedef struct %s {\n", structName)
				for _, field := range cStruct.Fields {
					text += fmt.Sprintf("    %s %s;\n", field.Type, field.Name)
				}
				text += "} " + structName + ";\n```\n\n**C Struct** from imported header\n\nUse as: `" + word + "{...}`"
				return text
			}
		}
		if doc.CHeaderGlobal.Typedefs != nil {
			if td, ok := doc.CHeaderGlobal.Typedefs[word]; ok {
				return fmt.Sprintf("```c\ntypedef %s %s;\n```\n\n**C Typedef** from imported header", td.BaseType, word)
			}
		}
	}
	for _, headerInfo := range doc.CHeaders {
		if headerInfo == nil {
			continue
		}
		for cFuncName, cFunc := range headerInfo.Functions {
			if ahoy.PascalToSnake(cFuncName) == word {
				paramList := ""
				for i, param := range cFunc.Parameters {
					if i > 0 {
						paramList += ", "
					}
					paramList += param.Type
					if param.Name != "" {
						paramList += " " + param.Name
					}
				}
				return fmt.Sprintf("```c\n%s %s(%s)\n```\n\n**C Function** from namespaced import\n\nCall as: `%s(...)`", cFunc.ReturnType, cFuncName, paramList, word)
			}
		}
		if cEnum, ok := headerInfo.Enums[word]; ok {
			text := fmt.Sprintf("```c\n%s\n```\n\n**C Enum** from namespaced import", word)
			if len(cEnum.Values) > 0 {
				text += "\n\nValues: "
				first := true
				for name := range cEnum.Values {
					if !first {
						text += ", "
					}
					text += "`" + name + "`"
					first = false
				}
			}
			return text
		}
		if cDefine, ok := headerInfo.Defines[word]; ok {
			return fmt.Sprintf("```c\n#define %s %s\n```\n\n**C Define** from namespaced import", word, cDefine.Value)
		}
		for structName, cStruct := range headerInfo.Structs {
			if structName == word {
				text := fmt.Sprintf("```c\ntypedef struct %s {\n", structName)
				for _, field := range cStruct.Fields {
					text += fmt.Sprintf("    %s %s;\n", field.Type, field.Name)
				}
				text += "} " + structName + ";\n```\n\n**C Struct** from namespaced import"
				return text
			}
		}
		if headerInfo.Typedefs != nil {
			if td, ok := headerInfo.Typedefs[word]; ok {
				return fmt.Sprintf("```c\ntypedef %s %s;\n```\n\n**C Typedef** from namespaced import", td.BaseType, word)
			}
		}
	}
	return ""
}

func buildHoverText(symbol *Symbol) string {
	var text string

	switch symbol.Kind {
	case SymbolKindVariable:
		text = fmt.Sprintf("```ahoy\n%s: %s\n```\n\n", symbol.Name, symbol.Type)
		text += fmt.Sprintf("**Variable** `%s`\n\n", symbol.Name)
		if symbol.Type != "" {
			text += fmt.Sprintf("Type: `%s`\n\n", symbol.Type)
		}
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	case SymbolKindFunction:
		// Build parameter list
		params := []string{}
		for _, param := range symbol.Parameters {
			paramStr := param.Name
			if param.Type != "" && param.Type != "generic" && param.Type != "any" {
				paramStr += ":" + param.Type
			}
			params = append(params, paramStr)
		}

		// Build signature: @ name :: |params| returnType:
		returnType := symbol.Type
		if returnType == "" {
			returnType = "void"
		}

		text = fmt.Sprintf("```ahoy\n@ %s :: |%s| %s:\n```\n\n",
			symbol.Name,
			strings.Join(params, ", "),
			returnType)
		text += fmt.Sprintf("**Function** `%s`\n\n", symbol.Name)
		if len(symbol.Parameters) > 0 {
			text += "**Parameters:**\n"
			for _, param := range symbol.Parameters {
				text += fmt.Sprintf("- `%s`: %s\n", param.Name, param.Type)
			}
			text += "\n"
		}
		if returnType != "void" {
			text += fmt.Sprintf("**Returns:** `%s`\n\n", returnType)
		}
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	case SymbolKindParameter:
		text = fmt.Sprintf("```ahoy\n%s: %s\n```\n\n", symbol.Name, symbol.Type)
		text += fmt.Sprintf("**Parameter** `%s`\n\n", symbol.Name)
		if symbol.Type != "" {
			text += fmt.Sprintf("Type: `%s`", symbol.Type)
		}

	case SymbolKindAlias:
		text = fmt.Sprintf("```ahoy\nalias %s: %s\n```\n\n", symbol.Name, symbol.Type)
		text += fmt.Sprintf("**Type Alias** `%s`\n\n", symbol.Name)
		text += fmt.Sprintf("Aliased type: `%s`\n\n", symbol.Type)
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	case SymbolKindEnum:
		text = fmt.Sprintf("```ahoy\n%s enum\n```\n\n", symbol.Name)
		text += fmt.Sprintf("**Enum** `%s`\n\n", symbol.Name)
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	case SymbolKindEnumValue:
		text = fmt.Sprintf("```ahoy\n%s\n```\n\n", symbol.Name)
		text += fmt.Sprintf("**Enum Value** `%s`\n\n", symbol.Name)
		if symbol.Type != "" {
			text += fmt.Sprintf("From enum: `%s`\n\n", symbol.Type)
		}
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	case SymbolKindStruct:
		text = fmt.Sprintf("```ahoy\nstruct %s:\n", symbol.Name)
		if len(symbol.Fields) > 0 {
			// Use FieldOrder if available, otherwise fall back to map iteration
			fieldNames := symbol.FieldOrder
			if len(fieldNames) == 0 {
				for fieldName := range symbol.Fields {
					fieldNames = append(fieldNames, fieldName)
				}
			}
			// Deduplicate field names while preserving order
			seen := make(map[string]bool)
			dedupedNames := make([]string, 0, len(fieldNames))
			for _, name := range fieldNames {
				if !seen[name] {
					seen[name] = true
					dedupedNames = append(dedupedNames, name)
				}
			}
			for _, fieldName := range dedupedNames {
				field := symbol.Fields[fieldName]
				if field == nil {
					continue
				}
				if len(field.Fields) > 0 {
					// Nested type
					text += fmt.Sprintf("  type %s:\n", fieldName)
					// Use FieldOrder for nested type too
					nestedNames := field.FieldOrder
					if len(nestedNames) == 0 {
						for nestedFieldName := range field.Fields {
							nestedNames = append(nestedNames, nestedFieldName)
						}
					}
					// Deduplicate nested field names
					nestedSeen := make(map[string]bool)
					dedupedNestedNames := make([]string, 0, len(nestedNames))
					for _, name := range nestedNames {
						if !nestedSeen[name] {
							nestedSeen[name] = true
							dedupedNestedNames = append(dedupedNestedNames, name)
						}
					}
					for _, nestedFieldName := range dedupedNestedNames {
						nestedField := field.Fields[nestedFieldName]
						if nestedField == nil {
							continue
						}
						text += fmt.Sprintf("    %s: %s", nestedFieldName, nestedField.Type)
						if nestedField.DefaultValue != "" {
							text += fmt.Sprintf(" = %s", nestedField.DefaultValue)
						}
						text += "\n"
					}
				} else {
					// Regular field
					text += fmt.Sprintf("  %s: %s", fieldName, field.Type)
					if field.DefaultValue != "" {
						text += fmt.Sprintf(" = %s", field.DefaultValue)
					}
					text += "\n"
				}
			}
		}
		text += "```\n\n"
		text += fmt.Sprintf("**Struct** `%s`\n\n", symbol.Name)
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	case SymbolKindStructField:
		text = fmt.Sprintf("```ahoy\n%s: %s\n```\n\n", symbol.Name, symbol.Type)
		text += fmt.Sprintf("**Field** `%s`\n\n", symbol.Name)
		if symbol.Type != "" {
			text += fmt.Sprintf("Type: `%s`", symbol.Type)
		}

	case SymbolKindConstant:
		text = fmt.Sprintf("```ahoy\n%s :: %s\n```\n\n", symbol.Name, symbol.Type)
		text += fmt.Sprintf("**Constant** `%s`\n\n", symbol.Name)
		if symbol.Type != "" {
			text += fmt.Sprintf("Type: `%s`\n\n", symbol.Type)
		}
		text += fmt.Sprintf("Defined at line %d", symbol.Line)

	default:
		text = fmt.Sprintf("**%s**\n\nDefined at line %d", symbol.Name, symbol.Line)
	}

	return text
}

func getKeywordHover(keyword string) string {
	keywordDocs := map[string]string{
		"if":             "**if** - Runtime conditional\n\nSyntax: `if condition then ... $`",
		"guard":          "**guard** - Guard clause: the condition must hold, or the else arm diverges\n\nSyntax: `guard condition else return $`\n\nA guard `else` must end in `return`, `halt` or `next`.",
		"else":           "**else** - Alternative branch in an `if` chain\n\nSyntax: `if condition then ... else ... $`",
		"elif":           "**elif** - Additional condition in an `if` chain\n\nSyntax: `if cond1 then ... elif cond2 then ... $`",
		"then":           "**then** - Begins the body of a conditional or loop",
		"do":             "**do** - Begins the body of a loop",
		"end":            "**end** - Closes a block (if, loop, func, etc.)",
		"loop":           "**loop** - Loop statement\n\nSyntax:\n- `loop condition do ... end`\n- `loop i:start to end do ... end`\n- `loop element in array do ... end`",
		"in":             "**in** - Used in for-in loops\n\nSyntax: `loop element in array do ... end`",
		"to":             "**to** - Range operator in loops\n\nSyntax: `loop i:1 to 10 do ... end`",
		"func":           "**func** - Function definition\n\nSyntax: `func name param1 type1 param2 type2 do ... end`",
		"return":         "**return** - Return from function\n\nSyntax: `return value`",
		"break":          "**break** - Exit from loop",
		"skip":           "**skip** - Continue to next loop iteration (like continue)",
		"switch":         "**switch** - Switch statement\n\nSyntax: `switch value on case1 do ... case2 do ... end`",
		"on":             "**on** - Used in switch statements",
		"#if":            "**#if** - Compile-time conditional\n\nSyntax: `#if CONDITION then ... elif CONDITION then ... else ... $`",
		"import":         "**import** - Import external library\n\nSyntax: `import \"library.h\"`",
		"ahoy":           "**ahoy** - Print statement (shorthand for print)\n\nSyntax: `ahoy \"Hello!\"`",
		"log":            "**log** - Log message to file with timestamp\n\nSyntax: `log|\"message\", \"file.log\"|`",
		"panic":          "**panic** - Print error and exit program\n\nSyntax: `panic|\"error message\"|`",
		"is":             "**is** - Equality operator (==)\n\nSyntax: `if x is 5 then ... $`",
		"not":            "**not** - Logical NOT operator (!)\n\nSyntax: `if not condition then ... $`",
		"and":            "**and** - Logical AND operator (&&)\n\nSyntax: `if cond1 and cond2 then ... $`",
		"or":             "**or** - Logical OR operator (||)\n\nSyntax: `if cond1 or cond2 then ... end`",
		"true":           "**true** - Boolean true value",
		"false":          "**false** - Boolean false value",
		"enum":           "**enum** - Enumeration definition\n\nSyntax: `name enum: VALUE1 VALUE2 VALUE3 end`",
		"struct":         "**struct** - Structure definition\n\nSyntax: `name struct: field1 type1 field2 type2 end`",
		"type":           "**type** - Type alias",
		"int":            "**int** - Integer type (32-bit signed)",
		"float":          "**float** - Floating-point number type (64-bit)",
		"f32":            "**f32** - 4-byte float type (C `float`)\n\nAlso a cast: `f32(1.5)`",
		"i8":             "**i8** - Signed 8-bit integer type\n\nAlso a cast: `i8(-120)`",
		"u8":             "**u8** - Unsigned 8-bit integer type\n\nAlso a cast: `u8(250)`",
		"i16":            "**i16** - Signed 16-bit integer type\n\nAlso a cast: `i16(-30000)`",
		"u16":            "**u16** - Unsigned 16-bit integer type\n\nAlso a cast: `u16(65535)`",
		"i32":            "**i32** - Signed 32-bit integer type\n\nAlso a cast: `i32(-5)`",
		"u32":            "**u32** - Unsigned 32-bit integer type\n\nAlso a cast: `u32(4000000000)`",
		"i64":            "**i64** - Signed 64-bit integer type\n\nAlso a cast: `i64(3000000000)`",
		"u64":            "**u64** - Unsigned 64-bit integer type\n\nAlso a cast: `u64(18446744073709551615)`",
		"buffer":         "**buffer** - Flat POD buffer type (`buffer[f32]`)\n\n`buffer|n|` allocates a zeroed buffer of length n",
		"buffer_int":     "**buffer_int** - Int-lane buffer (`buffer[int]`, int32 storage)\n\n`buffer_int|n|` allocates a zeroed buffer of length n",
		"grow":           "**grow** - Grow a buffer: `grow|buf, n|` returns a new buffer of length n with the contents copied over",
		"sin":            "**sin** - Sine: `sin|x|` gives sin(x) in radians",
		"cos":            "**cos** - Cosine: `cos|x|` gives cos(x) in radians",
		"tan":            "**tan** - Tangent: `tan|x|` gives tan(x) in radians",
		"asin":           "**asin** - Arcsine: `asin|x|` gives asin(x), x clamped to [-1, 1]",
		"acos":           "**acos** - Arccosine: `acos|x|` gives acos(x), x clamped to [-1, 1]",
		"atan":           "**atan** - Arctangent: `atan|x|` gives atan(x)",
		"atan2":          "**atan2** - Two-argument arctangent: `atan2|y, x|` gives the angle of (x, y)",
		"fmod":           "**fmod** - Float remainder: `fmod|x, y|` gives x mod y",
		"ln":             "**ln** - Natural log: `ln|x|` gives ln(x), 0 when x is not positive",
		"exp":            "**exp** - Exponential: `exp|x|` gives e^x",
		"time_now":       "**time_now** - Monotonic clock: `time_now||` gives seconds since program start",
		"to_bytes":       "**to_bytes** - Serialize a buffer: `to_bytes|buf|` gives an array[int] image (LE u32 count, then LE float32 bytes)",
		"from_bytes":     "**from_bytes** - Verified rebuild: `from_bytes|bytes|` gives the buffer[f32], or an empty buffer when framing fails",
		"from_bytes_int": "**from_bytes_int** - Verified int rebuild: `from_bytes_int|bytes|` gives the buffer[int], or an empty buffer when framing or lane fails",
		"from_bytes_ok":  "**from_bytes_ok** - Verify an image: `from_bytes_ok|bytes|` is true only when length, count, tags and ranges all check out",
		"string":         "**string** - String type",
		"bool":           "**bool** - Boolean type",
		"dict":           "**dict** - Dictionary/map type",
	}

	if doc, ok := keywordDocs[keyword]; ok {
		return doc
	}
	return ""
}

func getBuiltinFunctionHover(funcName string) string {
	builtinFunctions := map[string]string{
		"read_json":           "**read_json** - Read and parse JSON file\n\nSyntax: `result, err : read_json|\"file.json\"|`\n\nReturns: (AhoyJSON*, error string)\n\nExample:\n```ahoy\nconfig, err : read_json|\"config.json\"|\nif err then\n    print|err|\n    return\n$\nversion : config.version\n```",
		"write_json":          "**write_json** - Write JSON to file\n\nSyntax: `err : write_json|\"file.json\", json_obj|`\n\nReturns: error string or NULL\n\nExample:\n```ahoy\nerr : write_json|\"output.json\", my_json|\n```",
		"ahoy_json_string":    "**ahoy_json_string** - Extract string value from JSON\n\nSyntax: `str : ahoy_json_string|json_node|`\n\nReturns: String value\n\nExample:\n```ahoy\nversion : config.version\nver_str : ahoy_json_string|version|\nprint|ver_str|\n```",
		"ahoy_json_int":       "**ahoy_json_int** - Extract integer value from JSON\n\nSyntax: `num : ahoy_json_int|json_node|`\n\nReturns: Integer value\n\nExample:\n```ahoy\ncount : config.count\ncount_val : ahoy_json_int|count|\n```",
		"ahoy_json_number":    "**ahoy_json_number** - Extract number value from JSON\n\nSyntax: `num : ahoy_json_number|json_node|`\n\nReturns: Double/float value",
		"ahoy_json_bool":      "**ahoy_json_bool** - Extract boolean value from JSON\n\nSyntax: `flag : ahoy_json_bool|json_node|`\n\nReturns: Boolean (0 or 1)",
		"ahoy_json_get":       "**ahoy_json_get** - Get property from JSON object\n\nSyntax: `prop : ahoy_json_get|json_obj, \"key\"|`\n\nNote: Usually used automatically with dot notation: `json.property`",
		"ahoy_json_get_index": "**ahoy_json_get_index** - Get element from JSON array\n\nSyntax: `elem : ahoy_json_get_index|json_arr, index|`\n\nNote: Usually used automatically with array access: `json.arr[0]`",
		"log":                 "**log** - Log message to file with timestamp\n\nSyntax: `log|message, file_path|`\n\nExample:\n```ahoy\nlog|\"Application started\", \"app.log\"|\nlog|\"Error occurred\", \"errors.log\"|\n```\n\nThe log function:\n- Creates the file if it doesn't exist\n- Appends to existing files\n- Automatically adds timestamp to each entry\n- Useful for debugging and monitoring",
		"panic":               "**panic** - Print error message and exit program\n\nSyntax: `panic|error_message|`\n\nExample:\n```ahoy\nif file_not_found then\n    panic|\"Critical error: config.json not found\"|\n$\n```\n\nThe panic function:\n- Prints the error message to stderr with \"PANIC:\" prefix\n- Immediately exits the program with code 1\n- Useful for unrecoverable errors",
		"path_join":           "**path_join** - Join two path parts\n\nSyntax: `path_join|a, b|`\n\nReturns: Joined path with exactly one separator",
		"path_parent":         "**path_parent** - One directory up\n\nSyntax: `path_parent|path|`\n\nReturns: Parent directory ('a/b/c' -> 'a/b')",
		"path_name":           "**path_name** - Final path component\n\nSyntax: `path_name|path|`\n\nReturns: File or directory name",
		"path_ends_with":      "**path_ends_with** - Suffix check\n\nSyntax: `path_ends_with|path, suffix|`\n\nReturns: Boolean",
		"fs_exists":           "**fs_exists** - Path exists\n\nSyntax: `fs_exists|path|`\n\nReturns: Boolean",
		"fs_is_dir":           "**fs_is_dir** - Is directory\n\nSyntax: `fs_is_dir|path|`\n\nReturns: Boolean",
		"fs_mkdir":            "**fs_mkdir** - Create one directory\n\nSyntax: `fs_mkdir|path|`\n\nReturns: Boolean",
		"fs_mkdirp":           "**fs_mkdirp** - Create directories\n\nSyntax: `fs_mkdirp|path|`\n\nReturns: Boolean (like mkdir -p)",
		"fs_write":            "**fs_write** - Write text file\n\nSyntax: `fs_write|path, text|`\n\nReturns: Boolean",
		"fs_remove":           "**fs_remove** - Remove file or empty directory\n\nSyntax: `fs_remove|path|`\n\nReturns: Boolean",
		"fs_copy":             "**fs_copy** - Copy file\n\nSyntax: `fs_copy|src, dst|`\n\nReturns: Boolean",
		"fs_rename":           "**fs_rename** - Rename or move\n\nSyntax: `fs_rename|from, to|`\n\nReturns: Boolean",
		"fs_list":             "**fs_list** - List directory\n\nSyntax: `names: fs_list|dir|`\n\nReturns: Sorted entry names (directories first)",
		"fs_mtime":            "**fs_mtime** - Modification time\n\nSyntax: `fs_mtime|path|`\n\nReturns: Seconds since epoch, 0 when unknown",
		"fs_read_text":        "**fs_read_text** - Read whole text file\n\nSyntax: `fs_read_text|path|`\n\nReturns: Contents, or '' when missing",
		"clock_string":        "**clock_string** - Wall-clock time\n\nSyntax: `clock_string||`\n\nReturns: Local time as HH:MM:SS",
		"clock_ms":            "**clock_ms** - Monotonic milliseconds\n\nSyntax: `clock_ms||`\n\nReturns: Float ms since an arbitrary point",
		"cwd":                 "**cwd** - Working directory\n\nSyntax: `cwd||`\n\nReturns: Current directory path",
		"exe_dir":             "**exe_dir** - Program directory\n\nSyntax: `exe_dir||`\n\nReturns: Folder holding the running program",
		"spawn_detached":      "**spawn_detached** - Launch detached process\n\nSyntax: `pid: spawn_detached|cmd|`\n\nReturns: Child pid, or -1 (Unix only)",
		"pid_alive":           "**pid_alive** - Is detached child running\n\nSyntax: `pid_alive|pid|`\n\nReturns: Boolean",
		"proc_kill":           "**proc_kill** - Terminate detached child\n\nSyntax: `proc_kill|pid|`\n\nReturns: Boolean",
		"open_folder":         "**open_folder** - Reveal in file manager\n\nSyntax: `open_folder|path|`\n\nReturns: Boolean",
		"open_file":           "**open_file** - Read a text file into lines\n\nSyntax: `lines, err := os.open_file|path|`\n\nReturns: Lines as array[string], and error (null on success). The file is closed before returning; `loop line in lines do` visits each line.",
	}

	if doc, ok := builtinFunctions[funcName]; ok {
		return fmt.Sprintf("```ahoy\n%s\n```\n\n%s\n\n**Built-in Function**", funcName, doc)
	}

	return ""
}

func getMethodHoverForCategory(method, category string) string {
	// Array methods
	arrayMethods := map[string]string{
		"push":    "**push** - Add element(s) to array\n\nSyntax: `arr.push(value)`\n\nReturns: Modified array",
		"pop":     "**pop** - Remove and return last element\n\nSyntax: `arr.pop()`\n\nReturns: Removed element",
		"length":  "**length** - Get array length\n\nSyntax: `arr.length`\n\nReturns: Integer",
		"total":   "**total** - Sum all numeric elements\n\nSyntax: `arr.total()`\n\nReturns: Number",
		"has":     "**has** - Check if array contains value\n\nSyntax: `arr.has(value)`\n\nReturns: Boolean",
		"sort":    "**sort** - Sort array in ascending order\n\nSyntax: `arr.sort()`\n\nReturns: Modified array",
		"reverse": "**reverse** - Reverse array order\n\nSyntax: `arr.reverse()`\n\nReturns: Modified array",
		"shuffle": "**shuffle** - Randomly shuffle array\n\nSyntax: `arr.shuffle()`\n\nReturns: Modified array",
		"pick":    "**pick** - Get random element\n\nSyntax: `arr.pick()`\n\nReturns: Random element",
		"fill":    "**fill** - Fill array with value\n\nSyntax: `arr.fill(value, count)`\n\nReturns: Filled array",
		"map":     "**map** - Transform each element\n\nSyntax: `arr.map(x => x * 2)`\n\nReturns: New array",
		"filter":  "**filter** - Keep elements matching condition\n\nSyntax: `arr.filter(x => x > 2)`\n\nReturns: New array",
	}

	// Dictionary methods
	dictMethods := map[string]string{
		"size":               "**size** - Get number of key-value pairs\n\nSyntax: `dict.size()`\n\nReturns: Integer",
		"has":                "**has** - Check if key exists\n\nSyntax: `dict.has(key)`\n\nReturns: Boolean",
		"has_all":            "**has_all** - Check if all keys exist\n\nSyntax: `dict.has_all(keys)`\n\nReturns: Boolean",
		"get":                "**get** - Value or fallback\n\nSyntax: `dict.get(key, default)`\n\nReturns: The value or the default when absent",
		"delete":             "**delete** - Alias for remove(key)",
		"keys":               "**keys** - Get array of all keys\n\nSyntax: `dict.keys()`\n\nReturns: Array of strings",
		"values":             "**values** - Get array of all values\n\nSyntax: `dict.values()`\n\nReturns: Array",
		"clear":              "**clear** - Remove all entries\n\nSyntax: `dict.clear()`\n\nReturns: Void",
		"remove":             "**remove** - Delete key-value pair\n\nSyntax: `dict.remove(key)`\n\nReturns: Boolean (true when present)",
		"merge":              "**merge** - Combine with another dict\n\nSyntax: `dict1.merge(dict2)`\n\nReturns: Merged dictionary",
		"sort_keys":          "**sort_keys** - Sort dict by keys\n\nSyntax: `dict.sort_keys()`\n\nReturns: Array of keys sorted alphabetically",
		"sort_values":        "**sort_values** - Sort dict by values\n\nSyntax: `dict.sort_values()`\n\nReturns: Array of values sorted ascending",
		"sort_keys_by_value": "**sort_keys_by_value** - Keys ordered by value\n\nSyntax: `dict.sort_keys_by_value()`\n\nReturns: Array of keys ordered by their values; reverse() + stats.head() gives the top keys",
		"sort":               "**sort** - Deprecated alias for sort_keys()\n\nSyntax: `dict.sort()`\n\nReturns: Array of keys sorted alphabetically",
		"stable_sort":        "**stable_sort** - Deprecated alias for sort_keys()\n\nSyntax: `dict.stable_sort()`\n\nReturns: Array of keys sorted alphabetically",
	}

	// String methods
	stringMethods := map[string]string{
		"length":      "**length** - Get string length\n\nSyntax: `str.length`\n\nReturns: Integer",
		"upper":       "**upper** - Convert to uppercase\n\nSyntax: `str.upper()`\n\nReturns: String",
		"lower":       "**lower** - Convert to lowercase\n\nSyntax: `str.lower()`\n\nReturns: String",
		"replace":     "**replace** - Replace substring\n\nSyntax: `str.replace(old, new)`\n\nReturns: Modified string",
		"contains":    "**contains** - Check if contains substring\n\nSyntax: `str.contains(substr)`\n\nReturns: Boolean",
		"contains_ci": "**contains_ci** - Case-insensitive contains\n\nSyntax: `str.contains_ci(substr)`\n\nReturns: Boolean",
		"match":       "**match** - Check if matches pattern\n\nSyntax: `str.match(pattern)`\n\nReturns: Boolean",
		"split":       "**split** - Split into array\n\nSyntax: `str.split(delimiter)`\n\nReturns: Array of strings",
		"count":       "**count** - Count substring occurrences\n\nSyntax: `str.count(substr)`\n\nReturns: Integer",
		"camel_case":  "**camel_case** - Convert to camelCase\n\nSyntax: `str.camel_case()`\n\nReturns: String",
		"snake_case":  "**snake_case** - Convert to snake_case\n\nSyntax: `str.snake_case()`\n\nReturns: String",
		"pascal_case": "**pascal_case** - Convert to PascalCase\n\nSyntax: `str.pascal_case()`\n\nReturns: String",
		"kebab_case":  "**kebab_case** - Convert to kebab-case\n\nSyntax: `str.kebab_case()`\n\nReturns: String",
		"lpad":        "**lpad** - Pad left to width\n\nSyntax: `str.lpad(width, pad)`\n\nReturns: Padded string",
		"rpad":        "**rpad** - Pad right to width\n\nSyntax: `str.rpad(width, pad)`\n\nReturns: Padded string",
		"pad":         "**pad** - Pad both sides to width\n\nSyntax: `str.pad(width, pad)`\n\nReturns: Padded string",
		"strip":       "**strip** - Remove leading/trailing whitespace\n\nSyntax: `str.strip()`\n\nReturns: Trimmed string",
		"get_file":    "**get_file** - Extract filename from path\n\nSyntax: `path.get_file()`\n\nReturns: Filename string",
	}

	switch category {
	case "array":
		if text, ok := arrayMethods[method]; ok {
			return fmt.Sprintf("```ahoy\n%s\n```\n\n%s\n\n**Array Method**", method, text)
		}
	case "dict":
		if text, ok := dictMethods[method]; ok {
			return fmt.Sprintf("```ahoy\n%s\n```\n\n%s\n\n**Dictionary Method**", method, text)
		}
	case "string":
		if text, ok := stringMethods[method]; ok {
			return fmt.Sprintf("```ahoy\n%s\n```\n\n%s\n\n**String Method**", method, text)
		}
	}
	return ""
}
