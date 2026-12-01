package cron

import "strings"

// IsSilentResponse reports whether a cron result should suppress delivery.
//
// The sentinel must be the whole response or stand on its own first or last
// line, so a report that merely mentions [SILENT] mid-sentence is still
// delivered. Bracketless SILENT / NO_REPLY variants are accepted because models
// often drop the brackets.
func IsSilentResponse(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if isSilentLine(trimmed) {
		return true
	}
	lines := strings.Split(trimmed, "\n")
	if isSilentLine(lines[0]) || isSilentLine(lines[len(lines)-1]) {
		return true
	}
	return false
}

func isSilentLine(line string) bool {
	switch strings.ToUpper(strings.TrimSpace(line)) {
	case "[SILENT]", "SILENT", "[NO_REPLY]", "NO_REPLY", "NO REPLY":
		return true
	}
	return false
}
