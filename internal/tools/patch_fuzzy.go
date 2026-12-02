package tools

import "strings"

// fuzzyPatchRule names the only normalization the fuzzy fallback applies:
// line endings (CRLF/LF) and trailing whitespace per line. It deliberately
// does not ignore leading indentation: rewriting a block at a different
// indentation level silently changes code shape, so such patches must match
// exactly (or be re-issued with the file's indentation).
const fuzzyPatchRule = "line-ending/trailing-whitespace"

// patchLine is one line of a file with its byte offsets and normalized text.
type patchLine struct {
	start      int    // first byte of the line
	contentEnd int    // just past the content (a CR before LF is excluded)
	end        int    // just past the terminator; equal to contentEnd on a last line without one
	text       string // content without the CR/LF terminator
}

// splitPatchContentLines indexes s by lines. A trailing newline does not
// produce an empty final line.
func splitPatchContentLines(s string) []patchLine {
	var lines []patchLine
	for pos := 0; pos < len(s); {
		nl := strings.IndexByte(s[pos:], '\n')
		contentEnd, end := len(s), len(s)
		if nl >= 0 {
			end = pos + nl + 1
			contentEnd = pos + nl
			if contentEnd > pos && s[contentEnd-1] == '\r' {
				contentEnd--
			}
		}
		lines = append(lines, patchLine{start: pos, contentEnd: contentEnd, end: end, text: s[pos:contentEnd]})
		if nl < 0 {
			break
		}
		pos = end
	}
	return lines
}

// splitPatchOldLines splits old_string the same way, dropping a trailing CR
// per line and reporting whether the old string ended with a newline.
func splitPatchOldLines(old string) ([]string, bool) {
	endsWithNewline := strings.HasSuffix(old, "\n")
	lines := strings.Split(old, "\n")
	if endsWithNewline {
		lines = lines[:len(lines)-1]
	}
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines, endsWithNewline
}

// fuzzyPatchMatch finds old_string in content after normalizing line endings
// and trailing whitespace. It is the fallback used only when the exact match
// count is zero, and it only considers whole-line, line-aligned blocks: the
// returned span starts at a line start and ends at a line's content end (or
// terminator, when old_string ends with a newline). new_string is spliced over
// exactly that span, so the file's own line endings and the indentation of
// untouched lines are preserved.
//
// candidates is capped at 2 (enough to tell "unique" from "ambiguous"); ok is
// true only for exactly one candidate. rules names the normalization applied.
func fuzzyPatchMatch(content, oldString string) (start, end int, rules string, candidates int, ok bool) {
	if oldString == "" {
		return 0, 0, "", 0, false
	}
	oldLines, endsWithNewline := splitPatchOldLines(oldString)
	if len(oldLines) == 0 {
		return 0, 0, "", 0, false
	}
	fileLines := splitPatchContentLines(content)
	for i := 0; i+len(oldLines) <= len(fileLines); i++ {
		matched := true
		for j, oldLine := range oldLines {
			if strings.TrimRight(fileLines[i+j].text, " \t") != strings.TrimRight(oldLine, " \t") {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		candidates++
		if candidates > 1 {
			// Ambiguous: never fuzzy-apply, including under replace_all.
			return 0, 0, fuzzyPatchRule, candidates, false
		}
		start = fileLines[i].start
		last := fileLines[i+len(oldLines)-1]
		if endsWithNewline {
			end = last.end
		} else {
			end = last.contentEnd
		}
	}
	if candidates == 1 {
		return start, end, fuzzyPatchRule, 1, true
	}
	return 0, 0, "", 0, false
}
