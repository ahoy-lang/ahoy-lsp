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

func (s *Server) handleCompletion(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.CompletionParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		debugf("Failed to unmarshal params in completion.go: %v", err)
		return reply(ctx, nil, nil)
	}

	doc := s.getDocument(params.TextDocument.URI)
	if doc == nil || doc.Lines == nil {
		return reply(ctx, protocol.CompletionList{Items: []protocol.CompletionItem{}}, nil)
	}

	items := []protocol.CompletionItem{}
	completionTruncated := false

	// Get the current line content from cached lines
	if int(params.Position.Line) >= len(doc.Lines) || int(params.Position.Line) < 0 {
		return reply(ctx, protocol.CompletionList{Items: items}, nil)
	}

	currentLine := doc.Lines[params.Position.Line]
	params.Position.Character = uint32(lspCharacterToByte(currentLine, int(params.Position.Character), doc.PositionEncoding))

	// Additional safety checks
	if len(currentLine) > maxLineLength {
		return reply(ctx, protocol.CompletionList{Items: items}, nil)
	}

	if int(params.Position.Character) > len(currentLine) || int(params.Position.Character) < 0 {
		return reply(ctx, protocol.CompletionList{Items: items}, nil)
	}

	// Get the word being typed
	prefix := ""
	if params.Position.Character > 0 {
		start := int(params.Position.Character) - 1
		for start >= 0 && (isIdentifierChar(rune(currentLine[start])) || currentLine[start] == '_') {
			start--
		}
		start++
		prefix = currentLine[start:params.Position.Character]
	}

	// FIRST: Check if we're typing after a C header namespace prefix (e.g., "rl.")
	// This must be checked BEFORE general dot completion
	if params.Position.Character > 0 {
		checkPos := int(params.Position.Character) - len(prefix) - 1
		if checkPos >= 0 && checkPos < len(currentLine) && currentLine[checkPos] == '.' {
			// Found a dot, check if what's before it is a C header namespace
			identEnd := checkPos - 1
			identStart := identEnd
			for identStart >= 0 && (isIdentifierChar(rune(currentLine[identStart])) || currentLine[identStart] == '_') {
				identStart--
			}
			identStart++
			if identStart <= identEnd {
				possibleNamespace := currentLine[identStart : identEnd+1]

				// Check if this is a C header namespace
				if headerInfo, ok := doc.CHeaders[possibleNamespace]; ok {
					// Yes! Provide C header namespace completions
					items := []protocol.CompletionItem{}

					// Add namespace functions (snake_case)
					for funcName, cFunc := range headerInfo.Functions {
						snakeName := ahoy.PascalToSnake(funcName)
						if prefix == "" || strings.HasPrefix(snakeName, prefix) {
							paramList := ""
							for i, param := range cFunc.Parameters {
								if i > 0 {
									paramList += ", "
								}
								if param.Name != "" {
									paramList += param.Name
								} else {
									paramList += param.Type
								}
							}

							items = append(items, protocol.CompletionItem{
								Label:  snakeName,
								Kind:   protocol.CompletionItemKindFunction,
								Detail: fmt.Sprintf("%s -> %s", paramList, cFunc.ReturnType),
							})
						}
					}

					// Add namespace enums
					for enumName := range headerInfo.Enums {
						if prefix == "" || strings.HasPrefix(enumName, prefix) {
							items = append(items, protocol.CompletionItem{
								Label:  enumName,
								Kind:   protocol.CompletionItemKindEnumMember,
								Detail: "C enum",
							})
						}
					}

					// Add namespace defines
					for defineName := range headerInfo.Defines {
						if prefix == "" || strings.HasPrefix(defineName, prefix) {
							items = append(items, protocol.CompletionItem{
								Label:  defineName,
								Kind:   protocol.CompletionItemKindConstant,
								Detail: "C define",
							})
						}
					}

					// Add namespace structs (keep exact C name, case-insensitive matching)
					for structName := range headerInfo.Structs {
						if prefix == "" || strings.HasPrefix(strings.ToLower(structName), strings.ToLower(prefix)) {
							items = append(items, protocol.CompletionItem{
								Label:  structName,
								Kind:   protocol.CompletionItemKindStruct,
								Detail: fmt.Sprintf("C struct %s", structName),
							})
						}
					}

					// Return early with namespace completions
					result := protocol.CompletionList{
						IsIncomplete: false,
						Items:        items,
					}
					return reply(ctx, result, nil)
				}

				// Check if this is a C enum type (e.g., ConfigFlags.)
				// Check in global header
				if doc.CHeaderGlobal != nil {
					if cEnum, ok := doc.CHeaderGlobal.Enums[possibleNamespace]; ok {
						// Yes! Provide enum member completions
						items := []protocol.CompletionItem{}
						for valueName, value := range cEnum.Values {
							if prefix == "" || strings.HasPrefix(valueName, prefix) {
								items = append(items, protocol.CompletionItem{
									Label:  valueName,
									Kind:   protocol.CompletionItemKindEnumMember,
									Detail: fmt.Sprintf("= %d", value),
								})
							}
						}
						result := protocol.CompletionList{
							IsIncomplete: false,
							Items:        items,
						}
						return reply(ctx, result, nil)
					}
				}

				// Check in namespaced headers
				for _, headerInfo := range doc.CHeaders {
					if cEnum, ok := headerInfo.Enums[possibleNamespace]; ok {
						items := []protocol.CompletionItem{}
						for valueName, value := range cEnum.Values {
							if prefix == "" || strings.HasPrefix(valueName, prefix) {
								items = append(items, protocol.CompletionItem{
									Label:  valueName,
									Kind:   protocol.CompletionItemKindEnumMember,
									Detail: fmt.Sprintf("= %d", value),
								})
							}
						}
						result := protocol.CompletionList{
							IsIncomplete: false,
							Items:        items,
						}
						return reply(ctx, result, nil)
					}
				}
			}
		}
	}

	// Compile-time namespaces: reflect, math, time, file, os, rand, std. These are
	// not packages (no import), so they are handled here before general dot
	// completion, which would otherwise look for a variable of that name.
	if params.Position.Character > 0 {
		checkPos := int(params.Position.Character) - len(prefix) - 1
		if checkPos >= 0 && checkPos < len(currentLine) && currentLine[checkPos] == '.' {
			identEnd := checkPos - 1
			identStart := identEnd
			for identStart >= 0 && (isIdentifierChar(rune(currentLine[identStart])) || currentLine[identStart] == '_') {
				identStart--
			}
			identStart++
			if identStart <= identEnd {
				ns := currentLine[identStart : identEnd+1]
				loadStdlib()
				var nsItems []protocol.CompletionItem
				matchedNamespace := false

				if ns == "reflect" {
					matchedNamespace = true
					for _, name := range []string{"type_name", "field_count", "field_name", "field_type", "member_count", "member_name", "variant_count", "variant_name"} {
						if prefix != "" && !strings.HasPrefix(name, prefix) {
							continue
						}
						nsItems = append(nsItems, protocol.CompletionItem{
							Label: name + "()", Kind: protocol.CompletionItemKindFunction,
							Detail:     "compile-time reflection",
							InsertText: name + "()",
							FilterText: name,
						})
					}
				} else if ahoy.IsStdlibNamespace(ns) {
					matchedNamespace = true
					for member, canonical := range ahoy.StdlibNamespaceMembers(ns) {
						if prefix != "" && !strings.HasPrefix(member, prefix) {
							continue
						}
						detail := "stdlib"
						insert := member + "()"
						// The generated reference now spells these as
						// `file.copy|...|`, so the loader keys them by the
						// member name. Older caches key by canonical name.
						m, ok := stdlibMethod(member)
						if !ok {
							m, ok = stdlibMethod(canonical)
						}
						if !ok {
							m, ok = stdlibMethod("builtin." + member)
						}
						if ok {
							detail = fmt.Sprintf("%s -> %s", m.Params, m.ReturnType)
							insert = member + callArgsFromStdlibParams(m.Params)
						}
						nsItems = append(nsItems, protocol.CompletionItem{
							Label: member + "()", Kind: protocol.CompletionItemKindFunction,
							Detail: detail, InsertText: insert, FilterText: member,
						})
					}
				}

				if matchedNamespace {
					sort.Slice(nsItems, func(i, j int) bool { return nsItems[i].Label < nsItems[j].Label })
					// A known namespace must return only its own members even
					// when the prefix matches none of them. Falling through
					// used to dump every symbol in the program.
					if nsItems == nil {
						nsItems = []protocol.CompletionItem{}
					}
					return reply(ctx, protocol.CompletionList{IsIncomplete: false, Items: nsItems}, nil)
				}
			}
		}
	}

	// Dot completion: resolve the full receiver expression, not just the
	// identifier immediately before the dot. `fr.phys.` and `a.models[i].`
	// used to look up "phys"/"i" as variables and return nothing.
	isDotCompletion := false
	dotPos := -1
	if params.Position.Character > 0 {
		checkPos := int(params.Position.Character) - len(prefix) - 1
		if checkPos >= 0 && checkPos < len(currentLine) && currentLine[checkPos] == '.' {
			isDotCompletion = true
			dotPos = checkPos
		}
	}

	if isDotCompletion {
		line0 := int(params.Position.Line)
		recvExpr, _ := receiverExprBefore(currentLine, dotPos)
		resolver := doc.memberResolverSnapshot()

		objectType := resolver.resolve(recvExpr, line0, int(params.Position.Character))
		if objectType == "" && recvExpr != "" {
			objectType = inferTypeFromExpression(doc, recvExpr, line0)
		}

		if objectType == "" {
			// Unknown receiver: return an empty list instead of dumping every
			// keyword, C symbol and local into the popup. A wrong-looking
			// list is worse than no list; the user can still type the name.
			return reply(ctx, protocol.CompletionList{IsIncomplete: false, Items: []protocol.CompletionItem{}}, nil)
		}

		key := normalizeTypeKey(objectType)

		// Enum member access.
		if enum, ok := resolver.enums[key]; ok {
			for memberName, field := range enum.Fields {
				if prefix != "" && !strings.HasPrefix(memberName, prefix) {
					continue
				}
				items = append(items, protocol.CompletionItem{
					Label:  memberName,
					Kind:   protocol.CompletionItemKindEnumMember,
					Detail: fmt.Sprintf("%s (%s)", enum.Name, field.Type),
				})
			}
			return reply(ctx, protocol.CompletionList{IsIncomplete: false, Items: items}, nil)
		}

		// Is the receiver a type name (Assets.) or a value (a.)? Associated
		// functions and static/nested members only make sense on a type.
		// Only a bare identifier can name a type; `fr.phys` resolves to a
		// struct type but is a value expression, not a type receiver.
		isTypeReceiver := false
		if isSimpleIdentText(recvExpr) {
			if sym := resolver.lookupSymbolAt(recvExpr, line0, int(params.Position.Character)); sym != nil {
				isTypeReceiver = sym.Kind == SymbolKindStruct
			} else if _, ok := resolver.structs[key]; ok {
				isTypeReceiver = true
			}
		}

		if isTypeReceiver {
			// Associated functions (@ Type.name) complete on the type.
			items = addUserMethods(items, doc, objectType, prefix, true)
			items = addTypeMemberCompletions(items, resolver, objectType, prefix)
			return reply(ctx, protocol.CompletionList{IsIncomplete: false, Items: items}, nil)
		}

		// Built-in container/string methods first, so the most common methods
		// appear at the top of the list, then user methods and struct fields.
		switch builtinCategory(objectType) {
		case "string":
			items = addStringMethods(items, prefix)
		case "array":
			items = addArrayMethods(items, prefix)
		case "dict":
			items = addDictMethods(items, prefix)
		}

		items = addUserMethods(items, doc, objectType, prefix, false)

		present := map[string]bool{}
		for _, it := range items {
			present[it.Label] = true
		}
		for _, f := range resolver.fieldsOf(objectType, false) {
			if prefix != "" && !strings.HasPrefix(f.Name, prefix) {
				continue
			}
			if present[f.Name] {
				continue
			}
			present[f.Name] = true
			items = append(items, protocol.CompletionItem{
				Label:  f.Name,
				Kind:   protocol.CompletionItemKindField,
				Detail: f.Type,
			})
		}

		return reply(ctx, protocol.CompletionList{IsIncomplete: false, Items: items}, nil)
	}

	// Add keyword completions (only if not dot completion)
	keywords := []string{
		"if", "guard", "else", "elif", "then",
		"loop", "in", "to", "do",
		"func", "return",
		"switch", "on",
		"#if",
		"import", "program",
		"ahoy",
		"is", "not", "and", "or",
		"break", "skip",
		"true", "false",
		"enum", "sum", "struct", "type", "reflect",
		"int", "float", "string", "bool", "dict", "vector2", "color",
		"f32", "buffer", "buffer_int", "grow", "to_bytes", "from_bytes", "from_bytes_int", "from_bytes_ok",
		"sin", "cos", "tan", "asin", "acos", "atan", "atan2", "fmod", "ln", "exp", "time_now",
		"i8", "u8", "i16", "u16", "i32", "u32", "i64", "u64",
	}

	// Add keyword completions (only if not dot completion)
	for _, kw := range keywords {
		if prefix == "" || strings.HasPrefix(kw, prefix) {
			items = append(items, protocol.CompletionItem{
				Label:  kw,
				Kind:   protocol.CompletionItemKindKeyword,
				Detail: "keyword",
			})
		}
	}

	// Add function completions from symbol table
	// Use PackageSymbols if available (for multi-file packages), otherwise use regular SymbolTable
	var symbolTable *SymbolTable
	if doc.PackageSymbols != nil {
		symbolTable = doc.PackageSymbols
	} else if doc.SymbolTable != nil {
		symbolTable = doc.SymbolTable
	} else if doc.AST != nil {
		symbolTable = BuildSymbolTable(doc.AST)
		defer symbolTable.Clear()
	}

	if symbolTable != nil {
		// Add user-defined functions
		for _, sym := range symbolTable.GlobalScope.Symbols {
			if sym.Kind == SymbolKindFunction {
				if prefix == "" || strings.HasPrefix(sym.Name, prefix) {
					// Build function signature: name(param:type, ...) -> returnType
					params := []string{}
					for _, param := range sym.Parameters {
						paramStr := param.Name
						if param.Type != "" && param.Type != "generic" && param.Type != "any" {
							paramStr += ":" + param.Type
						}
						params = append(params, paramStr)
					}

					detail := sym.Name + "(" + strings.Join(params, ", ") + ")"
					if sym.Type != "" && sym.Type != "void" {
						detail += " -> " + sym.Type
					}

					items = append(items, protocol.CompletionItem{
						Label:  sym.Name,
						Kind:   protocol.CompletionItemKindFunction,
						Detail: detail,
					})
				}
			}
		}

		// Add built-in functions
		builtinFuncs := map[string]string{
			"read_json":           "(filename:string) -> (AhoyJSON*, error:string)",
			"write_json":          "(filename:string, json:AhoyJSON*) -> error:string",
			"ahoy_json_string":    "(json:AhoyJSON*) -> string",
			"ahoy_json_int":       "(json:AhoyJSON*) -> int",
			"ahoy_json_number":    "(json:AhoyJSON*) -> float",
			"ahoy_json_bool":      "(json:AhoyJSON*) -> bool",
			"ahoy_json_get":       "(json:AhoyJSON*, key:string) -> AhoyJSON*",
			"ahoy_json_get_index": "(json:AhoyJSON*, index:int) -> AhoyJSON*",
			"print":               "(value) -> void",
			"log":                 "(message, file_path:string) -> void",
			"panic":               "(error) -> void",
			"sprintf":             "(format:string, ...) -> string",
			"path_join":           "(a:string, b:string) -> string",
			"path_parent":         "(path:string) -> string",
			"path_name":           "(path:string) -> string",
			"path_ends_with":      "(path:string, suffix:string) -> bool",
			"fs_exists":           "(path:string) -> bool",
			"fs_is_dir":           "(path:string) -> bool",
			"fs_mkdir":            "(path:string) -> bool",
			"fs_mkdirp":           "(path:string) -> bool",
			"fs_write":            "(path:string, text:string) -> bool",
			"fs_remove":           "(path:string) -> bool",
			"fs_copy":             "(src:string, dst:string) -> bool",
			"fs_rename":           "(from:string, to:string) -> bool",
			"fs_list":             "(dir:string) -> array[string]",
			"fs_mtime":            "(path:string) -> int",
			"fs_read_text":        "(path:string) -> string",
			"fs_read_bytes":       "(path:string) -> array[int]",
			"fs_write_bytes":      "(path:string, bytes:array[int]) -> bool",
			"exec_capture":        "(cmd:string) -> string",
			"shell_quote":         "(text:string) -> string",
			"clipboard_set":       "(text:string) -> void",
			"env_get":             "(name:string) -> string",
			"sb_new":              "() -> int",
			"sb_add":              "(h:int, text:string) -> void",
			"sb_add_int":          "(h:int, value:int) -> void",
			"sb_add_float":        "(h:int, value:float) -> void",
			"sb_text":             "(h:int) -> string",
			"sb_length":           "(h:int) -> int",
			"sb_clear":            "(h:int) -> void",
			"sb_free":             "(h:int) -> void",
			"sb_save":             "(h:int, path:string) -> bool",
			"ptr_u8_at":           "(p:any, i:int) -> int",
			"ptr_set_u8":          "(p:any, i:int, v:int) -> void",
			"ptr_i32_at":          "(p:any, i:int) -> int",
			"ptr_set_i32":         "(p:any, i:int, v:int) -> void",
			"ptr_f32_at":          "(p:any, i:int) -> float",
			"ptr_set_f32":         "(p:any, i:int, v:float) -> void",
			"ptr_str_at":          "(p:any, i:int) -> string",
			"clock_string":        "() -> string",
			"clock_ms":            "() -> float",
			"cwd":                 "() -> string",
			"exe_dir":             "() -> string",
			"spawn_detached":      "(cmd:string) -> int",
			"pid_alive":           "(pid:int) -> bool",
			"proc_kill":           "(pid:int) -> bool",
			"open_folder":         "(path:string) -> bool",
			"open_file":           "(path:string) -> (array[string], error)",
		}
		for funcName, signature := range builtinFuncs {
			if prefix == "" || strings.HasPrefix(funcName, prefix) {
				items = append(items, protocol.CompletionItem{
					Label:  funcName,
					Kind:   protocol.CompletionItemKindFunction,
					Detail: signature,
				})
			}
		}

		// Add variables in scope (including local variables). Position-aware
		// scoping only makes sense in the current file: the merged package
		// table contains scopes from other files with overlapping line
		// numbers, which used to surface another function's locals here.
		visibleTable := doc.SymbolTable
		if visibleTable == nil {
			visibleTable = symbolTable
		}
		visibleSymbols := visibleTable.GetVisibleSymbols(int(params.Position.Line) + 1)
		// Program-wide declarations still belong in the list even though
		// their scopes are not used for position lookups.
		if doc.PackageSymbols != nil && doc.PackageSymbols.GlobalScope != nil {
			for name, sym := range doc.PackageSymbols.GlobalScope.Symbols {
				if sym == nil || sym.Kind == SymbolKindVariable || sym.Kind == SymbolKindParameter {
					continue
				}
				if _, exists := visibleSymbols[name]; !exists {
					visibleSymbols[name] = sym
				}
			}
		}
		debugf("Completion: Found %d visible symbols at line %d, prefix='%s'", len(visibleSymbols), int(params.Position.Line)+1, prefix)
		for _, sym := range visibleSymbols {
			if sym.Kind == SymbolKindVariable {
				if prefix == "" || strings.HasPrefix(sym.Name, prefix) {
					debugf("Completion: Adding variable '%s' (type: %s)", sym.Name, sym.Type)
					items = append(items, protocol.CompletionItem{
						Label:  sym.Name,
						Kind:   protocol.CompletionItemKindVariable,
						Detail: sym.Type,
					})
				}
			}
		}

		// Add constants in scope
		for _, sym := range visibleSymbols {
			if sym.Kind == SymbolKindConstant {
				if prefix == "" || strings.HasPrefix(sym.Name, prefix) {
					items = append(items, protocol.CompletionItem{
						Label:  sym.Name,
						Kind:   protocol.CompletionItemKindConstant,
						Detail: sym.Type,
					})
				}
			}
		}

		// Add enum values
		for _, sym := range visibleSymbols {
			if sym.Kind == SymbolKindEnumValue {
				if prefix == "" || strings.HasPrefix(sym.Name, prefix) {
					items = append(items, protocol.CompletionItem{
						Label:  sym.Name,
						Kind:   protocol.CompletionItemKindEnumMember,
						Detail: sym.Type, // enum type name
					})
				}
			}
		}

		// Add type aliases
		for _, sym := range symbolTable.GlobalScope.Symbols {
			if sym.Kind == SymbolKindAlias {
				if prefix == "" || strings.HasPrefix(sym.Name, prefix) {
					items = append(items, protocol.CompletionItem{
						Label:  sym.Name,
						Kind:   protocol.CompletionItemKindClass,
						Detail: fmt.Sprintf("alias -> %s", sym.Type),
					})
				}
			}
		}

	}

	// Add C header functions and enums
	if doc.CHeaderGlobal != nil {
		// Add global C functions (snake_case names)
		for funcName, cFunc := range doc.CHeaderGlobal.Functions {
			if len(items) >= maxCompletionItems {
				completionTruncated = true
				break
			}

			snakeName := ahoy.PascalToSnake(funcName)
			if prefix == "" || strings.HasPrefix(snakeName, prefix) {
				// Build parameter list
				paramList := ""
				for i, param := range cFunc.Parameters {
					if i > 0 {
						paramList += ", "
					}
					if param.Name != "" {
						paramList += param.Name
					} else {
						paramList += param.Type
					}
				}

				items = append(items, protocol.CompletionItem{
					Label:  snakeName,
					Kind:   protocol.CompletionItemKindFunction,
					Detail: fmt.Sprintf("%s -> %s", paramList, cFunc.ReturnType),
				})
			}
		}

		// Add global C enum VALUES (not enum names)
		debugf("Completion: Checking C enum values, have %d enums, prefix='%s'", len(doc.CHeaderGlobal.Enums), prefix)
		for enumName, enum := range doc.CHeaderGlobal.Enums {
			if len(items) >= maxCompletionItems {
				completionTruncated = true
				break
			}

			debugf("Completion: Processing enum %s with %d values", enumName, len(enum.Values))
			for valueName, value := range enum.Values {
				if len(items) >= maxCompletionItems {
					completionTruncated = true
					break
				}

				if prefix == "" || strings.HasPrefix(valueName, prefix) {
					debugf("Completion: Adding enum value %s = %d", valueName, value)
					items = append(items, protocol.CompletionItem{
						Label:  valueName,
						Kind:   protocol.CompletionItemKindEnumMember,
						Detail: fmt.Sprintf("C enum value = %d", value),
					})
				}
			}
		}

		// Add global C defines
		for defineName := range doc.CHeaderGlobal.Defines {
			if len(items) >= maxCompletionItems {
				completionTruncated = true
				break
			}

			if prefix == "" || strings.HasPrefix(defineName, prefix) {
				items = append(items, protocol.CompletionItem{
					Label:  defineName,
					Kind:   protocol.CompletionItemKindConstant,
					Detail: "C define",
				})
			}
		}

		// Add global C structs (keep exact C name, case-insensitive matching)
		for structName := range doc.CHeaderGlobal.Structs {
			if len(items) >= maxCompletionItems {
				completionTruncated = true
				break
			}

			if prefix == "" || strings.HasPrefix(strings.ToLower(structName), strings.ToLower(prefix)) {
				items = append(items, protocol.CompletionItem{
					Label:  structName,
					Kind:   protocol.CompletionItemKindStruct,
					Detail: fmt.Sprintf("C struct %s", structName),
				})
			}
		}
	}

	// Add user-defined structs (case-insensitive matching)
	// Use PackageSymbols if available (includes all files in package), otherwise use SymbolTable
	var structSymbolTable *SymbolTable
	if doc.PackageSymbols != nil {
		structSymbolTable = doc.PackageSymbols
	} else {
		structSymbolTable = doc.SymbolTable
	}

	if structSymbolTable != nil && structSymbolTable.GlobalScope != nil {
		for name, sym := range structSymbolTable.GlobalScope.Symbols {
			if len(items) >= maxCompletionItems {
				completionTruncated = true
				break
			}

			if sym.Kind == SymbolKindStruct {
				if prefix == "" || strings.HasPrefix(strings.ToLower(name), strings.ToLower(prefix)) {
					items = append(items, protocol.CompletionItem{
						Label:  name,
						Kind:   protocol.CompletionItemKindStruct,
						Detail: fmt.Sprintf("struct %s", name),
					})
				}
			}
		}
	}

	// Spell out the replacement range. Without an explicit TextEdit some
	// clients replace more than the typed prefix (e.g. the preceding dot),
	// which produced "s..camel_case" style inserts in Zed.
	if prefix != "" && params.Position.Character >= uint32(len(prefix)) {
		startByte := int(params.Position.Character) - len(prefix)
		start := protocol.Position{Line: params.Position.Line, Character: uint32(byteOffsetToLSPCharacter(currentLine, startByte, doc.PositionEncoding))}
		end := protocol.Position{Line: params.Position.Line, Character: uint32(byteOffsetToLSPCharacter(currentLine, int(params.Position.Character), doc.PositionEncoding))}
		textEditRange := protocol.Range{Start: start, End: end}
		for i := range items {
			if items[i].TextEdit == nil {
				items[i].TextEdit = &protocol.TextEdit{Range: textEditRange, NewText: items[i].InsertText}
				if items[i].InsertText == "" {
					items[i].TextEdit.NewText = items[i].Label
				}
			}
		}
	}

	items, incomplete := finalizeCompletionItems(items)
	incomplete = incomplete || completionTruncated
	result := protocol.CompletionList{
		IsIncomplete: incomplete,
		Items:        items,
	}

	return reply(ctx, result, nil)
}

const maxCompletionItems = 300

func finalizeCompletionItems(items []protocol.CompletionItem) ([]protocol.CompletionItem, bool) {
	seen := make(map[string]bool, len(items))
	unique := make([]protocol.CompletionItem, 0, len(items))
	for _, item := range items {
		if seen[item.Label] {
			continue
		}
		seen[item.Label] = true
		unique = append(unique, item)
	}
	priority := func(kind protocol.CompletionItemKind) int {
		switch kind {
		case protocol.CompletionItemKindVariable, protocol.CompletionItemKindField, protocol.CompletionItemKindConstant:
			return 0
		case protocol.CompletionItemKindFunction, protocol.CompletionItemKindMethod:
			return 1
		case protocol.CompletionItemKindStruct, protocol.CompletionItemKindClass, protocol.CompletionItemKindEnumMember:
			return 2
		default:
			return 3
		}
	}
	sort.Slice(unique, func(i, j int) bool {
		pi, pj := priority(unique[i].Kind), priority(unique[j].Kind)
		if pi != pj {
			return pi < pj
		}
		return unique[i].Label < unique[j].Label
	})
	incomplete := len(unique) > maxCompletionItems
	if incomplete {
		unique = unique[:maxCompletionItems]
	}
	return unique, incomplete
}

func isIdentifierChar(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
}

// callParams turns a pipe skeleton (|a, b|, ||) into the call form the
// language actually uses: (a, b) / (). Completions used to insert the old
// pipe form, which the editor then showed as `camel_case||`.
func callParams(p string) string {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "|") && strings.HasSuffix(p, "|") && len(p) >= 2 {
		p = strings.TrimSpace(p[1 : len(p)-1])
	}
	if p == "" {
		return "()"
	}
	return "(" + p + ")"
}

// callArgsFromStdlibParams turns "x:float, y:int" into "(x, y)".
func callArgsFromStdlibParams(params string) string {
	params = strings.TrimSpace(params)
	if params == "" {
		return "()"
	}
	var names []string
	for _, p := range strings.Split(params, ",") {
		p = strings.TrimSpace(p)
		if i := strings.Index(p, ":"); i >= 0 {
			p = strings.TrimSpace(p[:i])
		}
		if p != "" {
			names = append(names, p)
		}
	}
	if len(names) == 0 {
		return "()"
	}
	return "(" + strings.Join(names, ", ") + ")"
}

// Helper function to add string methods to completion items
func addStringMethods(items []protocol.CompletionItem, prefix string) []protocol.CompletionItem {
	stringMethods := []struct {
		label       string
		detail      string
		description string
		params      string
	}{
		{"length", "Get string length", "Returns the number of characters in the string", "||"},
		{"upper", "Convert to uppercase", "Returns the string in uppercase", "||"},
		{"lower", "Convert to lowercase", "Returns the string in lowercase", "||"},
		{"replace", "Replace substring", "Replaces occurrences of a substring with another", "|old, new|"},
		{"contains", "Check if contains substring", "Returns true if the string contains the substring", "|substring|"},
		{"contains_ci", "Check if contains substring (case-insensitive)", "Returns true if the string contains the substring, ignoring case", "|substring|"},
		{"camel_case", "Convert to camelCase", "Converts the string to camelCase", "||"},
		{"snake_case", "Convert to snake_case", "Converts the string to snake_case", "||"},
		{"pascal_case", "Convert to PascalCase", "Converts the string to PascalCase", "||"},
		{"kebab_case", "Convert to kebab-case", "Converts the string to kebab-case", "||"},
		{"match", "Match regex pattern", "Tests if the string matches a regular expression", "|pattern|"},
		{"split", "Split string", "Splits the string by a delimiter", "|delimiter|"},
		{"count", "Count occurrences", "Counts occurrences of a character or substring", "|substring|"},
		{"lpad", "Left pad string", "Pads the string on the left to a specified length", "|length, char|"},
		{"rpad", "Right pad string", "Pads the string on the right to a specified length", "|length, char|"},
		{"pad", "Pad string both sides", "Pads the string on both sides to a specified length", "|length, char|"},
		{"strip", "Trim whitespace", "Removes leading and trailing whitespace", "||"},
		{"get_file", "Get filename from path", "Extracts the filename from a file path", "||"},
	}

	for _, method := range stringMethods {
		if prefix == "" || strings.HasPrefix(method.label, prefix) {
			items = append(items, protocol.CompletionItem{
				Label:         method.label,
				Kind:          protocol.CompletionItemKindMethod,
				Detail:        method.detail,
				Documentation: method.description,
				InsertText:    method.label + callParams(method.params),
			})
		}
	}
	return items
}

// Helper function to add array methods to completion items
func addArrayMethods(items []protocol.CompletionItem, prefix string) []protocol.CompletionItem {
	arrayMethods := []struct {
		label       string
		detail      string
		description string
		params      string
	}{
		{"length", "Get array length", "Returns the number of elements in the array", "||"},
		{"push", "Add element", "Adds an element to the end of the array", "|element|"},
		{"pop", "Remove last element", "Removes and returns the last element", "||"},
		{"sort", "Sort array", "Sorts the array in place", "||"},
		{"reverse", "Reverse array", "Reverses the array in place", "||"},
		{"shuffle", "Shuffle array", "Randomly shuffles the array in place", "||"},
		{"index_of", "Index of element", "Returns index of element or -1", "|element|"},
		{"reduce", "Reduce array", "Folds elements with a function value", "|fn, init|"},
		{"insert", "Insert element", "Inserts an element at an index", "|index, element|"},
		{"append", "Append element", "Appends an element (push alias)", "|element|"},
		{"erase", "Erase element", "Removes the element at an index", "|index|"},
		{"pick", "Pick random element", "Returns a random element from the array", "||"},
		{"contains", "Check if contains", "Returns true if array contains element", "|element|"},
		{"has", "Check if has element", "Returns true if array has the element", "|element|"},
		{"total", "Sum elements", "Returns the sum of all numeric elements", "||"},
		{"find", "Find element", "Returns index of element or -1", "|element|"},
		{"filter", "Filter array", "Returns new array with elements matching condition", "|condition|"},
		{"map", "Map array", "Returns new array with transformed elements", "|transform|"},
		{"join", "Join to string", "Joins array elements into a string", "|separator|"},
		{"slice", "Get subarray", "Returns a portion of the array", "|start, end|"},
		{"fill", "Fill array", "Creates array filled with value. Example: [].fill|-1, 4|", "|value, count|"},
	}

	for _, method := range arrayMethods {
		if prefix == "" || strings.HasPrefix(method.label, prefix) {
			items = append(items, protocol.CompletionItem{
				Label:         method.label,
				Kind:          protocol.CompletionItemKindMethod,
				Detail:        method.detail,
				Documentation: method.description,
				InsertText:    method.label + callParams(method.params),
			})
		}
	}
	return items
}

// Helper function to add dict methods to completion items
func addDictMethods(items []protocol.CompletionItem, prefix string) []protocol.CompletionItem {
	dictMethods := []struct {
		label       string
		detail      string
		description string
		params      string
	}{
		{"size", "Get dictionary size", "Returns the number of key-value pairs in the dictionary", "||"},
		{"clear", "Clear all entries", "Removes all entries from the dictionary", "||"},
		{"has", "Check if key exists", "Returns true if the key exists in the dictionary", "|key|"},
		{"has_all", "Check if all keys exist", "Returns true if all keys in the array exist", "|keys_array|"},
		{"get", "Get value or default", "Returns the value for a key, or the fallback when absent", "|key, default|"},
		{"keys", "Get all keys", "Returns an array of all dictionary keys", "||"},
		{"values", "Get all values", "Returns an array of all dictionary values", "||"},
		{"remove", "Remove key", "Removes a key-value pair; returns true when present", "|key|"},
		{"delete", "Delete key", "Alias for remove(key)", "|key|"},
		{"sort_keys", "Sort by keys", "Returns array of keys sorted alphabetically", "||"},
		{"sort_values", "Sort by values", "Returns array of values sorted ascending", "||"},
		{"sort_keys_by_value", "Sort keys by values", "Returns array of keys ordered by their values ascending", "||"},
		{"sort", "Sort by keys (deprecated)", "Deprecated alias for sort_keys()", "||"},
		{"stable_sort", "Sort by keys (deprecated)", "Deprecated alias for sort_keys()", "||"},
		{"merge", "Merge dictionaries", "Merges another dictionary into this one", "|other_dict|"},
	}

	for _, method := range dictMethods {
		if prefix == "" || strings.HasPrefix(method.label, prefix) {
			items = append(items, protocol.CompletionItem{
				Label:         method.label,
				Kind:          protocol.CompletionItemKindMethod,
				Detail:        method.detail,
				Documentation: method.description,
				InsertText:    method.label + callParams(method.params),
			})
		}
	}
	return items
}

// addTypeMemberCompletions adds the members reachable from a type name:
// static fields (#name) and nested types. Instance fields are deliberately
// excluded here; they belong on values.
func addTypeMemberCompletions(items []protocol.CompletionItem, resolver *memberResolver, typeName, prefix string) []protocol.CompletionItem {
	present := map[string]bool{}
	for _, it := range items {
		present[it.Label] = true
	}
	for _, f := range resolver.fieldsOf(typeName, true) {
		if !f.IsStatic && !f.Nested {
			continue
		}
		label := f.Name
		detail := f.Type
		kind := protocol.CompletionItemKindField
		if f.IsStatic {
			label = "#" + f.Name
			detail = "static " + f.Type
		} else {
			kind = protocol.CompletionItemKindStruct
			detail = fmt.Sprintf("type %s.%s", typeName, f.Name)
		}
		if prefix != "" && !strings.HasPrefix(label, prefix) && !strings.HasPrefix(f.Name, prefix) {
			continue
		}
		if present[label] {
			continue
		}
		present[label] = true
		items = append(items, protocol.CompletionItem{
			Label:  label,
			Kind:   kind,
			Detail: detail,
		})
	}
	return items
}

// addUserMethods appends user-defined methods for recvType, collected from the
// current document and its package files. Labels already present are skipped,
// so an explicit user method replaces a same-named builtin in the list. When
// associatedOnly is set, only @ T.name functions are listed (for Type.
// completion); otherwise only receiver methods.
func addUserMethods(items []protocol.CompletionItem, doc *Document, recvType string, prefix string, associatedOnly bool) []protocol.CompletionItem {
	recvType = strings.TrimSpace(recvType)
	for strings.HasSuffix(recvType, "*") {
		recvType = strings.TrimSpace(strings.TrimSuffix(recvType, "*"))
	}
	recvType = ahoy.NormalizeReceiverType(recvType)
	if recvType == "" {
		return items
	}
	asts := []*ahoy.ASTNode{}
	if doc.AST != nil {
		asts = append(asts, doc.AST)
	}
	for _, pf := range doc.PackageFiles {
		if pf.AST != nil {
			asts = append(asts, pf.AST)
		}
	}
	if len(asts) == 0 {
		return items
	}
	present := map[string]bool{}
	for _, it := range items {
		present[it.Label] = true
	}
	for _, e := range ahoy.CollectMethods(asts...)[recvType] {
		if e == nil || e.Info == nil || e.Info.Associated != associatedOnly {
			continue
		}
		if prefix != "" && !strings.HasPrefix(e.Info.Name, prefix) {
			continue
		}
		if present[e.Info.Name] {
			continue
		}
		present[e.Info.Name] = true
		// Signature detail skips the receiver (parameter zero) for methods.
		params := []string{}
		if e.Sig != nil {
			for i, p := range e.Sig.Parameters {
				if i == 0 && !e.Info.Associated {
					continue
				}
				ps := p.Name
				if p.Type != "" && p.Type != "any" && p.Type != "generic" {
					ps += ":" + p.Type
				}
				params = append(params, ps)
			}
		}
		detail := e.Info.Name + "(" + strings.Join(params, ", ") + ")"
		if e.Sig != nil && len(e.Sig.ReturnTypes) > 0 && e.Sig.ReturnTypes[0] != "" && e.Sig.ReturnTypes[0] != "void" {
			detail += " -> " + e.Sig.ReturnTypes[0]
		}
		// InsertText carries the pipe skeleton in house style (|a, b|, ||).
		names := []string{}
		if e.Sig != nil {
			for i, p := range e.Sig.Parameters {
				if i == 0 && !e.Info.Associated {
					continue
				}
				names = append(names, p.Name)
			}
		}
		items = append(items, protocol.CompletionItem{
			Label:      e.Info.Name,
			Kind:       protocol.CompletionItemKindMethod,
			Detail:     recvType + "." + detail,
			InsertText: e.Info.Name + callParams("|"+strings.Join(names, ", ")+"|"),
		})
	}
	return items
}
