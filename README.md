# Ahoy Language Server

`ahoy-lsp` is the Language Server Protocol implementation for the Ahoy
programming language. It uses the compiler's tokenizer, parser, semantic checker,
and formatter directly, so editor behavior stays aligned with `ahoy -lint` and
`ahoy-bin -format`.

The server communicates over stdio and is used by the Zed and VS Code Ahoy
extensions.

## Features

| Area | Support |
| --- | --- |
| Diagnostics | Immediate syntax pass + full compiler diagnostics; push and pull (`textDocument/diagnostic`), workspace diagnostics, stable codes, structured fixes, bounded publication |
| Completion | Context-aware functions, methods, fields, variables, C headers, stdlib, snippets (function/if/loop/switch/struct), `import "..."` paths; resolve supported; ranked and capped |
| Hover | Symbol types, signatures, struct fields, methods, C declarations, and stdlib help |
| Navigation | Definition, declaration, cross-file type definition, references, and call hierarchy |
| Rename | Scope-aware current-file and same-program rename; code actions built from diagnostic fix data |
| Semantic tokens | Cached full, range, and delta tokens with source-accurate spans |
| Signature help | Functions, methods, namespaces, and stdlib calls |
| Outline | Hierarchical functions, types, fields, enum members, and parameters |
| Editor structure | Folding ranges, document highlights, and selection ranges |
| Workspace | Workspace symbols, workspace folders, and resolved package files |
| Formatting | Whole-document, range and on-type (`$`) formatting through `ahoy.FormatSource` |
| Inlay hints | Block-end labels, inferred declaration types, and call parameter names |
| Synchronization | Incremental changes, save notifications, and watched-file refresh when supported |
| Position encoding | UTF-8 when offered by the client, otherwise UTF-16 |
| Agent bridge | `ahoy-lsp --mcp` exposes check/format/doc/test and hover/definition/references/rename as MCP tools over stdio |

Stdlib go-to-definition prefers the generated
`~/.cache/ahoy/ahoy_stdlib.c` reference when available. Compiler-builtins fall
back to the generated `ahoy_stdlib.ahoy` signature.

## Architecture

```text
Editor
  │  LSP / JSON-RPC over stdio
  ▼
Dispatch ──────────────── bounded request workers
  │
  ├── lifecycle / cancellation / document notifications
  │
  └── immutable Document snapshots
          │
          ├── tokenize + lexical diagnostics
          ├── token-level program/import scan
          ├── cached package/import discovery
          ├── one parser/lint pass for the current file
          ├── symbol/type/member indexes
          └── versioned diagnostics + cached editor features
```

Key implementation files:

| File | Responsibility |
| --- | --- |
| `main.go` | Stdio transport, CLI modes, clean shutdown |
| `dispatch.go` | Bounded request queue, deadlines, and `$/cancelRequest` |
| `server.go` | LSP dispatch, capabilities, document registry, lifecycle |
| `analysis.go` | Shared open/change analysis pipeline |
| `debounce.go` | Debounced, latest-edit-wins background analysis |
| `syntax.go` | Immediate cancellable tokenizer/parser diagnostic pass |
| `program_context.go` | Siblings, recursive imports, package symbols, open-buffer overlays |
| `c_header_cache.go` | C-header parsing and header-view caches |
| `diagnostics.go` | Compiler diagnostics plus LSP-specific checks and publication |
| `semantic_tokens.go` | Full/range/delta semantic tokens |
| `positions.go` | UTF-8/UTF-16 conversion and incremental edits |
| `editor_features.go` | Folding, highlights, workspace symbols, selection ranges |
| `signature_help.go` | Signature help |
| `semantic_references.go` | Scope-aware references and rename locations |
| `call_hierarchy.go` | Incoming and outgoing calls |
| `workspace.go` | Save, watched files, configuration, and workspace folders |

### Responsiveness and stability

- `didOpen` records the text and replies immediately; analysis runs in the
  background.
- `didChange` applies incremental edits immediately and queues a priority
  syntax-only pass. If it finds errors, they are published right away; a clean
  quick pass stays silent to avoid warning flicker. This is a syntax-only parse
  of the current file, not yet an incremental changed-line parser.
- The full semantic pass runs after a short quiet period: 150 ms normally,
  300 ms for files over 200 KiB. Its versioned result replaces quick diagnostics.
- Requests and analyses use bounded workers. Only one analysis per document can
  run at a time, and newer edits cancel superseded work.
- Published documents are immutable snapshots. Closing a document removes the
  registry entry without mutating snapshots still used by requests.
- Parsing has a cancellation budget and malformed-input progress guards.
- Stdout is reserved exclusively for framed LSP messages. Debug logs go to
  stderr.

### Caches and freshness

Parsed imports, C headers, package type indexes, member indexes, semantic tokens,
and block matches are reused across requests and edits. Caches are bounded.

Open editor buffers take precedence over disk when resolving package files.
Keystrokes revalidate only the edited file. Saving or externally changing a
dependency invalidates its caches and reschedules dependent open documents. The
server requests watched-file registration dynamically when the client supports
it.

## Requirements

- Go 1.27 or later, as declared by `go.mod`.
- The sibling `../ahoy/pkg` compiler package. `go.mod` uses:

```go
replace ahoy => ../ahoy/pkg
```

Building the Zed extension additionally requires Rust and the
`wasm32-wasip2` target; see `../zed-ahoy/build.sh`.

## Build and install

From this directory:

```bash
make install
```

This builds `./ahoy-lsp` and installs a symlink:

```text
~/.local/bin/ahoy-lsp -> /path/to/ahoy-lang/ahoy-lsp/ahoy-lsp
```

Do not copy the binary into `~/.local/bin`; a copied binary becomes stale after
a rebuild. `./build.sh` is an alternative that also checks common stale-copy
locations.

Verify the command the editor will actually start:

```bash
command -v ahoy-lsp
readlink -f "$(command -v ahoy-lsp)"
ahoy-lsp --version
```

After rebuilding, restart the Ahoy language server in the editor. A running
process keeps the binary image it started with.

## Editor setup

### Zed

Build/install the extension from its own directory:

```bash
cd ../zed-ahoy
./build.sh
```

The development build prepares the local tree-sitter grammar and symlinks the
extension into Zed's installed-extension directory. The extension starts the
`ahoy-lsp` found on `PATH`, so install the LSP first with `make install`.

After changing either the extension or LSP, restart the language server or Zed.

### VS Code

```bash
cd ../vscode-ahoy
npm install
npm run package
code --install-extension ahoy-lang-0.1.0.vsix
```

The extension includes an **Ahoy: Restart Language Server** command.

## CLI modes

```bash
# Print version, VCS revision, and resolved executable path
ahoy-lsp --version

# Validate one file with the same checks as editor diagnostics (human or JSON)
ahoy-lsp --validate path/to/file.ahoy
ahoy-lsp --validate path/to/file.ahoy --json
ahoy-lsp --validate path/to/file.ahoy --strict   # include and fail on strict lint warnings
ahoy-lsp --strict                                # server mode: enable compiler lint warnings

# Start the stdio language server (LSP)
ahoy-lsp

# Start the MCP stdio bridge for editor-less agents
ahoy-lsp --mcp
```

For example, the Bell editor entry point can be checked with:

```bash
ahoy-lsp --validate ../bell/editor/main.ahoy
```

## Testing and benchmarks

Run the LSP suite:

```bash
go test ./...
go test -race ./...
go vet ./...
```

`make test` builds the binary and runs `go test ./...`.

The framed stdio integration test verifies that lexical errors cannot pollute
stdout and that shutdown exits cleanly:

```bash
go test -run '^TestProtocolFramingLexicalDiagnosticsAndCleanExit$' -count=1 -v
```

Run the compiler/parser tests as well:

```bash
cd ../ahoy/pkg
go test ./...
go test -race ./...
go vet ./...
```

Benchmarks use the real Bell editor file when it is present:

```bash
go test -run '^$' \
  -bench 'Benchmark(OpenBellEditor|WarmBellEdit|WarmTilemapEdit|TilemapSyntaxOnly|SemanticTokensCached|ScopeLookup|BlockStartCached|CompletionGeneral|InlayHintFull)$' \
  -benchmem -benchtime=3x
```

Representative local results on the Bell editor:

| Benchmark | Result |
| --- | ---: |
| Cold open plus diagnostics | about 279 ms / 233 MB allocations |
| Warm Bell edit plus diagnostics | about 83 ms / 52 MB allocations |
| `tilemap.ahoy` tokenize + syntax-only pass | about 1.7 ms / 1.7 MB allocations |
| Warm `tilemap.ahoy` edit plus diagnostics | about 90–105 ms / 18 MB allocations |
| Cached semantic tokens | about 113 ns / zero allocations |
| Scope lookup | about 410 ns / zero allocations |
| General completion | about 5.2 ms, capped at 300 items |
| Full-range inlay hints | about 0.55 ms |

A two-document live soak completed more than 1,700 incremental edit/save cycles
without an LSP restart, with clean exit and roughly 6.35 ms p95 interactive
request latency. With five Bell documents open, a `tilemap.ahoy` edit published
quick lexical/syntax diagnostics in about 1.4 ms and full semantic diagnostics in
about 275 ms, without rescheduling the other four documents. See
[PERFORMANCE_AND_STABILITY_REVIEW.md](PERFORMANCE_AND_STABILITY_REVIEW.md)
for the full review and verification details.

## Debugging

Debug logging is opt-in and writes only to stderr:

```bash
AHOY_LSP_DEBUG=1 ahoy-lsp 2>ahoy-lsp.log
```

For Zed, set `AHOY_LSP_DEBUG=1` in the environment used to launch Zed, then
restart the language server. Useful events include request dispatch, background
revalidation, cache activity, panics, and transport errors.

Never write diagnostics or logging to stdout from `ahoy/pkg`; stdout is the LSP
byte stream.

## Troubleshooting

### The editor cannot find `ahoy-lsp`

```bash
command -v ahoy-lsp
make install
export PATH="$HOME/.local/bin:$PATH"
```

Restart the editor after changing its environment.

### The editor is running an old build

```bash
ahoy-lsp --version
readlink -f "$(command -v ahoy-lsp)"
```

The `binary` line should point into this repository. Rebuild with `make install`
and restart the language server.

### Diagnostics or completion are missing

- Confirm the file is associated with the `ahoy` language and has an `.ahoy`
  extension.
- Allow the debounce interval to finish after typing.
- Hover or complete over a declared symbol.
- Check the editor's language-server log and, if needed, enable
  `AHOY_LSP_DEBUG=1`.
- Validate the file directly with `ahoy-lsp --validate`.

### Cross-file names are stale

Save the changed dependency or ensure the client supports watched-file
notifications. Unsaved open buffers are used as overlays, but unopened files are
read from disk.

### Build reports a missing `ahoy` package

Run from `ahoy-lsp` and keep the sibling compiler checkout in place:

```bash
go mod tidy
grep '^replace ahoy' go.mod
# replace ahoy => ../ahoy/pkg
```

## Current limitations and next steps

Implemented in this revision: compiler-driven diagnostics (single source of
truth), pull and workspace diagnostics, structured fixes and data-driven code
actions, completion snippets/resolve and import-path completion, range/on-type
formatting, type and parameter inlay hints, and the `--mcp` agent bridge.

Remaining follow-ups:

1. Code lenses and stronger extract/refactor actions.
2. Deeper cross-file generic inference; incremental changed-line parsing.
3. Completion and formatting tests in Zed/VS Code; CI benchmark thresholds and
   a longer automated Zed soak.
4. Publishing the extensions and replacing the local `ahoy` module dependency
   with a versioned module.

## Development notes

The module name is `ahoy-lsp`; the compiler package is imported as `ahoy`:

```go
import "ahoy"

tokens, lexicalErrors := ahoy.TokenizeWithDiagnostics(source)
ast, diagnostics := ahoy.ParseLintWithPathContext(ctx, tokens, path)
```

Use the cancellable parser entry points in long-lived tools. Library code must
return diagnostics as data rather than printing them.

When adding an LSP method:

1. Register the handler in `server.go`.
2. Advertise the matching capability in `handleInitialize`.
3. Use immutable document snapshots and the negotiated position encoding.
4. Add unit tests and, for transport behavior, a framed stdio integration test.
5. Add a benchmark for any whole-document or package-wide work.

## Releases

Tags use the shared `dev-YYYY-MM` scheme (`dev-2026-11a`, `dev-2026-11b`, …);
`dev-2027-01` is the current release. Release binaries for Linux, Windows and
macOS (amd64 and arm64) are built against the matching `ahoy` tag and attach
to [GitHub Releases](https://github.com/ahoy-lang/ahoy-lsp/releases). Rename
the downloaded binary to `ahoy-lsp`, make it executable, and put it on `PATH`.

## Links

- [Ahoy repository](https://github.com/ahoy-lang/ahoy)
- [Performance and stability review](PERFORMANCE_AND_STABILITY_REVIEW.md)
- [LSP specification](https://microsoft.github.io/language-server-protocol/)
- [go.lsp.dev documentation](https://pkg.go.dev/go.lsp.dev)
