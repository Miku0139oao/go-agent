package cron

import (
	"strings"
)

// MEDIA directives: an agent job can attach local files to its delivered
// result by printing one line per file:
//
//	MEDIA:/abs/path/to/chart.png
//
// The directives are stripped from the delivered text and the files are
// validated by the gateway's outbound-media loader (workspace containment,
// sensitive-name denylist, size and type limits) before anything is sent, so a
// directive is a request, not a grant. Only agent jobs that opted in with
// deliver_attachments are parsed; script/no_agent output is never scanned.

// maxMediaDirectives bounds the directives parsed from one result.
const maxMediaDirectives = 4

// ExtractMediaDirectives scans text for MEDIA: lines and returns the declared
// files in first-seen order (deduplicated) plus the text with those lines
// removed. Rules:
//
//   - a directive is a whole line matching `MEDIA:<value>` (leading/trailing
//     whitespace ignored, "MEDIA" case-insensitive);
//   - the value may be wrapped in one pair of backticks, single quotes or
//     double quotes;
//   - the value must be an absolute path (POSIX "/..." or a Windows drive
//     letter); NUL bytes and embedded newlines are rejected;
//   - fenced code blocks (``` ... ```) are skipped, so documentation or code
//     the model prints is never interpreted.
func ExtractMediaDirectives(text string) (files []string, cleaned string) {
	if !strings.Contains(strings.ToUpper(text), "MEDIA:") {
		return nil, text
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	seen := make(map[string]bool, maxMediaDirectives)
	inFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		value, ok := mediaDirectiveValue(trimmed)
		if !ok {
			out = append(out, line)
			continue
		}
		path, valid := normalizeMediaDirectivePath(value)
		if !valid {
			// Not a usable directive: keep the line so nothing is hidden.
			out = append(out, line)
			continue
		}
		if !seen[path] {
			if len(files) < maxMediaDirectives {
				seen[path] = true
				files = append(files, path)
			}
			// Beyond the cap the line is dropped but logged by the caller.
		}
	}
	cleaned = strings.Join(out, "\n")
	if len(files) == 0 {
		return nil, text
	}
	return files, strings.TrimSpace(cleaned)
}

// mediaDirectiveValue extracts the value from one trimmed "MEDIA:" line.
func mediaDirectiveValue(line string) (string, bool) {
	if len(line) < len("media:") || !strings.EqualFold(line[:len("media:")], "MEDIA:") {
		return "", false
	}
	value := strings.TrimSpace(line[len("MEDIA:"):])
	if value == "" {
		return "", false
	}
	if len(value) >= 2 {
		if (value[0] == '`' && value[len(value)-1] == '`') ||
			(value[0] == '\'' && value[len(value)-1] == '\'') ||
			(value[0] == '"' && value[len(value)-1] == '"') {
			value = strings.TrimSpace(value[1 : len(value)-1])
		}
	}
	if value == "" {
		return "", false
	}
	return value, true
}

// normalizeMediaDirectivePath validates one declared path and returns it as
// written (trimmed). Cleaning is left to the delivery-side resolver, which
// resolves and confines the real path against the job's workspace on the
// platform the gateway runs on.
func normalizeMediaDirectivePath(raw string) (string, bool) {
	if strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\r\n") {
		return "", false
	}
	path := strings.TrimSpace(raw)
	if path == "" || !isAbsoluteMediaPath(path) {
		return "", false
	}
	return path, true
}

// isAbsoluteMediaPath reports a POSIX absolute path or a Windows drive path.
func isAbsoluteMediaPath(path string) bool {
	if strings.HasPrefix(path, "/") {
		return true
	}
	if len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
		c := path[0]
		return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	}
	return false
}
