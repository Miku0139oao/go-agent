package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

const (
	maxReadOutputBytes = 64 * 1024
	binarySniffLen     = 8192
	defaultSearchLimit = 50
	maxSearchLimit     = 1000
	maxSearchLineLen   = 400
)

// ---------------------------------------------------------------------------
// read_file
// ---------------------------------------------------------------------------

// ReadFileTool reads text files with line numbers.
type ReadFileTool struct {
	workDir string
	// confine rejects path arguments that resolve outside workDir. Isolated
	// subagents (a Git worktree) set it so child reads cannot escape the tree.
	confine bool
	// sandboxed confines paths to the sandbox mount root (workDir).
	sandboxed bool
	// guard, when set, is the session guard. Reads of credential stores are
	// refused; reads never prompt.
	guard *CommandGuard
}

// SetGuard attaches the session guard for the credential denylist.
func (t *ReadFileTool) SetGuard(g *CommandGuard) { t.guard = g }

// SetSandboxed confines this tool to the sandbox mount root.
func (t *ReadFileTool) SetSandboxed(v bool) { t.sandboxed = v }

// NewReadFileTool creates a read_file tool rooted at workDir.
func NewReadFileTool(workDir string) *ReadFileTool { return &ReadFileTool{workDir: workDir} }

// Name implements Tool.
func (t *ReadFileTool) Name() string { return "read_file" }

// SkipOutputSpill implements the agent loop's spill exemption: read_file
// already bounds its output and paginates with start_line/end_line, so folding
// it into a head/tail digest would only hide the content the model asked for.
func (t *ReadFileTool) SkipOutputSpill() bool { return true }

// Description implements Tool.
func (t *ReadFileTool) Description() string {
	return "Read a text file and return its contents with line numbers. Relative paths resolve against the workspace directory. " +
		"Use start_line/end_line to read a slice; output is capped at 64KB. Binary files are rejected."
}

// ParametersSchema implements Tool.
func (t *ReadFileTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":       map[string]any{"type": "string", "description": "File path (absolute or relative to the workspace)."},
			"start_line": map[string]any{"type": "integer", "description": "First line to return (1-based, inclusive). Defaults to 1."},
			"end_line":   map[string]any{"type": "integer", "description": "Last line to return (1-based, inclusive). Defaults to end of file."},
		},
		"required":             []string{"path"},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *ReadFileTool) IsReadOnly() bool { return true }

type readFileArgs struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// Execute implements Tool.
func (t *ReadFileTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args readFileArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("read_file: invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("read_file: path is required")
	}
	path, err := resolveFileToolPath(args.Path, t.workDir, t.confine, t.sandboxed)
	if err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}
	if err := checkFileSafety(ctx, nil, instructionGate{}, "read", path, "", t.workDir); err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("read_file: %s is a directory (use search_files to list files)", path)
	}
	// Stream the file line by line instead of reading it whole: a multi-GB
	// file or log must not be allocated just because the model asked for a
	// 64KB window. Line numbering and CRLF handling match splitLines.
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read_file: %w", err)
	}
	defer f.Close()

	start := args.StartLine
	if start <= 0 {
		start = 1
	}
	end := args.EndLine
	if end < 0 {
		end = 0
	}
	if end > 0 && end < start {
		return "", fmt.Errorf("read_file: end_line %d is before start_line %d", end, start)
	}

	br := bufio.NewReaderSize(f, 64*1024)
	if head, _ := br.Peek(binarySniffLen); isBinary(head) {
		return "", fmt.Errorf("read_file: %s appears to be a binary file", path)
	}

	var b strings.Builder
	truncated := false
	lineNo := 0
	eofReached := false
	for {
		// A script bridge caller may be canceled when its script dies; stop a
		// long scan (start_line deep in a multi-GB file) instead of reading on.
		if lineNo&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return "", fmt.Errorf("read_file: %w", err)
			}
		}
		line, lineErr := readFileLine(br)
		if lineErr != nil && !errors.Is(lineErr, io.EOF) {
			return "", fmt.Errorf("read_file: %w", lineErr)
		}
		final := errors.Is(lineErr, io.EOF)
		if line == nil && final {
			// The file ended cleanly after a newline; splitLines would drop
			// the resulting empty element too.
			eofReached = true
			break
		}
		lineNo++
		stop := false
		if lineNo >= start {
			text := fmt.Sprintf("%d\t%s\n", lineNo, line)
			if b.Len()+len(text) > maxReadOutputBytes {
				truncated, stop = true, true
			} else {
				b.WriteString(text)
				stop = end > 0 && lineNo >= end
			}
		}
		if final {
			eofReached = true
			break
		}
		if stop {
			break
		}
	}
	if start > lineNo && eofReached {
		return "", fmt.Errorf("read_file: start_line %d is beyond the end of %s (%d lines)", start, path, lineNo)
	}

	if truncated {
		fmt.Fprintf(&b, "... [truncated: output exceeds %d bytes; use start_line/end_line to read more]\n", maxReadOutputBytes)
	}
	// Defence in depth: credentials in a file never reach the model verbatim.
	return redact.Redact(b.String()), nil
}

// readFileLine reads one line and returns it without its terminator, keeping
// at most maxReadOutputBytes bytes; a longer line's tail is discarded so line
// counting stays exact without holding the line in memory. The last line of a
// file may come back together with io.EOF.
func readFileLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if room := maxReadOutputBytes - len(line); room > 0 && len(chunk) > 0 {
			if len(chunk) > room {
				chunk = chunk[:room]
			}
			line = append(line, chunk...)
		}
		switch {
		case err == nil:
			return trimLineTerminator(line), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return trimLineTerminator(line), err
		}
	}
}

// trimLineTerminator drops a trailing "\n" and then a trailing "\r", the same
// normalization splitLines applies per line.
func trimLineTerminator(line []byte) []byte {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	return line
}

// ---------------------------------------------------------------------------
// write_file
// ---------------------------------------------------------------------------

// WriteFileTool writes files atomically, creating parent directories.
type WriteFileTool struct {
	workDir   string
	confine   bool
	sandboxed bool
	guard     *CommandGuard
	gate      instructionGate
	// syntaxCheckDisabled suppresses the post-write Go syntax warning.
	syntaxCheckDisabled bool
}

// SetGuard attaches the session guard: instruction-file writes then require
// human approval in every mode. A nil guard refuses them (fail closed).
func (t *WriteFileTool) SetGuard(g *CommandGuard) { t.guard = g }

// SetSandboxed confines this tool to the sandbox mount root.
func (t *WriteFileTool) SetSandboxed(v bool) { t.sandboxed = v }

// SetFileSafety applies the operator's protected-instruction options.
func (t *WriteFileTool) SetFileSafety(opts FileSafetyOptions) { t.gate = opts.gate() }

// SetSyntaxCheck enables or disables the post-write Go syntax warning.
func (t *WriteFileTool) SetSyntaxCheck(enabled bool) { t.syntaxCheckDisabled = !enabled }

// NewWriteFileTool creates a write_file tool rooted at workDir.
func NewWriteFileTool(workDir string) *WriteFileTool { return &WriteFileTool{workDir: workDir} }

// Name implements Tool.
func (t *WriteFileTool) Name() string { return "write_file" }

// Description implements Tool.
func (t *WriteFileTool) Description() string {
	return "Write a file, creating parent directories as needed. The write is atomic (temp file + rename), so partial files are never left behind. " +
		"Overwrites existing files."
}

// ParametersSchema implements Tool.
func (t *WriteFileTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "File path (absolute or relative to the workspace)."},
			"content": map[string]any{"type": "string", "description": "Full file content to write."},
		},
		"required":             []string{"path", "content"},
		"additionalProperties": false,
	}
}

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Execute implements Tool.
func (t *WriteFileTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if t.guard != nil && t.guard.PlanMode() {
		return "", errors.New("write_file: approval mode is plan (read-only); describe the change in your plan and let the user switch modes to apply it")
	}
	var args writeFileArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("write_file: invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("write_file: path is required")
	}
	path, err := resolveFileToolPath(args.Path, t.workDir, t.confine, t.sandboxed)
	if err != nil {
		return "", fmt.Errorf("write_file: %w", err)
	}
	if err := checkFileSafety(ctx, t.guard, t.gate, "write", path, args.Content, t.workDir); err != nil {
		return "", fmt.Errorf("write_file: %w", err)
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return "", fmt.Errorf("write_file: %s is a directory", path)
	}
	perm := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	if !fileContentMatches(path, args.Content) {
		if err := checkpointBefore(ctx, path); err != nil {
			return "", fmt.Errorf("write_file: checkpoint: %w", err)
		}
	}
	if err := writeFileAtomic(path, []byte(args.Content), perm); err != nil {
		return "", fmt.Errorf("write_file: %w", err)
	}
	out := fmt.Sprintf("Wrote %d bytes to %s", len(args.Content), path)
	if warning := t.syntaxWarn(ctx, path, args.Content); warning != "" {
		out += "\n\n" + warning
	}
	return out, nil
}

// syntaxWarn runs the post-write syntax check unless the operator disabled it.
func (t *WriteFileTool) syntaxWarn(ctx context.Context, path, content string) string {
	if t.syntaxCheckDisabled {
		return ""
	}
	return goSyntaxWarning(ctx, path, content)
}

// fileContentMatches reports whether path already contains content. Read
// errors (including a missing file) mean "not a match".
func fileContentMatches(path, content string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(data, []byte(content))
}

// ---------------------------------------------------------------------------
// patch
// ---------------------------------------------------------------------------

// PatchFileTool performs exact-string replacement edits.
type PatchFileTool struct {
	workDir   string
	confine   bool
	sandboxed bool
	guard     *CommandGuard
	gate      instructionGate
	// syntaxCheckDisabled suppresses the post-write Go syntax warning.
	syntaxCheckDisabled bool
}

// SetGuard attaches the session guard: instruction-file patches then require
// human approval in every mode. A nil guard refuses them (fail closed).
func (t *PatchFileTool) SetGuard(g *CommandGuard) { t.guard = g }

// SetSandboxed confines this tool to the sandbox mount root.
func (t *PatchFileTool) SetSandboxed(v bool) { t.sandboxed = v }

// SetFileSafety applies the operator's protected-instruction options.
func (t *PatchFileTool) SetFileSafety(opts FileSafetyOptions) { t.gate = opts.gate() }

// SetSyntaxCheck enables or disables the post-write Go syntax warning.
func (t *PatchFileTool) SetSyntaxCheck(enabled bool) { t.syntaxCheckDisabled = !enabled }

// NewPatchFileTool creates a patch tool rooted at workDir.
func NewPatchFileTool(workDir string) *PatchFileTool { return &PatchFileTool{workDir: workDir} }

// Name implements Tool.
func (t *PatchFileTool) Name() string { return "patch" }

// Description implements Tool.
func (t *PatchFileTool) Description() string {
	return "Edit a text file by replacing an exact old_string with new_string. " +
		"old_string must match exactly once unless replace_all is true. Use enough surrounding context to make the match unique."
}

// ParametersSchema implements Tool.
func (t *PatchFileTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string", "description": "File path (absolute or relative to the workspace)."},
			"old_string":  map[string]any{"type": "string", "description": "Exact text to replace."},
			"new_string":  map[string]any{"type": "string", "description": "Replacement text."},
			"replace_all": map[string]any{"type": "boolean", "description": "Replace every occurrence instead of requiring a unique match."},
		},
		"required":             []string{"path", "old_string", "new_string"},
		"additionalProperties": false,
	}
}

type patchArgs struct {
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

// Execute implements Tool.
func (t *PatchFileTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if t.guard != nil && t.guard.PlanMode() {
		return "", errors.New("patch: approval mode is plan (read-only); describe the change in your plan and let the user switch modes to apply it")
	}
	var args patchArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("patch: invalid arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("patch: path is required")
	}
	if args.OldString == "" {
		return "", errors.New("patch: old_string must not be empty")
	}
	if args.OldString == args.NewString {
		return "", errors.New("patch: old_string and new_string are identical; nothing to do")
	}
	path, err := resolveFileToolPath(args.Path, t.workDir, t.confine, t.sandboxed)
	if err != nil {
		return "", fmt.Errorf("patch: %w", err)
	}
	if err := checkFileSafety(ctx, t.guard, t.gate, "patch", path, args.NewString, t.workDir); err != nil {
		return "", fmt.Errorf("patch: %w", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("patch: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("patch: %s is a directory", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("patch: %w", err)
	}
	if isBinary(data) {
		return "", fmt.Errorf("patch: %s appears to be a binary file", path)
	}
	content := string(data)
	count := strings.Count(content, args.OldString)
	fuzzyRules := ""
	var updated string
	if count == 0 {
		// Exact matching is exhausted; try the conservative line-level
		// fallback (CRLF/LF and trailing whitespace only). It applies only to
		// a unique whole-line candidate and never when several match.
		start, end, rules, candidates, ok := fuzzyPatchMatch(content, args.OldString)
		if candidates >= 2 {
			return "", fmt.Errorf("patch: old_string matched %d times in %s after %s normalization; add more context (no changes made)", candidates, path, rules)
		}
		if !ok {
			return "", fmt.Errorf("patch: old_string was not found in %s (also tried line-ending/trailing-whitespace normalization)", path)
		}
		updated = content[:start] + args.NewString + content[end:]
		fuzzyRules = rules
		count = 1
	} else {
		if !args.ReplaceAll && count > 1 {
			return "", fmt.Errorf("patch: old_string matched %d times in %s; add more context to make it unique or set replace_all", count, path)
		}
		if args.ReplaceAll {
			updated = strings.ReplaceAll(content, args.OldString, args.NewString)
		} else {
			updated = strings.Replace(content, args.OldString, args.NewString, 1)
		}
	}
	if err := checkpointBefore(ctx, path); err != nil {
		return "", fmt.Errorf("patch: checkpoint: %w", err)
	}
	if err := writeFileAtomic(path, []byte(updated), info.Mode().Perm()); err != nil {
		return "", fmt.Errorf("patch: %w", err)
	}
	out := fmt.Sprintf("Patched %s (%d replacement(s))", path, count)
	if fuzzyRules != "" {
		out = fmt.Sprintf("Patched %s (%d replacement(s); fuzzy match: %s)", path, count, fuzzyRules)
	}
	if warning := t.syntaxWarn(ctx, path, updated); warning != "" {
		out += "\n\n" + warning
	}
	return out, nil
}

// syntaxWarn runs the post-write syntax check unless the operator disabled it.
func (t *PatchFileTool) syntaxWarn(ctx context.Context, path, content string) string {
	if t.syntaxCheckDisabled {
		return ""
	}
	return goSyntaxWarning(ctx, path, content)
}

// ---------------------------------------------------------------------------
// search_files
// ---------------------------------------------------------------------------

// SearchFilesTool searches file paths and contents recursively.
type SearchFilesTool struct {
	workDir   string
	confine   bool
	sandboxed bool
}

// NewSearchFilesTool creates a search_files tool rooted at workDir.
func NewSearchFilesTool(workDir string) *SearchFilesTool { return &SearchFilesTool{workDir: workDir} }

// Name implements Tool.
func (t *SearchFilesTool) Name() string { return "search_files" }

// SetSandboxed confines this tool to the sandbox mount root.
func (t *SearchFilesTool) SetSandboxed(v bool) { t.sandboxed = v }

// Description implements Tool.
func (t *SearchFilesTool) Description() string {
	return "Recursively search for files by glob (e.g. \"*.go\") and/or by Go regular expression content. " +
		"Returns matching file paths or matching lines as path:line: text. Skips .git, node_modules, vendor and binary files."
}

// ParametersSchema implements Tool.
func (t *SearchFilesTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string", "description": "Root file or directory to search. Defaults to the workspace."},
			"glob":        map[string]any{"type": "string", "description": "Filename or relative path glob, e.g. \"*.go\" or \"internal/**\"."},
			"pattern":     map[string]any{"type": "string", "description": "Go regular expression matched against each line of file contents."},
			"max_results": map[string]any{"type": "integer", "description": "Maximum number of results (default 50, max 1000)."},
		},
		"additionalProperties": false,
	}
}

// IsReadOnly implements ReadOnlyTool.
func (t *SearchFilesTool) IsReadOnly() bool { return true }

type searchArgs struct {
	Path       string `json:"path"`
	Glob       string `json:"glob"`
	Pattern    string `json:"pattern"`
	MaxResults int    `json:"max_results"`
}

var skippedDirs = map[string]struct{}{
	".git": {}, "node_modules": {}, "vendor": {},
}

// Execute implements Tool.
func (t *SearchFilesTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args searchArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("search_files: invalid arguments: %w", err)
	}
	root := t.workDir
	if strings.TrimSpace(args.Path) != "" {
		resolved, rerr := resolveFileToolPath(args.Path, t.workDir, t.confine, t.sandboxed)
		if rerr != nil {
			return "", fmt.Errorf("search_files: %w", rerr)
		}
		root = resolved
	} else {
		root = workDirOrCurrent(root)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("search_files: %w", err)
	}

	maxResults := args.MaxResults
	if maxResults <= 0 {
		maxResults = defaultSearchLimit
	}
	if maxResults > maxSearchLimit {
		maxResults = maxSearchLimit
	}

	var re *regexp.Regexp
	if args.Pattern != "" {
		re, err = regexp.Compile(args.Pattern)
		if err != nil {
			return "", fmt.Errorf("search_files: invalid pattern: %w", err)
		}
	}

	var results []string
	limitReached := false
	addResult := func(s string) bool {
		if len(results) >= maxResults {
			limitReached = true
			return false
		}
		results = append(results, s)
		return true
	}

	searchOne := func(path, display string) error {
		// Credential stores are denied to read_file and must not leak through
		// a content search either: skip both the path and its lines.
		if credentialDenyReason(path) != "" {
			return nil
		}
		if re == nil {
			addResult(display)
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil // unreadable file: skip quietly
		}
		defer f.Close()
		head := make([]byte, binarySniffLen)
		n, _ := f.Read(head)
		if bytes.IndexByte(head[:n], 0) >= 0 {
			return nil
		}
		if _, err := f.Seek(0, 0); err != nil {
			return nil
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			if lineNo&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			line := scanner.Text()
			if !re.MatchString(line) {
				continue
			}
			text := strings.TrimRight(line, " \t\r")
			if len(text) > maxSearchLineLen {
				text = text[:maxSearchLineLen] + "..."
			}
			if !addResult(fmt.Sprintf("%s:%d: %s", display, lineNo, text)) {
				return nil
			}
		}
		return nil
	}

	matchGlob := func(rel string) bool {
		if args.Glob == "" {
			return true
		}
		slashRel := filepath.ToSlash(rel)
		base := filepath.Base(slashRel)
		if ok, _ := filepath.Match(args.Glob, base); ok {
			return true
		}
		if strings.ContainsAny(args.Glob, `/\`) {
			if ok, _ := filepath.Match(filepath.FromSlash(args.Glob), filepath.FromSlash(slashRel)); ok {
				return true
			}
		}
		return false
	}

	if !info.IsDir() {
		display := filepath.ToSlash(filepath.Base(root))
		if matchGlob(display) {
			if err := searchOne(root, display); err != nil && ctx.Err() != nil {
				return "", fmt.Errorf("search_files: %w", err)
			}
		}
	} else {
		walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if err != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if path != root {
					if _, skip := skippedDirs[strings.ToLower(d.Name())]; skip {
						return fs.SkipDir
					}
				}
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = d.Name()
			}
			if !matchGlob(rel) {
				return nil
			}
			if err := searchOne(path, filepath.ToSlash(rel)); err != nil {
				if ctx.Err() != nil {
					return err
				}
				return nil
			}
			if limitReached {
				return fs.SkipAll
			}
			return nil
		})
		if walkErr != nil {
			return "", fmt.Errorf("search_files: %w", walkErr)
		}
	}

	if len(results) == 0 {
		return "No matches found.", nil
	}
	var b strings.Builder
	for _, r := range results {
		b.WriteString(r)
		b.WriteString("\n")
	}
	if limitReached {
		fmt.Fprintf(&b, "(results limited to %d)\n", maxResults)
	}
	return b.String(), nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// WithWorkDir implements WorkDirAware so delegated children can be re-rooted
// at an isolated worktree.
func (t *ReadFileTool) WithWorkDir(dir string) Tool { return &ReadFileTool{workDir: dir} }

// WithConfinedWorkDir implements ConfinedWorkDirAware: the tool is re-rooted
// and rejects path arguments that resolve outside dir.
func (t *ReadFileTool) WithConfinedWorkDir(dir string) Tool {
	return &ReadFileTool{workDir: dir, confine: true}
}

// WithWorkDir implements WorkDirAware.
func (t *WriteFileTool) WithWorkDir(dir string) Tool {
	return &WriteFileTool{workDir: dir, syntaxCheckDisabled: t.syntaxCheckDisabled}
}

// WithConfinedWorkDir implements ConfinedWorkDirAware.
func (t *WriteFileTool) WithConfinedWorkDir(dir string) Tool {
	return &WriteFileTool{workDir: dir, confine: true, syntaxCheckDisabled: t.syntaxCheckDisabled}
}

// WithWorkDir implements WorkDirAware.
func (t *PatchFileTool) WithWorkDir(dir string) Tool {
	return &PatchFileTool{workDir: dir, syntaxCheckDisabled: t.syntaxCheckDisabled}
}

// WithConfinedWorkDir implements ConfinedWorkDirAware.
func (t *PatchFileTool) WithConfinedWorkDir(dir string) Tool {
	return &PatchFileTool{workDir: dir, confine: true, syntaxCheckDisabled: t.syntaxCheckDisabled}
}

// WithWorkDir implements WorkDirAware.
func (t *SearchFilesTool) WithWorkDir(dir string) Tool { return &SearchFilesTool{workDir: dir} }

// WithConfinedWorkDir implements ConfinedWorkDirAware.
func (t *SearchFilesTool) WithConfinedWorkDir(dir string) Tool {
	return &SearchFilesTool{workDir: dir, confine: true}
}

// resolvePath resolves p against base (or the process CWD when base is empty)
// and cleans the result.
func resolvePath(p, base string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if base == "" {
		base = workDirOrCurrent(base)
	}
	return filepath.Clean(filepath.Join(base, p))
}

// resolveToolPath resolves a tool's path argument. A confined tool (an agent
// isolated to a Git worktree) only accepts relative paths that stay inside
// its root: an absolute path would silently write into the parent repository
// or the host filesystem, defeating the isolation. Symlinked ancestors and
// symlinks at the target are resolved, so they cannot point outside either.
func resolveToolPath(p, base string, confine bool) (string, error) {
	if !confine || base == "" {
		return resolvePath(p, base), nil
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is absolute; this agent is isolated to its worktree and must use paths relative to it", p)
	}
	resolved := filepath.Clean(filepath.Join(base, p))
	realBase, err := evalSymlinksExisting(base)
	if err != nil {
		return "", fmt.Errorf("resolve worktree %q: %w", base, err)
	}
	realTarget, err := evalSymlinksExisting(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", p, err)
	}
	rel, err := filepath.Rel(realBase, realTarget)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q escapes the isolated worktree", p)
	}
	return resolved, nil
}

// resolveSandboxPath resolves p against base and rejects any target that
// escapes base. With sandbox.backend set (Docker), the backend only mounts
// WorkingDir at /workspace; a file tool touching anything outside that mount
// would act on the host while the terminal acts in the container, so the
// mount root becomes the file tools' boundary. Absolute paths that stay
// inside base are allowed (unlike the worktree confinement).
func resolveSandboxPath(p, base string) (string, error) {
	if base == "" {
		base = workDirOrCurrent(base)
	}
	resolved := resolvePath(p, base)
	realBase, err := evalSymlinksExisting(base)
	if err != nil {
		return "", fmt.Errorf("resolve workspace %q: %w", base, err)
	}
	realTarget, err := evalSymlinksExisting(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", p, err)
	}
	rel, err := filepath.Rel(realBase, realTarget)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q is outside the sandbox workspace; only files under %s are reachable when a sandbox backend is configured", p, base)
	}
	return resolved, nil
}

// resolveFileToolPath applies the tool's path policy: sandbox confinement
// (mount root) wins over the subagent worktree confinement.
func resolveFileToolPath(p, base string, confine, sandboxed bool) (string, error) {
	if sandboxed {
		return resolveSandboxPath(p, base)
	}
	return resolveToolPath(p, base, confine)
}

// isBinary sniffs for NUL bytes in the head of the data.
func isBinary(data []byte) bool {
	n := len(data)
	if n > binarySniffLen {
		n = binarySniffLen
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// writeFileAtomic writes data to path using a temp file and rename.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".go-agent-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
