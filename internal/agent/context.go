package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// localContextNames are the per-directory files checked when a read reaches a
// subdirectory. The startup discovery in prompt.go covers the workspace root
// and its ancestors; these cover directories below it.
var localContextNames = []string{".go-agent.md", "AGENTS.md"}

// Injected local-instructions messages use a fixed header. The format is parsed
// back when a session resumes (restoreInjectedContexts) and when compression
// identifies messages it must keep (isLocalContextMessage), so keep it stable.
const (
	localContextHeaderPrefix = "[Local project instructions from "
	localContextHeaderSuffix = " — apply them to files in that directory and below.]"
)

// localContextPath extracts the workspace-relative path recorded in an
// injected local-instructions message.
func localContextPath(m *store.Message) (string, bool) {
	if m == nil || m.Role != "system" || !strings.HasPrefix(m.Content, localContextHeaderPrefix) {
		return "", false
	}
	rest := m.Content[len(localContextHeaderPrefix):]
	end := strings.Index(rest, localContextHeaderSuffix)
	if end < 0 {
		return "", false
	}
	rel := strings.TrimSpace(rest[:end])
	if rel == "" {
		return "", false
	}
	return rel, true
}

// isLocalContextMessage reports whether m is an injected local-instructions
// system message. Matching by prefix alone also protects messages whose path
// cannot be parsed.
func isLocalContextMessage(m *store.Message) bool {
	return m != nil && m.Role == "system" && strings.HasPrefix(m.Content, localContextHeaderPrefix)
}

// localContextMessage builds the system message that carries one directory's
// local project instructions. resume and compression parse the header back, so
// it must stay in sync with localContextPath.
func localContextMessage(sessionID, rel, content string) *store.Message {
	return &store.Message{
		SessionID: sessionID,
		Role:      "system",
		Content:   fmt.Sprintf("%s%s%s\n\n%s", localContextHeaderPrefix, rel, localContextHeaderSuffix, content),
	}
}

// restoreInjectedContexts rebuilds the per-session injected set from history,
// so a resumed session never appends a second copy of instructions its context
// already carries. Injected messages that compression has since removed from
// the active history are re-injected (once, from the file's current content),
// because a resumed session would otherwise lose the project context it
// started with. Compressed copies count as known by their path only after a
// successful re-injection: a deleted file or a failed write leaves the
// directory unregistered, so a later read can still inject a lower-priority
// sibling (AGENTS.md after .go-agent.md) or retry the write.
func (r *SessionRunner) restoreInjectedContexts(ctx context.Context) {
	root, ok := workspaceRoot(r.cfg.WorkingDir)
	if !ok {
		return
	}
	msgs, err := r.cfg.Store.GetAllMessages(ctx, r.session.ID)
	if err != nil {
		return
	}
	active := make(map[string]bool)
	var missing []string
	for _, m := range msgs {
		rel, ok := localContextPath(m)
		if !ok {
			continue
		}
		if m.IsCompressed {
			missing = append(missing, rel)
			continue
		}
		path := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		r.injectedContexts[path] = true
		active[path] = true
	}
	// Root-to-leaf means ancestor directories before their descendants, so the
	// most specific instructions come last. Sorting whole paths is not the same
	// thing: "pkg/2024/AGENTS.md" sorts before "pkg/AGENTS.md" byte-wise and
	// would invert precedence, so shallower paths go first.
	sort.Slice(missing, func(i, j int) bool {
		di, dj := strings.Count(missing[i], "/"), strings.Count(missing[j], "/")
		if di != dj {
			return di < dj
		}
		return missing[i] < missing[j]
	})
	for _, rel := range missing {
		path := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		if active[path] {
			continue
		}
		content := readContextFile(path)
		if content == "" {
			continue
		}
		if err := r.cfg.Store.AppendMessage(ctx, localContextMessage(r.session.ID, rel, content)); err != nil {
			continue
		}
		r.injectedContexts[path] = true
		active[path] = true
	}
}

// injectLocalContext appends a system message for each not-yet-injected local
// project instruction file found between the workspace root and the directory
// of every file successfully read in this tool batch. Each file is injected
// once per session, in root-to-leaf order, so the most specific instructions
// come last.
func (r *SessionRunner) injectLocalContext(ctx context.Context, calls []llm.ToolCall, outs []toolOutcome, sink EventSink) {
	root, ok := workspaceRoot(r.cfg.WorkingDir)
	if !ok {
		return
	}
	for i, call := range calls {
		if call.Name != "read_file" || i >= len(outs) || outs[i].err != nil {
			continue
		}
		var args struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || strings.TrimSpace(args.Path) == "" {
			continue
		}
		file := args.Path
		if !filepath.IsAbs(file) {
			file = filepath.Join(root, file)
		}
		file = filepath.Clean(file)
		if !pathWithin(root, file) {
			continue
		}
		for _, dir := range contextDirs(root, filepath.Dir(file)) {
			for _, name := range localContextNames {
				path := filepath.Join(dir, name)
				if r.injectedContexts[path] {
					break
				}
				content := readContextFile(path)
				if content == "" {
					continue
				}
				rel, err := filepath.Rel(root, path)
				if err != nil {
					rel = path
				}
				rel = filepath.ToSlash(rel)
				msg := localContextMessage(r.session.ID, rel, content)
				if err := r.cfg.Store.AppendMessage(ctx, msg); err != nil {
					emit(sink, Event{Type: EventNotice, Text: "local context injection skipped: " + err.Error()})
					return
				}
				r.injectedContexts[path] = true
				emit(sink, Event{Type: EventNotice, Text: "loaded local project instructions: " + rel})
				break
			}
		}
	}
}

// workspaceRoot returns the absolute workspace directory, falling back to the
// process working directory when the runner has no explicit WorkingDir.
func workspaceRoot(workingDir string) (string, bool) {
	dir := strings.TrimSpace(workingDir)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	return filepath.Clean(abs), true
}

// pathWithin reports whether path is root itself or lies below it.
func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// contextDirs lists dir and its ancestors up to (but excluding) root, ordered
// root-first. Directories outside root yield an empty list.
func contextDirs(root, dir string) []string {
	var dirs []string
	for d := filepath.Clean(dir); d != root && pathWithin(root, d); d = filepath.Dir(d) {
		dirs = append(dirs, d)
		if parent := filepath.Dir(d); parent == d {
			break
		}
	}
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}
	return dirs
}
