package main

// This mirrors the compiler's block-comment scanner so editor features do not
// treat `$`, `@`, or `?` written inside `/? ... ?/` as syntax. Delimiters inside
// string literals and single-line `?` comments are ignored.

// maskBlockCommentLine replaces the block-comment regions of one line with
// spaces and returns the block-comment state at the end of the line.
func maskBlockCommentLine(line string, inBlock bool) (string, bool) {
	out := make([]byte, 0, len(line))
	inString := byte(0)
	for i := 0; i < len(line); {
		ch := line[i]
		if inBlock {
			if ch == '?' && i+1 < len(line) && line[i+1] == '/' {
				inBlock = false
				out = append(out, ' ', ' ')
				i += 2
				continue
			}
			out = append(out, ' ')
			i++
			continue
		}
		if inString != 0 {
			out = append(out, ch)
			if ch == '\\' && i+1 < len(line) {
				out = append(out, line[i+1])
				i += 2
				continue
			}
			if ch == inString {
				inString = 0
			}
			i++
			continue
		}
		if ch == '?' && i+1 < len(line) && line[i+1] == '?' {
			out = append(out, '?', '?')
			i += 2
			continue
		}
		if ch == '?' {
			for i < len(line) && line[i] != '\n' {
				out = append(out, line[i])
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(line) && line[i+1] == '?' {
			inBlock = true
			out = append(out, ' ', ' ')
			i += 2
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			inString = ch
		}
		out = append(out, ch)
		i++
	}
	return string(out), inBlock
}
