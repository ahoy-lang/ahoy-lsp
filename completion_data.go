package main

import (
	"fmt"
	"strings"
	"sync"

	"ahoy"

	"go.lsp.dev/protocol"
)

// Completion request hot path: builtins, keywords, method tables and C header
// symbols are immutable. Build them once and copy matching items per request
// instead of rebuilding thousands of CompletionItem/Detail strings on every
// keystroke.
var completionPoolsOnce sync.Once
var completionKeywordPool []protocol.CompletionItem
var completionBuiltinPool []protocol.CompletionItem
var completionStringPool []protocol.CompletionItem
var completionArrayPool []protocol.CompletionItem
var completionDictPool []protocol.CompletionItem

var completionBuiltinSignatures = map[string]string{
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

func ensureCompletionPools() {
	completionPoolsOnce.Do(func() {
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
		completionKeywordPool = make([]protocol.CompletionItem, 0, len(keywords))
		for _, kw := range keywords {
			completionKeywordPool = append(completionKeywordPool, protocol.CompletionItem{
				Label: kw, Kind: protocol.CompletionItemKindKeyword, Detail: "keyword",
			})
		}
		completionBuiltinPool = make([]protocol.CompletionItem, 0, len(completionBuiltinSignatures))
		for name, sig := range completionBuiltinSignatures {
			completionBuiltinPool = append(completionBuiltinPool, protocol.CompletionItem{
				Label: name, Kind: protocol.CompletionItemKindFunction, Detail: sig,
			})
		}
		completionStringPool = addStringMethods(nil, "")
		completionArrayPool = addArrayMethods(nil, "")
		completionDictPool = addDictMethods(nil, "")
	})
}

func appendCompletionPool(out []protocol.CompletionItem, pool []protocol.CompletionItem, prefix string) []protocol.CompletionItem {
	ensureCompletionPools()
	for i := range pool {
		if prefix == "" || strings.HasPrefix(pool[i].Label, prefix) {
			out = append(out, pool[i])
		}
	}
	return out
}

func completionKeywords(prefix string, out []protocol.CompletionItem) []protocol.CompletionItem {
	ensureCompletionPools()
	return appendCompletionPool(out, completionKeywordPool, prefix)
}

func completionBuiltinFuncs(prefix string, out []protocol.CompletionItem) []protocol.CompletionItem {
	ensureCompletionPools()
	return appendCompletionPool(out, completionBuiltinPool, prefix)
}

func completionContainerMethods(category, prefix string, out []protocol.CompletionItem) []protocol.CompletionItem {
	ensureCompletionPools()
	switch category {
	case "string":
		return appendCompletionPool(out, completionStringPool, prefix)
	case "array":
		return appendCompletionPool(out, completionArrayPool, prefix)
	case "dict":
		return appendCompletionPool(out, completionDictPool, prefix)
	}
	return out
}

// C header completion items depend only on the immutable CHeaderInfo value.
// Cache the expanded items (raylib headers are thousands of functions) for a
// few recent headers.
var completionHeaderMu sync.Mutex
var completionHeaderCache = map[*ahoy.CHeaderInfo][]protocol.CompletionItem{}

func headerGlobalCompletionPool(info *ahoy.CHeaderInfo) []protocol.CompletionItem {
	if info == nil {
		return nil
	}
	completionHeaderMu.Lock()
	if pool, ok := completionHeaderCache[info]; ok {
		completionHeaderMu.Unlock()
		return pool
	}
	completionHeaderMu.Unlock()
	pool := make([]protocol.CompletionItem, 0, len(info.Functions)+len(info.Enums)+len(info.Defines)+len(info.Structs))
	for funcName, cFunc := range info.Functions {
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
		pool = append(pool, protocol.CompletionItem{
			Label:  ahoy.PascalToSnake(funcName),
			Kind:   protocol.CompletionItemKindFunction,
			Detail: fmt.Sprintf("%s -> %s", paramList, cFunc.ReturnType),
		})
	}
	for _, enum := range info.Enums {
		for valueName, value := range enum.Values {
			pool = append(pool, protocol.CompletionItem{
				Label: valueName, Kind: protocol.CompletionItemKindEnumMember,
				Detail: fmt.Sprintf("C enum value = %d", value),
			})
		}
	}
	for defineName := range info.Defines {
		pool = append(pool, protocol.CompletionItem{
			Label: defineName, Kind: protocol.CompletionItemKindConstant, Detail: "C define",
		})
	}
	for structName := range info.Structs {
		pool = append(pool, protocol.CompletionItem{
			Label: structName, Kind: protocol.CompletionItemKindStruct,
			Detail: fmt.Sprintf("C struct %s", structName),
		})
	}
	completionHeaderMu.Lock()
	if len(completionHeaderCache) >= 8 {
		for k := range completionHeaderCache {
			delete(completionHeaderCache, k)
			break
		}
	}
	completionHeaderCache[info] = pool
	completionHeaderMu.Unlock()
	return pool
}

func appendHeaderCompletions(out []protocol.CompletionItem, prefix string, pool []protocol.CompletionItem) []protocol.CompletionItem {
	lowerPrefix := strings.ToLower(prefix)
	for i := range pool {
		if len(out) >= maxCompletionItems {
			break
		}
		item := pool[i]
		if prefix != "" {
			matched := strings.HasPrefix(item.Label, prefix)
			if !matched && item.Kind == protocol.CompletionItemKindStruct {
				matched = strings.HasPrefix(strings.ToLower(item.Label), lowerPrefix)
			}
			if !matched {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

func init() { ensureCompletionPools() }
