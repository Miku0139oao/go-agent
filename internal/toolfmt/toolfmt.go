// Package toolfmt renders tool invocations as compact one-line summaries and
// structured field lists for expanded views.
//
// This is a leaf package: it must not import any other package from this
// repository. The TUI, REPL, ACP adapter and gateway all render tools through
// it so the same call looks the same everywhere.
package toolfmt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// Status is a tool call's terminal state. The zero value is OK so that cards
// constructed without an explicit status read as successful, like the old
// success-by-default rendering.
type Status int

const (
	OK Status = iota
	Running
	Failed
	Cancelled
)

// Kind selects how a summary is truncated.
type Kind int

const (
	Text Kind = iota
	Path
)

// Field is one expanded-view row of a tool call's arguments.
type Field struct {
	Label string
	Value string // one-line, sanitized; for Blob fields a short stand-in
	// Content carries the full value for Blob fields so the fullscreen view
	// can render it without re-parsing the raw argument payload.
	Content string
	Kind    Kind
	Blob    bool
	Lines   int
	Bytes   int
}

// Analysis is the one-time formatting result the transcript caches on a tool
// card. It is computed at EventToolStart so rendering never re-parses large
// argument payloads.
type Analysis struct {
	Summary string
	Kind    Kind
	Fields  []Field
	// Valid is false when the raw arguments were not a JSON object; Fields
	// then carries one raw blob row so the payload is still inspectable.
	Valid bool
}

// blobKeys are arguments large enough that the expanded view shows only a
// line/byte count until fullscreen.
var blobKeys = map[string]bool{
	"content":    true,
	"old_string": true,
	"new_string": true,
	"new_text":   true,
	"old_text":   true,
	"prompt":     true,
	"script":     true,
	"code":       true,
	"caption":    true,
	"message":    true,
	"context":    true,
}

// pathKeys are arguments rendered as paths, which keeps the basename when
// truncated.
var pathKeys = map[string]bool{
	"path":        true,
	"file":        true,
	"file_path":   true,
	"image":       true,
	"working_dir": true,
}

// priorityKeys orders the generic compact summary and the expanded field list.
var priorityKeys = []string{
	"path", "file", "command", "query", "url", "image", "name", "id", "action",
}

// Sanitize makes s safe to display on one line: it strips ANSI escapes, maps
// C0/C1 control characters (including tabs and newlines) to spaces, and
// collapses runs of whitespace. ESC and BEL never survive.
func Sanitize(s string) string {
	s = ansi.Strip(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\v' || r == '\f':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// CanonicalArgs renders raw tool-call arguments for display: whitespace is
// compacted but the payload keeps its original key order and UTF-8 (no
// HTML-escaping round trip, no byte truncation). Invalid JSON is returned
// trimmed, untouched.
func CanonicalArgs(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if !json.Valid([]byte(trimmed)) {
		return trimmed
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err != nil {
		return trimmed
	}
	return buf.String()
}

// SanitizeBlock is Sanitize for multi-line values: ANSI and dangerous control
// characters are stripped, a lone '\r' becomes '\n', but line breaks survive.
// Tabs expand to four spaces so display width stays predictable.
func SanitizeBlock(s string) string {
	s = ansi.Strip(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteRune(r)
		case r == '\t':
			b.WriteString("    ")
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			// drop: ESC, BEL and other controls never reach the screen
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// LiveDuration renders a running call's elapsed label in coarse buckets: whole
// seconds below an hour, whole minutes above. Only a label change should
// trigger a transcript re-render, so the bucket must be coarse.
func LiveDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d >= time.Hour {
		return d.Round(time.Minute).String()
	}
	return d.Round(time.Second).String()
}

// Analyze formats one tool call. name is the tool name, rawArgs the JSON
// object it was called with. A truncated or invalid payload still yields a
// best-effort summary and keeps the raw text as an expansion field. The
// summary is one line with no control characters or ANSI escapes: arguments
// are model-controlled, so rendering call sites must never receive raw text.
func Analyze(name, rawArgs string) Analysis {
	trimmed := strings.TrimSpace(rawArgs)
	if args, ok := strictObject(trimmed); ok {
		summary, kind := summarize(name, args)
		return Analysis{Summary: Sanitize(summary), Kind: kind, Fields: fieldsOf(args), Valid: true}
	}
	recovered := bestEffortObject(trimmed)
	if len(recovered) == 0 {
		recovered = scanStringPairs(trimmed)
	}
	an := Analysis{Valid: false}
	if len(recovered) > 0 {
		an.Summary, an.Kind = summarize(name, recovered)
		an.Fields = fieldsOf(recovered)
	} else {
		an.Summary = Sanitize(trimmed)
	}
	an.Summary = Sanitize(an.Summary)
	an.Fields = append(an.Fields, Field{
		Label: "raw", Value: fmt.Sprintf("(%d lines, %d bytes)", countLines(trimmed), len(trimmed)), Content: trimmed, Blob: true,
		Lines: countLines(trimmed), Bytes: len(trimmed),
	})
	return an
}

// strictObject parses rawArgs as a JSON object.
func strictObject(raw string) (map[string]any, bool) {
	if raw == "" {
		return map[string]any{}, true
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// stringPairRE recovers key/string pairs from JSON truncated inside a value.
var stringPairRE = regexp.MustCompile(`"([A-Za-z0-9_\-]+)"\s*:\s*"([^"]*)`)

// scanStringPairs is the last-resort recovery for payloads whose final string
// value was cut off by a canceled stream.
func scanStringPairs(raw string) map[string]any {
	matches := stringPairRE.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make(map[string]any, len(matches))
	for _, match := range matches {
		if _, exists := out[match[1]]; !exists {
			out[match[1]] = match[2]
		}
	}
	return out
}

// bestEffortObject recovers top-level key/value pairs from partially valid
// JSON (for example a tool call truncated by a canceled stream).
func bestEffortObject(raw string) map[string]any {
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil
	}
	out := make(map[string]any)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			break
		}
		key, _ := keyTok.(string)
		var val any
		if err := dec.Decode(&val); err != nil {
			break
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

// summarize renders the per-tool one-line summary. The tool name itself is
// printed by the card header and never repeated here.
func summarize(name string, args map[string]any) (string, Kind) {
	switch name {
	case "terminal":
		cmd := str(args, "command")
		if cmd == "" {
			return "", Text
		}
		summary := "$ " + firstLine(cmd)
		if extra := strings.Count(strings.TrimRight(cmd, "\n"), "\n"); extra > 0 {
			summary += fmt.Sprintf(" (+%d more lines)", extra)
		}
		return summary, Text
	case "run_go":
		summary := RunGoSummary(str(args, "code"))
		if argv := stringSlice(args["args"]); len(argv) > 0 {
			if summary != "" {
				summary += " "
			}
			summary += strings.Join(argv, " ")
		}
		return summary, Text
	case "read_file":
		path := str(args, "path")
		start, end := intArg(args, "start_line"), intArg(args, "end_line")
		switch {
		case path == "":
			return "", Path
		case start > 0 && end > 0:
			return fmt.Sprintf("%s:%d-%d", path, start, end), Path
		case start > 0:
			return fmt.Sprintf("%s:%d-", path, start), Path
		case end > 0:
			return fmt.Sprintf("%s:-%d", path, end), Path
		}
		return path, Path
	case "write_file":
		return str(args, "path"), Path
	case "patch":
		path := str(args, "path")
		if b, _ := args["replace_all"].(bool); b && path != "" {
			path += " (all)"
		}
		return path, Path
	case "search_files":
		pattern, glob, path := str(args, "pattern"), str(args, "glob"), str(args, "path")
		switch {
		case pattern != "" && path != "":
			return strconv.Quote(pattern) + " in " + path, Text
		case pattern != "":
			return strconv.Quote(pattern), Text
		case glob != "":
			return "glob " + glob, Text
		default:
			return path, Text
		}
	case "web_search":
		return quoteIf(str(args, "query")), Text
	case "web_extract":
		return str(args, "url"), Text
	case "vision_analyze":
		return str(args, "image"), Text
	case "memory":
		return joinNonEmpty(" ", str(args, "action"), str(args, "target")), Text
	case "session_search":
		return quoteIf(str(args, "query")), Text
	case "skill_view":
		nameArg, file := str(args, "name"), str(args, "file")
		if file != "" {
			return nameArg + "/" + file, Text
		}
		return nameArg, Text
	case "skill_manage":
		return joinNonEmpty(" ", str(args, "action"),
			firstNonEmpty(str(args, "name"), str(args, "source"), quoteIf(str(args, "query")))), Text
	case "delegate_task":
		tasks, _ := args["tasks"].([]any)
		if len(tasks) == 0 {
			return "", Text
		}
		first, _ := tasks[0].(map[string]any)
		goal := firstLine(str(first, "goal"))
		if len(tasks) > 1 {
			goal += fmt.Sprintf(" (+%d more)", len(tasks)-1)
		}
		return goal, Text
	case "agent_manage":
		return joinNonEmpty(" ", str(args, "action"), str(args, "id")), Text
	case "process_manage":
		action := str(args, "action")
		if action == "start" {
			return joinNonEmpty(" ", "start", firstLine(str(args, "command"))), Text
		}
		return joinNonEmpty(" ", action, str(args, "process_id")), Text
	case "cronjob_manage":
		return joinNonEmpty(" ", str(args, "action"),
			firstNonEmpty(str(args, "name"), str(args, "id"))), Text
	case "send_media":
		summary := str(args, "path")
		if caption := firstLine(str(args, "caption")); caption != "" {
			if summary != "" {
				summary += " — "
			}
			summary += caption
		}
		return summary, Path
	case "send_message":
		// Never echo chat ids or JIDs here: this summary is rendered into the
		// source chat's live progress message and stored with the process
		// record, and a destination may be a private phone number. The label or
		// platform alone identifies the call.
		count := 0
		if list, ok := args["messages"].([]any); ok {
			count = len(list)
		}
		target := str(args, "to")
		if target == "" {
			target = str(args, "platform")
		}
		if target == "" {
			target = "current chat"
		}
		if count == 0 {
			return target, Text
		}
		return fmt.Sprintf("%d message(s) → %s", count, target), Text
	case "discord_manage":
		// Like send_message, keep ids out: the action plus a human-meaningful
		// argument is enough to follow the progress line.
		action := str(args, "action")
		switch action {
		case "avatar", "banner", "username", "nickname", "member_nick":
			return joinNonEmpty(" ", action, str(args, "name")), Text
		case "status":
			return joinNonEmpty(" ", action, firstNonEmpty(str(args, "activity"), str(args, "status"))), Text
		case "react", "unreact":
			return joinNonEmpty(" ", action, str(args, "emoji")), Text
		case "thread", "thread_update":
			return joinNonEmpty(" ", action, str(args, "name")), Text
		case "search":
			return joinNonEmpty(" ", action, quoteIf(str(args, "query"))), Text
		default:
			return action, Text
		}
	case "whatsapp_manage":
		// Group and chat arguments may be phone numbers; the action alone
		// identifies the call without echoing them. A new group's name is safe
		// to show.
		action := str(args, "action")
		if action == "group_create" {
			return joinNonEmpty(" ", action, str(args, "name")), Text
		}
		return joinNonEmpty(" ", action, str(args, "presence")), Text
	case "mcp_search":
		return quoteIf(str(args, "query")), Text
	case "mcp_describe":
		return str(args, "name"), Text
	case "mcp_call":
		summary := str(args, "name")
		if inner, ok := args["arguments"].(map[string]any); ok {
			if kv := summarizeKV(inner); kv != "" {
				summary = joinNonEmpty(" ", summary, kv)
			}
		}
		return summary, Text
	}
	return summarizeKV(args), Text
}

// summarizeKV renders a tool's arguments as a compact scalar key=value list:
// known keys first, then the rest alphabetically. Objects and arrays collapse
// to placeholders and braces never appear in the summary.
func summarizeKV(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(args))
	parts := make([]string, 0, len(args))
	add := func(key string) {
		if seen[key] {
			return
		}
		val, ok := args[key]
		if !ok {
			return
		}
		seen[key] = true
		switch v := val.(type) {
		case string:
			s := Sanitize(v)
			if s == "" {
				return
			}
			if strings.ContainsAny(s, " =") {
				s = `"` + s + `"`
			}
			parts = append(parts, key+"="+s)
		case float64:
			parts = append(parts, key+"="+formatNumber(v))
		case bool:
			parts = append(parts, key+"="+strconv.FormatBool(v))
		case map[string]any:
			parts = append(parts, key+"=(object)")
		case []any:
			parts = append(parts, fmt.Sprintf("%s=(%d items)", key, len(v)))
		}
	}
	for _, key := range priorityKeys {
		add(key)
	}
	var rest []string
	for key := range args {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		add(key)
	}
	return strings.Join(parts, " ")
}

// fieldsOf builds the expanded-view rows for parsed arguments.
func fieldsOf(args map[string]any) []Field {
	seen := make(map[string]bool, len(args))
	fields := make([]Field, 0, len(args))
	add := func(key string) {
		if seen[key] {
			return
		}
		val, ok := args[key]
		if !ok {
			return
		}
		seen[key] = true
		// Keys are model-controlled too: strip control characters and keep
		// the label one line before it reaches a card row.
		f := Field{Label: Sanitize(key)}
		if pathKeys[key] {
			f.Kind = Path
		}
		switch v := val.(type) {
		case string:
			if blobKeys[key] || len(v) > 400 || strings.ContainsAny(v, "\r\n") {
				f.Blob = true
				f.Lines = countLines(v)
				f.Bytes = len(v)
				f.Value = fmt.Sprintf("(%d lines, %d bytes)", f.Lines, f.Bytes)
				f.Content = v
			} else {
				f.Value = Sanitize(v)
			}
		case map[string]any:
			f.Value = "(object)"
		case []any:
			f.Value = fmt.Sprintf("(%d items)", len(v))
		case nil:
			f.Value = "null"
		default:
			f.Value = Sanitize(fmt.Sprint(v))
		}
		fields = append(fields, f)
	}
	for _, key := range priorityKeys {
		add(key)
	}
	var rest []string
	for key := range args {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		add(key)
	}
	return fields
}

// Fit truncates s to width display cells with a middle ellipsis. Path
// summaries keep the trailing basename; only a basename wider than the field
// is itself middle-truncated.
func Fit(s string, width int, kind Kind) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	if kind == Path {
		return fitPath(s, width)
	}
	return middle(s, width)
}

func fitPath(s string, width int) string {
	idx := strings.LastIndexByte(s, '/')
	if idx < 0 || idx == len(s)-1 {
		return middle(s, width)
	}
	base := s[idx+1:]
	dir := s[:idx+1]
	baseWidth := ansi.StringWidth(base)
	if baseWidth >= width {
		return middle(base, width)
	}
	keep := width - baseWidth - 1 // one cell for the leading ellipsis
	if keep <= 0 {
		return "…" + base
	}
	dirWidth := ansi.StringWidth(dir)
	for keep > 0 {
		if dirWidth <= keep {
			return dir + base
		}
		tail := ansi.Cut(dir, dirWidth-keep, dirWidth)
		candidate := "…" + tail + base
		if ansi.StringWidth(candidate) <= width {
			return candidate
		}
		// ansi.Cut can include a wide rune that straddles the boundary; give
		// back a cell until the composed line fits.
		keep--
	}
	return "…" + base
}

func middle(s string, width int) string {
	if width <= 0 {
		return ""
	}
	if width == 1 {
		return "…"
	}
	total := ansi.StringWidth(s)
	if total <= width {
		return s
	}
	headWidth := width / 2
	tailWidth := width - 1 - headWidth
	head := ansi.Truncate(s, headWidth, "")
	tail := ansi.Cut(s, total-tailWidth, total)
	return head + "…" + tail
}

// RunGoSummary returns the first meaningful line of a Go program: package
// clauses, import blocks and comments are skipped. It powers both the tool
// card and the run_go approval prompt.
func RunGoSummary(code string) string {
	if strings.TrimSpace(code) == "" {
		return ""
	}
	inImports := false
	for _, line := range strings.Split(code, "\n") {
		trimmed := strings.TrimSpace(line)
		if inImports {
			if trimmed == ")" {
				inImports = false
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "/*") && strings.HasSuffix(trimmed, "*/") {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "package "):
			continue
		case trimmed == "import (" || strings.HasPrefix(trimmed, "import ("):
			inImports = true
			continue
		case strings.HasPrefix(trimmed, "import "):
			continue
		}
		return Sanitize(trimmed)
	}
	return ""
}

// StatusSniffable reports whether a tool's output may start with an
// authoritative "status:" line. Only tools that generate the line themselves
// qualify; sniffing arbitrary tool output would misread web or MCP content.
func StatusSniffable(name string) bool {
	switch name {
	case "terminal", "run_go", "delegate_task", "agent_manage":
		return true
	}
	return false
}

// statusScanLines bounds how far into a whitelisted tool's output the
// authoritative "status:" line is searched. terminal and run_go put it first,
// but delegate_task prints a header line before its per-task status and
// agent_manage prints "job:" before "status:".
const statusScanLines = 8

// EndStatus derives a tool's terminal status. Only whitelisted tools have
// their "status:" line interpreted; for them a cancellation is authoritative
// over the accompanying error (terminal and run_go return status: canceled
// together with a context.Canceled error). Any other error is a failure, even
// when the output claims success.
func EndStatus(name, output string, err error) Status {
	if StatusSniffable(name) {
		if st, ok := sniffStatus(output); ok && st == Cancelled {
			return Cancelled
		}
	}
	if err != nil {
		return Failed
	}
	if StatusSniffable(name) {
		if st, ok := sniffStatus(output); ok {
			return st
		}
	}
	return OK
}

// sniffStatus finds the first "status:" line within the leading lines of a
// tool's output and maps it to a terminal state.
func sniffStatus(output string) (Status, bool) {
	scanned := 0
	for _, candidate := range strings.Split(output, "\n") {
		line := strings.TrimSpace(candidate)
		if line == "" {
			continue
		}
		scanned++
		if scanned > statusScanLines {
			return OK, false
		}
		if !strings.HasPrefix(line, "status:") {
			continue
		}
		return statusFromLine(strings.TrimSpace(strings.TrimPrefix(line, "status:")))
	}
	return OK, false
}

// statusFromLine maps the text after "status:" to a terminal state.
func statusFromLine(rest string) (Status, bool) {
	switch {
	case strings.HasPrefix(rest, "exited with code"):
		codeText := strings.TrimSpace(strings.TrimPrefix(rest, "exited with code"))
		if code, err := strconv.Atoi(codeText); err == nil && code != 0 {
			return Failed, true
		}
		return OK, true
	case strings.HasPrefix(rest, "timed out"), strings.HasPrefix(rest, "failed"):
		return Failed, true
	case strings.HasPrefix(rest, "canceled"), strings.HasPrefix(rest, "cancelled"):
		return Cancelled, true
	case strings.HasPrefix(rest, "completed"), strings.HasPrefix(rest, "started"):
		return OK, true
	}
	return OK, true
}

// Duration renders an elapsed time for a finished call: exact milliseconds
// under a second, tenths of a second under an hour, whole minutes above it.
// Live labels use LiveDuration instead so they change at most once a second.
func Duration(d time.Duration) string {
	if d <= 0 {
		return "0ms"
	}
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Hour:
		return d.Round(100 * time.Millisecond).String()
	default:
		return d.Round(time.Minute).String()
	}
}

// countLines counts logical lines, treating a lone '\r' as a line break.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	normalized := strings.ReplaceAll(s, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return strings.Count(normalized, "\n") + 1
}

func str(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

func intArg(args map[string]any, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	}
	return 0
}

func stringSlice(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, Sanitize(s))
		}
	}
	return out
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return Sanitize(s)
}

func quoteIf(s string) string {
	if s == "" {
		return ""
	}
	return strconv.Quote(s)
}

func joinNonEmpty(sep string, parts ...string) string {
	kept := parts[:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, strings.TrimSpace(p))
		}
	}
	return strings.Join(kept, sep)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func formatNumber(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}
