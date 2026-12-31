package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// runMCP serves the Model Context Protocol over stdio (newline-delimited
// JSON-RPC 2.0). It exposes the compiler checks, formatter, docs and the
// language server's hover/definition/references/rename engines as MCP tools,
// so agents that cannot consume LSP directly get the same answers.
func runMCP() int {
	reader := bufio.NewReaderSize(os.Stdin, 1<<20)
	enc := json.NewEncoder(os.Stdout)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			line = []byte(strings.TrimSpace(string(line)))
			if len(line) > 0 {
				if resp := handleMCPMessage(line); resp != nil {
					_ = enc.Encode(resp)
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return 0
			}
			return 1
		}
	}
}

type mcpEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func mcpReply(id json.RawMessage, result interface{}) map[string]interface{} {
	return map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result}
}

func mcpError(id json.RawMessage, code int, message string) map[string]interface{} {
	return map[string]interface{}{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]interface{}{"code": code, "message": message},
	}
}

func handleMCPMessage(raw []byte) map[string]interface{} {
	var msg mcpEnvelope
	if err := json.Unmarshal(raw, &msg); err != nil {
		return mcpError(nil, -32700, "parse error: "+err.Error())
	}
	isNotification := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		protoVersion := "2024-11-05"
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		if params.ProtocolVersion != "" {
			protoVersion = params.ProtocolVersion
		}
		return mcpReply(msg.ID, map[string]interface{}{
			"protocolVersion": protoVersion,
			"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
			"serverInfo":      map[string]interface{}{"name": "ahoy-lsp", "version": "0.3.0"},
		})
	case "notifications/initialized", "notifications/cancelled":
		return nil
	case "ping":
		if isNotification {
			return nil
		}
		return mcpReply(msg.ID, map[string]interface{}{})
	case "tools/list":
		return mcpReply(msg.ID, map[string]interface{}{"tools": mcpTools()})
	case "tools/call":
		if isNotification {
			return nil
		}
		var params struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return mcpError(msg.ID, -32602, "invalid params: "+err.Error())
		}
		text, isError := runMCPTool(params.Name, params.Arguments)
		return mcpReply(msg.ID, map[string]interface{}{
			"content": []map[string]interface{}{{"type": "text", "text": text}},
			"isError": isError,
		})
	}
	if isNotification {
		return nil
	}
	return mcpError(msg.ID, -32601, "method not found: "+msg.Method)
}

func mcpTool(name, description string, props map[string]interface{}, required []string) map[string]interface{} {
	schema := map[string]interface{}{
		"type":       "object",
		"properties": props,
		"required":   required,
	}
	return map[string]interface{}{
		"name": name, "description": description, "inputSchema": schema,
	}
}

func mcpTools() []map[string]interface{} {
	str := map[string]interface{}{"type": "string"}
	intProp := map[string]interface{}{"type": "integer"}
	return []map[string]interface{}{
		mcpTool("ahoy_check", "Lint Ahoy source (compiler + editor checks). Returns JSON diagnostics with range, code, message and fix.",
			map[string]interface{}{
				"file": map[string]interface{}{"type": "string", "description": "path to a .ahoy file (entry file)"},
				"code": map[string]interface{}{"type": "string", "description": "Ahoy source text (alternative to file)"},
			}, nil),
		mcpTool("ahoy_format", "Format Ahoy source with the canonical formatter.",
			map[string]interface{}{
				"file": map[string]interface{}{"type": "string", "description": "path to format"},
				"code": map[string]interface{}{"type": "string", "description": "source text to format"},
			}, nil),
		mcpTool("ahoy_doc", "Look up an Ahoy stdlib or program symbol: signature, parameters, returns, doc comment.",
			map[string]interface{}{
				"query": map[string]interface{}{"type": "string", "description": "symbol or method, e.g. print, string.split, Node"},
				"file":  map[string]interface{}{"type": "string", "description": "optional program file to include project symbols"},
			}, []string{"query"}),
		mcpTool("ahoy_test", "Run ahoy test (repo/project test files *_test.ahoy) and return JSON results.",
			map[string]interface{}{
				"paths": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
				"dir":   map[string]interface{}{"type": "string", "description": "working directory (default current)"},
			}, nil),
		mcpTool("ahoy_hover", "Type/signature info at a source position. line and character are 1-based.",
			map[string]interface{}{"file": str, "line": intProp, "character": intProp}, []string{"file", "line", "character"}),
		mcpTool("ahoy_definition", "Go to definition at a source position. line and character are 1-based.",
			map[string]interface{}{"file": str, "line": intProp, "character": intProp}, []string{"file", "line", "character"}),
		mcpTool("ahoy_references", "Find references at a source position. line and character are 1-based.",
			map[string]interface{}{"file": str, "line": intProp, "character": intProp}, []string{"file", "line", "character"}),
		mcpTool("ahoy_rename", "Compute rename edits at a source position. line and character are 1-based.",
			map[string]interface{}{"file": str, "line": intProp, "character": intProp, "new_name": str}, []string{"file", "line", "character", "new_name"}),
	}
}

func argString(args map[string]interface{}, key string) string {
	if v, ok := args[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func argInt(args map[string]interface{}, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		var n int
		_, _ = fmt.Sscanf(v, "%d", &n)
		return n
	}
	return 0
}

func mcpAnalyze(path string, source string) *Document {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	u := uri.URI("file://" + path)
	doc := newDocumentSnapshot(u, source, 0, 0)
	doc.PositionEncoding = "utf-8"
	doc.WorkspaceRoot = filepath.Dir(path)
	srv := NewServer(nil)
	srv.documents[u] = doc
	srv.analyzeDocument(context.Background(), doc)
	return doc
}

func mcpDiagnosticsReport(filename string, diags []protocol.Diagnostic) (string, bool) {
	out := validateReport{Schema: 1, Command: "check", Summary: validateSummary{Files: 1}}
	out.Diagnostics = make([]validateDiagnostic, 0, len(diags))
	for _, d := range diags {
		sev := "error"
		if d.Severity == protocol.DiagnosticSeverityWarning {
			sev = "warning"
			out.Summary.Warnings++
		} else if d.Severity != protocol.DiagnosticSeverityError {
			sev = "info"
		} else {
			out.Summary.Errors++
		}
		code := ""
		if s, ok := d.Code.(string); ok {
			code = s
		}
		vd := validateDiagnostic{
			File: filename, Severity: sev, Code: code, Message: d.Message,
			Range: validateRange{
				Start: validatePos{Line: int(d.Range.Start.Line) + 1, Column: int(d.Range.Start.Character) + 1},
				End:   validatePos{Line: int(d.Range.End.Line) + 1, Column: int(d.Range.End.Character) + 1},
			},
		}
		if fix, ok := d.Data.(*ahoy.DiagnosticFix); ok && fix != nil && len(fix.Edits) > 0 {
			vf := &validateFix{Title: fix.Title}
			for _, e := range fix.Edits {
				el, ec := e.EndLine, e.EndColumn
				if el == 0 {
					el = e.Line
				}
				if ec == 0 {
					ec = e.Column
				}
				vf.Edits = append(vf.Edits, validateFixEdit{
					Range: validateRange{Start: validatePos{Line: e.Line, Column: e.Column}, End: validatePos{Line: el, Column: ec}},
					Text:  e.Text,
				})
			}
			vd.Fix = vf
		}
		out.Diagnostics = append(out.Diagnostics, vd)
	}
	data, _ := json.MarshalIndent(out, "", "  ")
	return string(data), out.Summary.Errors > 0
}

func compilerBinaryPath() string {
	if p := os.Getenv("AHOY_BIN"); p != "" {
		return p
	}
	for _, name := range []string{"ahoy", "ahoy-bin"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		dir := filepath.Dir(exe)
		for _, rel := range []string{"../ahoy/ahoy-bin", "../ahoy/ahoy", "ahoy-bin", "ahoy"} {
			p := filepath.Join(dir, rel)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

func runMCPTool(name string, args map[string]interface{}) (string, bool) {
	switch name {
	case "ahoy_check":
		file := argString(args, "file")
		code := argString(args, "code")
		if code != "" {
			tmp, err := os.CreateTemp(".", ".ahoy-mcp-*.ahoy")
			if err != nil {
				return "cannot create temp file: " + err.Error(), true
			}
			path := tmp.Name()
			_, _ = tmp.WriteString(code)
			tmp.Close()
			defer os.Remove(path)
			doc := mcpAnalyze(path, code)
			text, isErr := mcpDiagnosticsReport("<stdin>", collectDiagnostics(doc))
			return text, isErr
		}
		if file == "" {
			return "ahoy_check needs either file or code", true
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err.Error(), true
		}
		doc := mcpAnalyze(file, string(data))
		return mcpDiagnosticsReport(file, collectDiagnostics(doc))

	case "ahoy_format":
		code := argString(args, "code")
		file := argString(args, "file")
		if code == "" && file != "" {
			data, err := os.ReadFile(file)
			if err != nil {
				return err.Error(), true
			}
			code = string(data)
		}
		if code == "" {
			return "ahoy_format needs code or file", true
		}
		return ahoy.FormatSource(code), false

	case "ahoy_doc":
		bin := compilerBinaryPath()
		if bin == "" {
			return "cannot find the ahoy compiler (set AHOY_BIN)", true
		}
		argv := []string{"doc", "--json"}
		if f := argString(args, "file"); f != "" {
			argv = append(argv, "--file", f)
		}
		if q := argString(args, "query"); q != "" {
			argv = append(argv, q)
		}
		cmd := exec.Command(bin, argv...)
		out, err := cmd.CombinedOutput()
		if err != nil && len(out) == 0 {
			return err.Error(), true
		}
		return string(out), false

	case "ahoy_test":
		bin := compilerBinaryPath()
		if bin == "" {
			return "cannot find the ahoy compiler (set AHOY_BIN)", true
		}
		argv := []string{"test", "-json"}
		if arr, ok := args["paths"].([]interface{}); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					argv = append(argv, s)
				}
			}
		}
		cmd := exec.Command(bin, argv...)
		if dir := argString(args, "dir"); dir != "" {
			cmd.Dir = dir
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return string(out) + "\n" + err.Error(), true
		}
		return string(out), false

	case "ahoy_hover", "ahoy_definition", "ahoy_references", "ahoy_rename":
		file := argString(args, "file")
		if file == "" {
			return name + " needs file", true
		}
		line := argInt(args, "line")
		character := argInt(args, "character")
		if line < 1 || character < 1 {
			return "line and character are 1-based and required", true
		}
		abs, err := filepath.Abs(file)
		if err != nil {
			return err.Error(), true
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return err.Error(), true
		}
		u := uri.URI("file://" + abs)
		doc := newDocumentSnapshot(u, string(data), 1, 1)
		doc.PositionEncoding = "utf-8"
		doc.WorkspaceRoot = filepath.Dir(abs)
		srv := NewServer(nil)
		srv.documents[u] = doc
		srv.analyzeDocument(context.Background(), doc)

		td := map[string]interface{}{"uri": string(u)}
		pos := map[string]interface{}{"line": line - 1, "character": character - 1}
		var method string
		params := map[string]interface{}{"textDocument": td, "position": pos}
		switch name {
		case "ahoy_hover":
			method = protocol.MethodTextDocumentHover
		case "ahoy_definition":
			method = protocol.MethodTextDocumentDefinition
		case "ahoy_references":
			method = protocol.MethodTextDocumentReferences
			params["context"] = map[string]interface{}{"includeDeclaration": true}
		case "ahoy_rename":
			method = protocol.MethodTextDocumentRename
			params["newName"] = argString(args, "new_name")
		}
		raw, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		var call jsonrpc2.Call
		if err := json.Unmarshal(raw, &call); err != nil {
			return err.Error(), true
		}
		var result interface{}
		var handlerErr error
		_ = srv.Handle(context.Background(), func(_ context.Context, r interface{}, e error) error {
			result, handlerErr = r, e
			return nil
		}, &call)
		if handlerErr != nil {
			return handlerErr.Error(), true
		}
		if result == nil {
			return "no result", false
		}
		out, _ := json.MarshalIndent(result, "", "  ")
		return string(out), false
	}
	return "unknown tool: " + name, true
}
