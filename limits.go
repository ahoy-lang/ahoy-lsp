package main

import "time"

// Shared limits for diagnostics and request handling. These were repeated as
// bare literals across the LSP; keeping them here makes the intent visible
// and lets a limit change in one place instead of a dozen.
const (
	// maxHoverBytes skips hover on very large buffers; hover is a
	// convenience, not worth parsing a megabyte of generated data.
	maxHoverBytes = 1_000_000

	// maxCodeActionLineLength bounds per-line quick-fix work.
	maxCodeActionLineLength = 5_000

	// maxASTDepth bounds diagnostic walks so a malformed/deep AST cannot
	// blow the stack while the editor is typing.
	maxASTDepth = 500

	// maxLineLength skips completion/definition work on pathological lines
	// (generated data, minified one-liners) that are not hand-edited code.
	maxLineLength = 10_000

	// maxDocumentBytes matches the parser's practical ceiling; larger
	// buffers are rejected before a full reparse.
	maxDocumentBytes = 5_000_000

	// diagnosticLineEnd is the end column used for whole-line diagnostics
	// when the real token width is not available.
	diagnosticLineEnd = 100

	// diagnosticFallbackWidth is appended to a short name when the source
	// line itself cannot be measured.
	diagnosticFallbackWidth = 10

	// "Did you mean ...?" suggestion tuning.
	suggestionMaxDistance     = 3
	suggestionWideCutoff      = 7
	suggestionWideMultiplier  = 2
	suggestionWideDivisor     = 5
	suggestionLongNameCutoff  = 10
	suggestionLongNameDivisor = 3
	levenshteinMaxDistance    = 1_000_000
)

// Timeouts and polling intervals used by the server lifecycle.
const (
	requestTimeout        = 5 * time.Second
	memoryMonitorInterval = 10 * time.Second
)

// inferReturnMaxPasses caps fixed-point inference for `infer` return types.
const inferReturnMaxPasses = 10

// maxSymbolPositions caps per-name position lists so a giant generated file
// cannot make rename/definition lookups quadratic.
const maxSymbolPositions = 100
