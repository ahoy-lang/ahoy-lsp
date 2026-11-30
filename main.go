package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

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

func main() {
	// Check for version mode. This is how to confirm that the command an
	// editor starts (usually ~/.local/bin/ahoy-lsp) is the freshly built one.
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Println(lspVersion())
		return
	}

	// Check for CLI validate mode
	if len(os.Args) > 1 && os.Args[1] == "--validate" {
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "Usage: ahoy-lsp --validate <file.ahoy>")
			os.Exit(1)
		}
		runValidate(os.Args[2])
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

func runValidate(filename string) {
	// Work with an absolute path: the compiler and import resolver both use
	// the file's directory as the base for relative imports.
	if abs, absErr := filepath.Abs(filename); absErr == nil {
		filename = abs
	}

	// Read file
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

	// Check syntax errors. Warnings print but do not fail validation: only
	// fatal diagnostics exit nonzero.
	fatals := 0
	for _, err := range doc.Errors {
		if !err.IsWarning() {
			fatals++
		}
	}
	if fatals > 0 {
		fmt.Printf("Found %d syntax error(s) in %s:\n", fatals, filename)
		for _, err := range doc.Errors {
			fmt.Printf("  Line %d, Column %d: %s\n", err.Line, err.Column, err.Message)
		}
		os.Exit(1)
	}

	// Show pkg warnings (dupe/move/try) even when no fatals: Zed shows these
	// via collectDiagnostics, the CLI shows them here.
	for _, e := range doc.Errors {
		if e.IsWarning() {
			fmt.Printf("  Line %d: warning: %s\n", e.Line, e.Message)
		}
	}

	if doc.AST == nil {
		fmt.Printf("✓ No errors found in %s\n", filename)
		return
	}

	// Run all diagnostic checks (same as publishDiagnostics)
	allDiagnostics := []protocol.Diagnostic{}

	// Check const reassignment
	constDiags := checkConstReassignment(doc)
	allDiagnostics = append(allDiagnostics, constDiags...)

	// Check const method calls
	constMethodDiags := checkConstMethodCalls(doc)
	allDiagnostics = append(allDiagnostics, constMethodDiags...)

	// Check invalid method calls
	invalidMethodDiags := checkInvalidMethodCalls(doc)
	allDiagnostics = append(allDiagnostics, invalidMethodDiags...)

	// Check return type violations
	returnDiags := checkReturnTypeViolations(doc)
	allDiagnostics = append(allDiagnostics, returnDiags...)

	// Check enum duplicates
	enumDiags := checkEnumDuplicates(doc)
	allDiagnostics = append(allDiagnostics, enumDiags...)

	// Check enum name duplicates
	enumNameDiags := checkEnumNameDuplicates(doc)
	allDiagnostics = append(allDiagnostics, enumNameDiags...)

	// Check undefined functions
	undefinedFuncDiags := checkUndefinedFunctions(doc)
	allDiagnostics = append(allDiagnostics, undefinedFuncDiags...)

	// Check undeclared identifiers
	undeclaredDiags := checkUndeclaredIdentifiers(doc)
	allDiagnostics = append(allDiagnostics, undeclaredDiags...)

	// Check function call argument counts
	argCountDiags := checkFunctionCallArgumentCounts(doc)
	allDiagnostics = append(allDiagnostics, argCountDiags...)

	// Check function call argument types
	argTypeDiags := checkFunctionCallArgumentTypes(doc)
	allDiagnostics = append(allDiagnostics, argTypeDiags...)

	// Check variable/constant type mismatches
	typeMismatchDiags := checkTypeMismatches(doc)
	allDiagnostics = append(allDiagnostics, typeMismatchDiags...)

	// Check struct member access
	memberAccessDiags := checkStructMemberAccess(doc)
	allDiagnostics = append(allDiagnostics, memberAccessDiags...)

	// Check object literal property assignment
	objectPropDiags := checkObjectPropertyAssignment(doc)
	allDiagnostics = append(allDiagnostics, objectPropDiags...)

	// Check type typos
	typeTypoDiags := checkTypeTypos(doc)
	allDiagnostics = append(allDiagnostics, typeTypoDiags...)

	// Check access syntax
	accessSyntaxDiags := checkAccessSyntax(doc)
	allDiagnostics = append(allDiagnostics, accessSyntaxDiags...)

	// Check binary operation types (string + int, etc.)
	binaryOpDiags := checkBinaryOperationTypes(doc)
	allDiagnostics = append(allDiagnostics, binaryOpDiags...)

	// Check for unhandled multi-return function calls
	unhandledReturnDiags := checkUnhandledMultiReturns(doc)
	allDiagnostics = append(allDiagnostics, unhandledReturnDiags...)

	// Check for duplicate function definitions across package files
	duplicateFuncDiags := checkDuplicateFunctionDefinitions(doc)
	allDiagnostics = append(allDiagnostics, duplicateFuncDiags...)

	// Show warnings (hints for .dupe()/move) and errors. Only errors fail.
	errorCount := 0
	warnCount := 0
	for _, diag := range allDiagnostics {
		if diag.Severity == protocol.DiagnosticSeverityError {
			if errorCount == 0 && warnCount == 0 {
				fmt.Printf("Found validation error(s) in %s:\n", filename)
			}
			fmt.Printf("  Line %d: %s\n", diag.Range.Start.Line+1, diag.Message)
			errorCount++
		}
	}
	for _, diag := range allDiagnostics {
		if diag.Severity == protocol.DiagnosticSeverityWarning {
			if errorCount == 0 && warnCount == 0 {
				fmt.Printf("Found warning(s) in %s:\n", filename)
			}
			fmt.Printf("  Line %d: warning: %s\n", diag.Range.Start.Line+1, diag.Message)
			warnCount++
		}
	}

	if errorCount > 0 {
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
