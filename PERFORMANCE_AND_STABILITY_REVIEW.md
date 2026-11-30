# Ahoy LSP performance and stability review

Date: 2026-11-30
Scope: the current `ahoy-lsp` working tree, its `ahoy/pkg` parser dependency, the JSON-RPC transport, and the Zed extension configuration.

## Executive summary

The main problem is **not raw tokenizer/parser speed**. The LSP repeatedly does whole-program work around the parser, and its transport/lifecycle has several confirmed failure modes.

The highest-priority findings are:

1. Library code writes diagnostics to **stdout**, corrupting framed LSP messages.
2. The `exit` notification **panics the process**.
3. The JSON-RPC dispatcher is serial, so one slow request blocks all later requests, including cancellation.
4. Parser timeouts do not cancel parsing and can race with the code that handles the timeout.
5. `didClose` mutates documents that in-flight requests are still reading; the race detector reproduces this.
6. A warm Bell editor revalidation still costs about **171 ms and 91 MB of allocations**.
7. Semantic tokens are implemented, but only as an uncached full-document request. Several other common LSP features are missing or partial.

A stdio LSP cannot reconnect itself. Zed owns process restart. The fix is to keep the process alive, make shutdown clean, and ensure a stuck request cannot block the connection.

## Implementation status

All four phases have now been implemented in the working tree:

- **Phase 0:** lexical diagnostics no longer write to stdout; shutdown exits cleanly; panic recovery is reply-once; closed snapshots are immutable; parsing has a cancellable budget.
- **Phase 1:** bounded request and analysis schedulers, asynchronous `didOpen`, cancellation, versioned diagnostics, incremental sync, and negotiated position encoding.
- **Phase 2:** one lint parse per current-file generation, cached C headers/package type indexes, global-only package merges, cached semantic tokens, indexed scope lookup, linear block matching, bounded caches, and normal GC.
- **Phase 3:** signature help, folding ranges, document highlight, workspace symbols, selection ranges, call hierarchy, hierarchical document symbols, semantic-token range/delta, scope-aware references/rename, and cross-file type definition.
- **Phase 4:** save/watched-file/configuration/workspace-folder handling, open-buffer overlays, cache invalidation, bounded build-flag scans, parser progress guards, and malformed-input stress tests.

## Review method and baseline

- Read the server, debounce, package-context, diagnostics, completion, navigation, semantic-token, and symbol-table paths.
- Inspected `go.lsp.dev/jsonrpc2 v0.10.0`: `conn.run` handles each incoming message synchronously.
- Ran a framed JSON-RPC client against a separately built review binary and the real Bell editor file.
- Timed individual pipeline stages and profiled diagnostics and semantic tokens.
- Ran a targeted close-versus-semantic-token test under `go test -race`.
- Ran the existing checks:

```text
go test ./... -count=1       PASS (2.553s)
go vet ./...                 PASS
go test -race ./...          PASS (38.861s)
```

The existing race suite passes because it does not exercise concurrent requests against `didClose`; the targeted review test did reproduce races.

The installed command is a symlink to the repository binary and resolves correctly. A running process still needs an explicit LSP restart after a rebuild, as expected.

## Measurements

Single-run local measurements; useful for relative comparison, not universal latency guarantees.

| Workload | Result |
| --- | ---: |
| Bell `editor/main.ahoy` | 225,739 bytes / 6,282 lines |
| Completion sent immediately after `didOpen` | 448 ms, queued behind full open processing |
| Generic completion | 6,518 items |
| Full semantic tokens | 30–37 ms, 25,719 tokens, about 394 KB JSON |
| Cold package-context build | 209 ms / 176.8 MB total allocations |
| Warm package-context rebuild | 36 ms / 23.2 MB total allocations |
| Diagnostics collection | 70–85 ms / 27–29 MB total allocations |
| Full warm edit pipeline | 171 ms / 90.8 MB total allocations |
| Bell `editor/inspector.ahoy` warm edit | 164 ms / 78.4 MB total allocations |
| `ahoy-sea-ahoy/src/codegen.ahoy` warm edit | 76 ms / 20.0 MB total allocations |
| Existing long-lived LSP process | about 400 MB RSS at review time |

The semantic-token CPU profile spent about 43% of sampled CPU in `LookupAtPosition`, with `findScopeAtPosition` the largest single component. Repeating the same full semantic-token request recomputes everything and allocates another 5–8 MB.

A synthetic inlay-hint scaling test also showed quadratic behavior:

| Standalone `$` lines | Full-range inlay request |
| ---: | ---: |
| 1,000 | 7 ms |
| 2,000 | 26 ms |
| 4,000 | 105 ms |
| 8,000 | 437 ms |

### Post-implementation benchmarks

Comitted benchmarks (`benchmarks_test.go`, `-benchmem -benchtime=3x`) now report:

| Benchmark | Result |
| --- | ---: |
| Cold Bell open + diagnostics | 282 ms / 233 MB allocations |
| Warm Bell edit + diagnostics | **82 ms / 52 MB allocations** |
| `tilemap.ahoy` tokenize + syntax-only | **about 1.7 ms / 1.7 MB allocations** |
| Warm `tilemap.ahoy` edit + diagnostics | **90–105 ms / 18 MB allocations** |
| Cached semantic tokens | **117 ns / 0 allocations** |
| Scope lookup | sub-microsecond after indexing |
| Cached block-start lookup | about 417 ns |
| General completion | about 6.1 ms / 6.1 MB, capped at 300 ranked items |
| Full-range inlay hints | about 0.57 ms |

The warm edit path is roughly half the original 171 ms latency and allocates substantially less than the original 91 MB.

## Original critical defects (fixed)

### P0: parser/tokenizer output corrupts the LSP stream

- `ahoy/pkg/tokenizer.go:573` prints unknown characters with `fmt.Printf`.
- `ahoy/pkg/parser_expressions.go:979-981` prints declared variables during lint parsing.

Stdout is the LSP transport. The live test opened a document containing `§` outside a string and captured this between valid frames:

```text
Unknown character: ... at line 3, column ...
```

That can make Zed reject frames or lose its connection. It also prints once per unsupported byte, so pasted Unicode can amplify the problem.

**Fix:** library parsing must never write to stdout. Return lexical diagnostics through a result/error channel (for example, a new `TokenizeWithDiagnostics` API), and use stderr only for explicitly requested CLI diagnostics. Add an integration test that asserts every stdout byte belongs to a valid `Content-Length` frame.

### P0: `exit` crashes the server

`server.go:124-125` returns from `MethodExit` without calling `reply`. The transport is wrapped in `jsonrpc2.ReplyHandler`, which panics when any handler does not reply exactly once.

Reproduced result:

```text
panic: request "exit" was never replied to
process exit status: 2
```

**Fix:** implement explicit initialize/shutdown/exit state. Reply exactly once, signal a clean server shutdown path, and exit 0 after a normal shutdown/exit sequence. Treat unexpected EOF/closed stdio according to whether shutdown was requested.

### P0: one slow request blocks the entire connection

`main.go:118-119` installs `Server.Handle` directly. In this JSON-RPC version, `conn.run` invokes the handler synchronously before reading the next message.

Consequences:

- `didOpen` blocks completion, hover, edits, and `$/cancelRequest`.
- Full semantic tokens, rename, formatting, or a filesystem walk can stall the connection.
- The existing code-action timeout replies to its own request, but the transport still cannot process other messages while the handler is active.

**Fix:** introduce a bounded dispatcher:

- Handle lifecycle, cancellation, and document notifications promptly.
- Run expensive requests in a bounded worker pool with per-request contexts.
- Acknowledge `didOpen` quickly and publish diagnostics after background analysis.
- Coalesce superseded work instead of queueing every request.
- Do not use the library's `AsyncHandler` as-is: its documentation says processing still waits for the previous request.

### P0: timeouts do not stop work and introduce races

- `server.go:269-318` starts a parser goroutine and selects on `time.After`.
- `debounce.go:170-220` does the same during edits.
- `code_actions.go:18-99` uses the same timeout-plus-goroutine pattern.

After timeout, the parser goroutine continues running and can keep writing `doc.AST`, `doc.Errors`, or `newDoc.Tokens` while the timeout path clears/replaces them. This is a data race and can also become `fatal error: concurrent map read and map write`, which panic recovery cannot catch.

**Fix:** make parsing and analysis cancellation-aware with progress/deadline checks. A timeout must either stop the work before returning or isolate it in a cancellable worker process. Never mutate a result object that an abandoned goroutine still owns.

### P0: `didClose` races in-flight requests

`server.go:398-419` removes the map entry and then calls `SymbolTable.Clear()`, nils the AST/tokens, and clears content/lines on the same `Document` pointer returned by `getDocument`.

The targeted race test produced races in:

- `Scope.Lookup` versus map deletion in `clearScope`;
- `findScopeAtPosition` versus scope mutation;
- semantic-token reads versus `doc.SymbolTable = nil`, `doc.Lines = nil`, and content changes.

This can cause incorrect results, nil dereferences, or a process-fatal concurrent map panic.

**Fix:** documents and analysis snapshots must be immutable after publication. `didClose` should cancel work, remove the map entry, clear diagnostics, and drop the server's reference—never mutate a snapshot still held by a request. Let GC reclaim it.

### P0: panic recovery can reply twice

`server.go:104-113` recovers and calls `reply` unconditionally. If a handler panics after already replying, `ReplyHandler` sees a second reply and panics again, escaping recovery.

**Fix:** centralize reply-once behavior and convert handler panics into one JSON-RPC internal-error response. Do not silently return success for every failure.

## Original performance findings

### P1: the current document is parsed twice

The open/change path first calls `ParseSyntaxWithPath`, then later `ParseLintWithPath[InProgramTypes]` on the same tokens (`server.go:294,565-583`; `debounce.go:196,242`). The second parse creates another full AST.

**Plan:** expose a shared parser/checker API that retains the first AST, or pre-scan imports/program declarations from tokens and perform one lint parse after package context is ready. Preserve the fast syntax-only path for cached dependency files.

### P1: package and C-header work is repeated

`loadPackageFiles` rebuilds package maps and merged symbol scopes. `mergePackageCHeaders` calls `extractCHeaderInfoWithURI` for every package file (`program_context.go:399-403`), and `extractCHeaderInfoWithURI` calls `ahoy.ParseCHeader` without an LSP cache (`server.go:485-486`). Repeated imports of the same header are reparsed.

The allocation profile attributed about 73 MB across the measured workload to `extractCHeaderInfoWithURI`; warm Bell package-context rebuilds still allocate about 23 MB.

**Plan:**

- Cache parsed C headers by canonical path plus file fingerprint.
- Cache dependency ASTs/symbol tables and the dependency-only merged index.
- Overlay the current document's symbols instead of recloning every package scope per edit.
- Invalidate only affected documents on save/file-change events.
- Bound caches with LRU/size limits.

### P1: diagnostics are many independent AST walks

`collectDiagnostics` (`diagnostics.go:25-185`) runs roughly two dozen checkers. Several rebuild related maps or scan package files again. `checkFunctionCallArgumentTypes` is still called at lines 103-105 even though the comment at lines 134-138 says it is disabled.

**Plan:**

- Decide which checks are authoritative in the shared `ahoy` lint engine and remove duplicate LSP implementations.
- Combine compatible checks into one traversal.
- Cache function signatures, C-name maps, typo candidates, and package declaration indexes per snapshot.
- Add diagnostic deduplication and stable ordering before applying the publication cap.

### P1: semantic tokens are uncached and position lookup is linear

`semanticTokensForDocument` (`semantic_tokens.go:87-145`) classifies and sorts every token on every request. Each identifier performs scope discovery through `SymbolTable.LookupAtPosition` (`symbol_table.go:223-277`).

**Plan:**

- Compute/cache encoded semantic tokens per immutable document generation.
- Build a line-to-scope or interval index once per symbol table.
- Add range and delta token support.
- Avoid the temporary token slice/sort when the token stream is already source ordered.
- Preserve source widths for literals: current token values normalize underscores/base prefixes and omit string quotes, so `utf16Len(tok.Value)` is not always the source width.

### P1: completion creates a very large client-side workload

The Bell generic completion returned 6,518 items. The handler walks global symbols, visible symbols, C functions/enums/defines/structs, and user structs, with possible duplicate labels and unstable map order (`completion.go:395-669`).

**Plan:** deduplicate, rank, deterministically sort, and cap the default list. If truncated, return `isIncomplete: true` and refine on additional input. Cache static keyword/builtin/C completion data.

### P1: full-document synchronization and snapshot mixing

The server always advertises full sync (`server.go:174-177`) and uses only `ContentChanges[0]` (`debounce.go:42`). During the debounce window, `applyTextChange` installs new text/lines while retaining old tokens/AST/symbol tables (`debounce.go:86-104`). Semantic requests can therefore combine new line text with old token positions.

**Plan:** negotiate incremental sync when supported, apply all changes correctly, and keep text plus semantic model in one versioned snapshot. Either use a lightweight current-text parse for lexical features or explicitly avoid serving position-sensitive semantic results until the matching model is ready.

### P1: disabled debug logging still formats arguments

`debugLog` writes to `io.Discard` by default (`main.go:63-75`), but `log.Logger.Printf` still formats messages and evaluates arguments. Hot paths such as `LookupAtPosition`, symbol construction, completion, and merging call it per symbol/lookup.

**Plan:** guard hot debug calls with a boolean or use allocation-free logging helpers. The semantic profile showed meaningful allocation in these paths.

### P1: aggressive GC amplifies allocation churn

`main.go:97-105` sets `GOGC` to 20 and a 500 MB soft memory limit. `monitorMemory` forces `runtime.GC` and `debug.FreeOSMemory` above 300 MB (`main.go:337-356`). The memory limit is not a hard cap, and forced collection cannot reclaim live cache data.

**Plan:** remove periodic forced GC/`FreeOSMemory`, reduce allocations first, then tune GC from benchmarks. Use bounded caches and measure steady-state RSS rather than trying to solve retention with more frequent GC.

### P1: background work is unbounded across documents

Each document gets its own timer and goroutine (`debounce.go:109-130`). Many open documents can start many full program analyses at once.

**Plan:** use a small bounded analysis scheduler with one in-flight pass per document, latest-edit-wins semantics, cancellation, and global memory/CPU limits.

### P1: inlay hints rescan backwards for every `$`

`inlay_hints.go:57-65` calls `findBlockStart` for every dollar in the requested range. `findBlockStart` scans backwards through the document (`definition.go:1257-1327`). This is quadratic for malformed/recovery-heavy text.

**Plan:** compute matching block ranges once in a linear pass during analysis and cache them per snapshot. Bound hint count and label size.

## Original staleness and correctness findings

- **Diagnostics have no document version.** `publishDiagnostics` (`diagnostics.go:227-235`) omits the version, so the editor cannot reject a late result. A new edit can arrive between the final stale check and publication.
- **A running pass can overwrite a reopened document.** Generation/version checks do not identify a new open incarnation of the same URI. Add a document incarnation ID to every scheduled job and swap.
- **`didSave` is a no-op and there is no watched-file handling.** Imported/sibling file changes can leave package context stale until another edit or restart.
- **Open-buffer overlays are missing.** Package files are read from disk, so cross-file rename/navigation can ignore unsaved edits in another open buffer.
- **Package merge order is nondeterministic.** `loadPackageFiles` iterates `doc.PackageFiles` maps when merging symbols. Sort canonical URIs when deterministic first-definition behavior matters.
- **Positions are byte-based but LSP defaults to UTF-16.** Completion, hover, definition, rename, diagnostics, and semantic tokens use byte indexes/lengths in several places. Add one conversion layer and tests with Unicode before the cursor.
- **Rename/references are name-based, not semantic.** `findAllReferences` (`rename_references.go:275-412`) ignores lexical scope and the selected symbol identity. Renaming one local can rename unrelated same-named fields/locals across the package. This should be fixed before presenting rename as safe.
- **Type definition is current-file only.** `handleTypeDefinition` (`rename_references.go:420-459`) does not use the package graph or normalize pointer/container/alias types.
- **Document symbols are flat and include locals.** `GetAllSymbols` traverses scopes, `shouldIncludeInOutline` accepts variables, and results are capped around 1,000 (`symbols.go:23-46`; `symbol_table.go:1235-1261`). Function ranges are also only the declaration line.

## Feature matrix

| Feature | Status | Important limitation |
| --- | --- | --- |
| Diagnostics | Implemented | Versioned push diagnostics; pull diagnostics still missing |
| Completion | Implemented | Ranked/capped context-aware list; completion-item resolve missing |
| Hover | Implemented | Generated signatures/basic docs |
| Definition / declaration | Implemented | Declaration delegates to definition |
| Type definition | Implemented | Resolves named types across the package graph |
| Document symbols | Implemented | Hierarchical functions/types/fields/parameters |
| References / rename | Implemented | Scope-aware current/program references and rename |
| Formatting | Implemented | Whole document only; range formatting missing |
| Code actions | Implemented | Basic quick fixes/refactors |
| Inlay hints | Implemented | Cached block-end labels; type/parameter hints remain future work |
| Semantic tokens | **Implemented: full/range/delta** | Cached, source-width and negotiated encoding aware |
| Signature help | Implemented | Functions, methods, namespaces, stdlib |
| Document highlight | Implemented | Uses scope-aware references |
| Folding ranges | Implemented | Blocks and comment groups |
| Workspace symbols | Implemented | Open documents and resolved package files |
| Selection ranges | Implemented | Word, line, and enclosing block hierarchy |
| Call hierarchy | Implemented | Incoming/outgoing package calls |
| Code lenses | Missing | Optional |
| Completion resolve / inlay resolve | Missing | Optional |
| Workspace file watching/configuration | Implemented | Dynamic registration when supported, plus save invalidation |
| Explicit position encoding | Implemented | Negotiates UTF-8 when offered, otherwise UTF-16 |

So: **yes, semantic tokens exist and are advertised; no, the LSP does not yet have the full common feature set.**

## Improvement plan

### Phase 0 — stop disconnects and crashes

1. Remove all parser/tokenizer stdout writes; return lexical diagnostics.
2. Fix initialize/shutdown/exit state and clean process termination.
3. Make reply-once/panic recovery safe.
4. Make document snapshots immutable; fix `didClose`.
5. Add cancellation/progress guarantees before relying on any timeout.
6. Add framed stdio integration tests for malformed input, Unicode, shutdown, and reconnect-by-restart behavior.

**Exit criteria:** no raw stdout, clean exit status 0, exactly one response per request, and no races in close/edit/open concurrency tests.

### Phase 1 — make the connection responsive

1. Add a bounded request dispatcher and cancellation handling.
2. Acknowledge `didOpen` immediately; analyze and publish in the background.
3. Add a bounded, latest-edit-wins analysis scheduler.
4. Publish diagnostics with document version and incarnation.
5. Negotiate incremental sync and implement UTF-16 position conversion.
6. Add request deadlines that actually cancel or isolate work.

**Initial targets:** `didChange` acknowledgment under 10 ms; ordinary hover/definition/completion p95 under 50 ms; cancellation observed within 100 ms; no head-of-line blocking behind open/revalidation.

### Phase 2 — eliminate repeated whole-program work

1. Parse/lint the current file once per generation.
2. Cache C headers, dependency symbols, and dependency-only merged package indexes.
3. Reuse/cache the member resolver and function/type indexes per snapshot.
4. Consolidate diagnostic walks and remove duplicate/disabled checks.
5. Cache semantic tokens; add range/delta support and a line-to-scope index.
6. Deduplicate/rank/cap completion results.
7. Precompute block matches for inlay hints/navigation.
8. Guard hot logging and remove forced GC; retune after allocation reductions.

**Bell acceptance targets:** warm full pass below 100 ms and 60 MB allocations; cold open below 350 ms; repeated semantic tokens below 5 ms; default completion at most a few hundred ranked items; no monotonic RSS growth during a one-hour soak. The committed benchmarks currently meet these latency/allocation targets except for the long soak, which is listed under final verification.

### Phase 3 — complete and correct editor features

Priority order:

1. Signature help.
2. Folding ranges and document highlight.
3. Workspace symbols.
4. Semantic-token range/delta and source-accurate UTF-16 ranges.
5. Scope-aware references/rename and cross-file type definition.
6. Hierarchical document symbols with real function ranges.
7. Selection ranges, then call hierarchy/code lenses as useful.

### Phase 4 — workspace freshness and hardening

1. Implement `didSave`, watched files, workspace folders, and configuration changes.
2. Use open-buffer overlays for package analysis.
3. Add bounded LRU eviction and stdlib-cache invalidation.
4. Fuzz malformed/deep syntax and verify parser progress.
5. Run a long Zed soak with rapid typing, multiple documents, save/close/reopen, and external file changes.

## Test and benchmark plan

- Unit tests for lifecycle state, reply-once behavior, cancellation, immutable snapshots, and cache invalidation.
- Race tests covering every request family against `didClose`, rapid edits, and reopen of the same URI.
- Stdio integration tests that parse every response frame and reject any non-protocol stdout bytes.
- Capability tests that compare advertised features with registered handlers.
- Committed benchmarks:
  - `BenchmarkOpenBellEditor`
  - `BenchmarkWarmBellEdit`
  - `BenchmarkCollectDiagnostics`
  - `BenchmarkSemanticTokensFull/Range`
  - `BenchmarkCompletion`
  - `BenchmarkInlayHints`
- Allocation assertions or profiles in CI to catch regressions.
- A one-to-two-hour Zed soak with RSS/CPU sampling and assertions that the LSP process is not restarted.

## Soak verification

A live framed-stdio soak ran two Bell editor documents for 152 seconds with 1,744 incremental edit/save cycles and interleaved completion/semantic-token requests:

```text
exit code:       0
stderr bytes:    0
request p95:     6.35 ms
request max:     21.35 ms
RSS warmup:      ~228 MiB -> ~375 MiB
RSS after 95s:   ~375-381 MiB (plateau, not monotonic)
process restarts: 0
```

The final `stdout closed` reader event occurred only after the intentional `exit` notification and clean process termination.

## Tilemap edit-latency follow-up

A real Zed-style session exposed an additional amplifier: `didChange` rescheduled
every open dependent document, and the package-index cache used AST pointers in
its key, retaining a full engine index for each edited generation. The fixes are:

- `didChange` now revalidates only the edited file; dependents refresh on save or
  watched-file events.
- Program context indexes share one replacement slot per program instead of one
  entry per open file/AST pointer.
- Identical C-header views are shared across documents.
- Debounce is now 150 ms normally and 300 ms for large files.
- A separate priority worker runs an immediate cancellable tokenizer/parser pass.
  It publishes only when syntax/lexical errors exist, then the versioned full
  semantic result replaces those diagnostics after the quiet period.

Verification with five Bell documents open:

```text
quick lexical/syntax diagnostics: 1.44 ms
full semantic diagnostics:       275.18 ms
hover round trip:                about 5 ms
other documents revalidated:   0
```

Opening all 72 Bell engine files in a fresh test process used one program index
and about 176 MiB live allocation, rather than retaining dozens of full engine
index generations.

## Verification snapshot

The implementation is covered by unit, race, protocol, malformed-input, and benchmark tests. The final verification commands and results are recorded in the session summary; the key committed suites are `go test ./...`, `go test -race ./...`, `go vet ./...` in both `ahoy-lsp` and `ahoy/pkg`, plus the benchmark command shown above.
