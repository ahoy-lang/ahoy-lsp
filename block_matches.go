package main

import "strings"

// buildBlockMatches computes every `$` -> opener mapping in one forward pass.
// The previous backward scan was quadratic for recovery-heavy documents with
// many unmatched `$` lines.
func (doc *Document) buildBlockMatches() {
	doc.blockMatches = make(map[int]int)
	stack := make([]int, 0, 32)
	inBlock := false
	for lineNum, raw := range doc.Lines {
		var masked string
		masked, inBlock = maskBlockCommentLine(raw, inBlock)
		line := strings.TrimSpace(masked)
		if line == "" || strings.HasPrefix(line, "?") {
			continue
		}
		startsBlock := strings.HasPrefix(line, "@") ||
			strings.HasPrefix(line, "if ") && strings.Contains(line, "then") ||
			strings.HasPrefix(line, "loop ") || strings.HasPrefix(line, "loop:") ||
			strings.HasPrefix(line, "switch ") && strings.Contains(line, ":") ||
			strings.HasPrefix(line, "when ") && strings.Contains(line, ":") ||
			strings.HasPrefix(line, "struct ") && strings.HasSuffix(line, ":") ||
			strings.HasPrefix(line, "enum ") && strings.HasSuffix(line, ":") ||
			(!strings.HasPrefix(line, "else") && !strings.HasPrefix(line, "anif ") && strings.HasSuffix(line, ":") && !strings.Contains(line, " "))
		if startsBlock {
			stack = append(stack, lineNum)
		}
		for i := 0; i < len(line); i++ {
			if line[i] != '$' {
				continue
			}
			if len(stack) == 0 {
				continue
			}
			start := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			doc.blockMatches[lineNum] = start
		}
	}
}

func (doc *Document) cachedBlockStart(endLine int) (int, bool) {
	if doc == nil {
		return 0, false
	}
	doc.blockOnce.Do(doc.buildBlockMatches)
	start, ok := doc.blockMatches[endLine]
	return start, ok
}
