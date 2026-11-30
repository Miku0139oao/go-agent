package gateway

import (
	"strings"
)

// minFenceAwareChunk is the smallest limit at which ChunkText bothers to close
// and reopen Markdown code fences. Below it the fence overhead would dwarf the
// content anyway.
const minFenceAwareChunk = 16

// fenceSuffix closes a chunk that was cut inside an open code fence.
const fenceSuffix = "\n```"

// fenceSuffixRunes is the rune length of fenceSuffix.
var fenceSuffixRunes = len([]rune(fenceSuffix))

// ChunkText splits text into chunks of at most maxRunes runes, preferring
// paragraph breaks, then line breaks, then whitespace, and finally a hard cut.
//
// Splits inside an open triple-backtick Markdown code fence are made safe: the
// current chunk is closed with "```" and the next one reopens the same fence
// (e.g. "```go"), so Discord and WhatsApp render both halves as code. Empty
// text yields no chunks; a non-positive limit returns the text unsplit.
func ChunkText(text string, maxRunes int) []string {
	if text == "" {
		return nil
	}
	if maxRunes <= 0 {
		return []string{text}
	}

	runes := []rune(text)
	if len(runes) <= maxRunes {
		return []string{text}
	}
	if maxRunes < minFenceAwareChunk {
		return chunkPlain(runes, maxRunes)
	}

	var out []string
	var fences fenceTracker
	for consumed := 0; consumed < len(runes); {
		rest := runes[consumed:]
		atLineStart := consumed == 0 || runes[consumed-1] == '\n'
		reopenRunes := fences.reopenRunes()

		// The remaining text plus any reopen prefix fits: emit it whole. No
		// fence is invented where the original text ends.
		if len(rest)+reopenRunes <= maxRunes {
			out = append(out, fences.prefix()+string(rest))
			break
		}

		// Reserve the reopen prefix and room to close a fence opened by the cut.
		budget := maxRunes - reopenRunes - fenceSuffixRunes
		if budget < 1 {
			budget = 1
		}
		cut := chooseCut(rest[:budget])
		raw := string(rest[:cut])
		piece := strings.TrimRight(raw, " \t\r\n")
		prefix := fences.prefix()
		fences.advance(raw, atLineStart)
		if fences.open {
			piece += fenceSuffix
		}
		if piece != "" {
			out = append(out, prefix+piece)
		}
		consumed += cut
	}
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

// chunkPlain splits runes without fence awareness.
func chunkPlain(runes []rune, maxRunes int) []string {
	var out []string
	for consumed := 0; consumed < len(runes); {
		rest := runes[consumed:]
		if len(rest) <= maxRunes {
			out = append(out, string(rest))
			break
		}
		cut := chooseCut(rest[:maxRunes])
		out = append(out, strings.TrimRight(string(rest[:cut]), " \t\r\n"))
		consumed += cut
	}
	return out
}

// chooseCut returns the best split index within window, always in (0, len].
// Paragraph, line and whitespace boundaries are preferred over a hard cut, but
// only when they do not leave a tiny chunk behind.
func chooseCut(window []rune) int {
	n := len(window)
	if n == 0 {
		return 0
	}
	minUseful := n / 8
	if minUseful < 1 {
		minUseful = 1
	}

	// Prefer a blank-line boundary, keeping both newlines with the chunk.
	for i := n - 2; i >= 0; i-- {
		if window[i] == '\n' && window[i+1] == '\n' {
			if cut := i + 2; cut >= minUseful {
				return cut
			}
			break
		}
	}
	// Then a single line break.
	for i := n - 1; i >= 0; i-- {
		if window[i] == '\n' {
			if cut := i + 1; cut >= minUseful {
				return cut
			}
			break
		}
	}
	// Then any whitespace.
	for i := n - 1; i >= 0; i-- {
		switch window[i] {
		case ' ', '\t', '\r':
			if cut := i + 1; cut >= minUseful {
				return cut
			}
		}
	}
	return n
}

// fenceTracker follows Markdown code fences across the chunks of one text. It
// must be advanced with consecutive prefixes of that text, and told whether
// each prefix begins at a line start.
type fenceTracker struct {
	open   bool
	opener string // normalized reopen line, e.g. "```go"
}

// reopenRunes is how many runes the next chunk must reserve for the reopen
// prefix ("<opener>\n").
func (f *fenceTracker) reopenRunes() int {
	if !f.open {
		return 0
	}
	return len([]rune(f.opener)) + 1
}

// prefix is what the next chunk must start with.
func (f *fenceTracker) prefix() string {
	if !f.open {
		return ""
	}
	return f.opener + "\n"
}

// advance consumes the next prefix of the source text. atLineStart reports
// whether s begins at the start of a line in the original text.
func (f *fenceTracker) advance(s string, atLineStart bool) {
	if !strings.Contains(s, "\n") {
		return // a mid-line fragment can neither open nor close a fence
	}
	for i, line := range strings.Split(s, "\n") {
		if i == 0 && !atLineStart {
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if !strings.HasPrefix(trimmed, "```") {
			continue
		}
		if !f.open {
			info := strings.TrimSpace(strings.TrimLeft(trimmed, "`"))
			f.open = true
			f.opener = "```" + info
			continue
		}
		// Inside a fence only a line of pure backticks closes it.
		if strings.Trim(trimmed, "` \t\r") == "" {
			f.open = false
			f.opener = ""
		}
	}
}
