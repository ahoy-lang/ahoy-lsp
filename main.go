package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"ahoy"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

var (
	debugLog     *log.Logger
	debugEnabled bool
)

// lspVersion reports the running executable and its VCS revision. Comparing
// this with `ls -l ~/.local/bin/ahoy-lsp` makes a stale installed copy obvious.
func lspVersion() string {
	version := "dev"
	revision := ""
	modified := ""
	commitTime := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value
			case "vcs.time":
				commitTime = setting.Value
			}
		}
	}
	parts := []string{"ahoy-lsp " + version}
	if revision != "" {
		parts = append(parts, "revision "+revision)
	}
	if modified != "" {
		parts = append(parts, "modified "+modified)
	}
	if commitTime != "" {
		parts = append(parts, "commit "+commitTime)
	}
	exe, err := os.Executable()
	if err == nil {
		if resolved, resolveErr := filepath.EvalSymlinks(exe); resolveErr == nil {
			exe = resolved
		}
		parts = append(parts, "binary "+exe)
	}
	return strings.Join(parts, "\n  ")
}

func init() {
	// Debug logging is opt-in. The server logs per-symbol and per-lookup lines
	// while parsing a large file; writing them to stderr costs more than the
	// work being logged and floods the editor's LSP log. Set AHOY_LSP_DEBUG=1
	// (or any non-empty value other than 0/false) to enable it.
	out := io.Discard
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AHOY_LSP_DEBUG"))) {
	case "", "0", "false", "no", "off":
	default:
		out = os.Stderr
		debugEnabled = true
	}
	debugLog = log.New(out, "[ahoy-lsp] ", log.LstdFlags)
}

// strictLintRequested reports whether --strict/-strict was passed. Advisory
// lint warnings are opt-in for the compiler too; the LSP default stays quiet.
func strictLintRequested(args []string) bool {
	strict := false
	for _, arg := range args {
		switch arg {
		case "--strict", "-strict":
			strict = true
		case "--strict=false", "-strict=false", "--strict=0", "-strict=0":
			strict = false
		}
	}
	return strict
}

func main() {
	// Advisory compiler warnings are opt-in via --strict, matching
	// `ahoy -strict` / `ahoy check --strict`.
	ahoy.StrictLint = strictLintRequested(os.Args[1:])

	// MCP mode: expose check/format/doc/LSP query tools over stdio for
	// agents that cannot speak LSP directly.
	if len(os.Args) > 1 && os.Args[1] == "--mcp" {
		os.Exit(runMCP())
	}

	// Check for version mode. This is how to confirm that the command an
	// editor starts (usually ~/.local/bin/ahoy-lsp) is the freshly built one.
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println(lspVersion())
		return
	}

	// Check for CLI validate mode
	if len(os.Args) > 1 && os.Args[1] == "--validate" {
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "Usage: ahoy-lsp --validate <file.ahoy> [--json]")
			os.Exit(1)
		}
		jsonOut := false
		for _, arg := range os.Args[3:] {
			if arg == "--json" || arg == "-json" {
				jsonOut = true
			}
		}
		runValidate(os.Args[2], jsonOut)
		return
	}

	debugln("Starting Ahoy Language Server")

	// Use the runtime's normal GC policy. Forced GC and an artificially low
	// GOGC made allocation-heavy editor requests slower without bounding live
	// caches; cache sizes are controlled explicitly instead.
	ctx := context.Background()

	// Create stdio stream for communication with editor
	stream := jsonrpc2.NewStream(&stdrwc{})
	conn := jsonrpc2.NewConn(stream)

	// Create server
	server := NewServer(conn)
	debugln("Server created successfully")

	// Dispatch keeps the transport read loop responsive while bounded workers
	// handle expensive requests.
	conn.Go(ctx, server.Dispatch)
	debugln("Handler started, waiting for requests")

	select {
	case code := <-server.exitCh:
		_ = conn.Close()
		os.Exit(code)
	case <-conn.Done():
		debugln("Connection closed")
		if err := conn.Err(); err != nil {
			debugf("LSP connection error: %v", err)
			fmt.Fprintf(os.Stderr, "LSP connection error: %v\n", err)
			os.Exit(1)
		}
	}

	debugln("Shutting down cleanly")
}

// validateRange / validateDiagnostic mirror the `ahoy check --json` schema so
// scripts can consume `ahoy-lsp --validate --json` with the same parser.
type validatePos struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

type validateRange struct {
	Start validatePos `json:"start"`
	End   validatePos `json:"end"`
}

type validateFixEdit struct {
	Range validateRange `json:"range"`
	Text  string        `json:"text"`
}

type validateFix struct {
	Title string            `json:"title"`
	Edits []validateFixEdit `json:"edits"`
}

type validateDiagnostic struct {
	File     string        `json:"file"`
	Range    validateRange `json:"range"`
	Severity string        `json:"severity"`
	Code     string        `json:"code,omitempty"`
	Message  string        `json:"message"`
	Fix      *validateFix  `json:"fix,omitempty"`
}

type validateSummary struct {
	Files    int `json:"files"`
	Errors   int `json:"errors"`
	Warnings int `json:"warnings"`
}

type validateReport struct {
	Schema      int                  `json:"schema"`
	Command     string               `json:"command"`
	Summary     validateSummary      `json:"summary"`
	Diagnostics []validateDiagnostic `json:"diagnostics"`
}

func runValidate(filename string, jsonOut bool) {
	// Work with an absolute path: the compiler and import resolver both use
	// the file's directory as the base for relative imports.
	if abs, absErr := filepath.Abs(filename); absErr == nil {
		filename = abs
	}

	content, err := os.ReadFile(filename)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading file: %v\n", err)
		os.Exit(1)
	}

	docURI := uri.URI("file://" + filename)
	doc := newDocumentSnapshot(docURI, string(content), 0, 0)
	dummyServer := NewServer(nil)
	dummyServer.documents[docURI] = doc
	dummyServer.analyzeDocument(context.Background(), doc)

	// The editor path and --validate run exactly the same check set:
	// compiler diagnostics from ahoy/pkg plus a small set of editor hints.
	diags := collectDiagnostics(doc)
	errorCount, warnCount := 0, 0
	for _, d := range diags {
		if d.Severity == protocol.DiagnosticSeverityError {
			errorCount++
		} else if d.Severity == protocol.DiagnosticSeverityWarning {
			warnCount++
		}
	}

	if jsonOut {
		report := validateReport{Schema: 1, Command: "validate", Summary: validateSummary{Files: 1, Errors: errorCount, Warnings: warnCount}}
		report.Diagnostics = make([]validateDiagnostic, 0, len(diags))
		for _, d := range diags {
			sev := "error"
			if d.Severity == protocol.DiagnosticSeverityWarning {
				sev = "warning"
			} else if d.Severity != protocol.DiagnosticSeverityError {
				sev = "info"
			}
			code := ""
			if s, ok := d.Code.(string); ok {
				code = s
			}
			vd := validateDiagnostic{
				File:     filename,
				Severity: sev,
				Code:     code,
				Message:  d.Message,
				Range: validateRange{
					Start: validatePos{Line: int(d.Range.Start.Line) + 1, Column: int(d.Range.Start.Character) + 1},
					End:   validatePos{Line: int(d.Range.End.Line) + 1, Column: int(d.Range.End.Character) + 1},
				},
			}
			if fix, ok := d.Data.(*ahoy.DiagnosticFix); ok && fix != nil && len(fix.Edits) > 0 {
				vf := &validateFix{Title: fix.Title}
				for _, e := range fix.Edits {
					el := e.EndLine
					if el == 0 {
						el = e.Line
					}
					ec := e.EndColumn
					if ec == 0 {
						ec = e.Column
					}
					vf.Edits = append(vf.Edits, validateFixEdit{
						Range: validateRange{
							Start: validatePos{Line: e.Line, Column: e.Column},
							End:   validatePos{Line: el, Column: ec},
						},
						Text: e.Text,
					})
				}
				vd.Fix = vf
			}
			report.Diagnostics = append(report.Diagnostics, vd)
		}
		data, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(data))
		if errorCount > 0 || (ahoy.StrictLint && warnCount > 0) {
			os.Exit(1)
		}
		return
	}

	for _, d := range diags {
		sev := "error"
		if d.Severity == protocol.DiagnosticSeverityWarning {
			sev = "warning"
		} else if d.Severity != protocol.DiagnosticSeverityError {
			sev = "info"
		}
		code := ""
		if s, ok := d.Code.(string); ok && s != "" {
			code = " [" + s + "]"
		}
		fmt.Printf("%s:%d:%d: %s%s: %s\n", filename, d.Range.Start.Line+1, d.Range.Start.Character+1, sev, code, d.Message)
	}
	if errorCount > 0 || (ahoy.StrictLint && warnCount > 0) {
		fmt.Printf("Found %d error(s) and %d warning(s) in %s\n", errorCount, warnCount, filename)
		os.Exit(1)
	}
	if warnCount > 0 {
		fmt.Printf("✓ No errors found in %s (%d warning(s))\n", filename, warnCount)
		return
	}
	fmt.Printf("✓ No errors found in %s\n", filename)
}

func splitLines(content string) []string {
	return strings.Split(content, "\n")
}

// stdrwc implements io.ReadWriteCloser for stdio communication
type stdrwc struct{}

func (stdrwc) Read(p []byte) (int, error) {
	return os.Stdin.Read(p)
}

func (stdrwc) Write(p []byte) (int, error) {
	return os.Stdout.Write(p)
}

func (stdrwc) Close() error {
	if err := os.Stdin.Close(); err != nil {
		return err
	}
	return os.Stdout.Close()
}

// debugf/debugln keep disabled logging allocation-free. Passing a disabled
// log.Logger directly to Printf still formats every per-symbol message.
func debugf(format string, args ...interface{}) {
	if debugEnabled {
		debugLog.Printf(format, args...)
	}
}

func debugln(args ...interface{}) {
	if debugEnabled {
		debugLog.Println(args...)
	}
}
