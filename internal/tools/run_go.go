package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// Limits for the run_go tool.
const (
	runGoDefaultTimeout = 30 * time.Second
	runGoMaxTimeout     = 120 * time.Second
	runGoMaxOutput      = maxSpillableToolOutput
	runGoKillGrace      = 5 * time.Second
	runGoGoMod          = "module script\n\ngo 1.21\n"
	runGoTempPrefix     = "go-agent-rungo-"
)

// RunGoTool compiles and runs a small Go program in a throwaway module. It is
// the preferred scripting tool: type-checked at compile time, fast under a
// warm GOCACHE, and runnable on every platform the agent supports.
type RunGoTool struct {
	workDir string
	guard   *CommandGuard
	backend ExecBackend
	// bridgeTools is the script bridge allow-list snapshot. nil disables the
	// bridge (no env vars, no stub injection). See SetScriptBridge.
	bridgeTools map[string]Tool
	// bridgeNetwork is true when the operator opted in to exposing the web
	// tools through the bridge; scripts that reference agentBridge are then
	// dangerous and need approval.
	bridgeNetwork bool
	// env supplies the runtime environment for local `go run` processes. Nil
	// means the bare process environment (still secret-scrubbed).
	env EnvResolver
}

// SetEnv supplies the runtime environment for locally spawned scripts (the
// home's .env plus the process environment). Secret-named variables are still
// scrubbed from the child regardless.
func (t *RunGoTool) SetEnv(env EnvResolver) { t.env = env }

// HasGoToolchain reports whether a "go" binary is available on PATH.
func HasGoToolchain() bool {
	_, err := exec.LookPath("go")
	return err == nil
}

// NewRunGoTool creates a run_go tool rooted at workDir. A nil guard uses
// deny-dangerous mode, matching the other execution tools.
func NewRunGoTool(workDir string, guard *CommandGuard) *RunGoTool {
	if guard == nil {
		guard = NewCommandGuard(ApprovalDenyDangerous, nil)
	}
	return &RunGoTool{workDir: workDir, guard: guard}
}

// SetBackend routes script execution through b (for example a Docker sandbox).
// When b is nil the script runs directly on the host.
func (t *RunGoTool) SetBackend(b ExecBackend) { t.backend = b }

// WithWorkDir implements WorkDirAware for delegated children in a worktree.
// The bridge snapshot is re-rooted with the same mechanics so a child's
// run_go cannot reach the parent workspace through agentBridge.
func (t *RunGoTool) WithWorkDir(dir string) Tool {
	copy := *t
	copy.workDir = dir
	copy.bridgeTools = cloneBridgeTools(t.bridgeTools, dir, false)
	return &copy
}

// WithConfinedWorkDir implements ConfinedWorkDirAware: an isolated child's
// script bridge is rebuilt from confined tool clones.
func (t *RunGoTool) WithConfinedWorkDir(dir string) Tool {
	copy := *t
	copy.workDir = dir
	copy.bridgeTools = cloneBridgeTools(t.bridgeTools, dir, true)
	return &copy
}

// Name implements Tool.
func (t *RunGoTool) Name() string { return "run_go" }

// Description implements Tool.
func (t *RunGoTool) Description() string {
	desc := "Run a short Go program and return its output, exit code and duration. " +
		"Pass complete package main Go source code, including any imports; fragments without a package clause are " +
		"wrapped in package main / func main() automatically. Use this for computation, JSON/CSV/text transformation " +
		"and batch processing instead of ad-hoc Python scripts. The program runs in a temporary module; relative " +
		"paths resolve against working_dir. Output is capped at 32KB and timed out at 120s."
	if t.bridgeEnabled() {
		// Advertise only the helpers actually in this tool's bridge snapshot:
		// a delegated child narrowed to read_file must not be told SearchFiles
		// exists (and vice versa).
		readFile := t.bridgeTools["read_file"] != nil
		searchFiles := t.bridgeTools["search_files"] != nil
		switch {
		case readFile && searchFiles:
			desc += " Inside the program, agentBridge.ReadFile(path) and agentBridge.SearchFiles(pattern, glob) return " +
				"the same results as the read_file and search_files tools (read-only: no writes, no shell, no other tools). " +
				"Use this when a batch task can be fully described from what you already know: one script can replace " +
				"several dependent read/search turns, typically k -> 2-4 model turns instead of k round trips. " +
				"Do not script exploratory work where each next step depends on what you just read."
		case readFile:
			desc += " Inside the program, agentBridge.ReadFile(path) returns the same result as the read_file tool " +
				"(read-only: no writes, no shell, no other tools). Use this when a batch task can be fully described " +
				"from what you already know: one script can replace several read turns, typically k -> 2-4 model turns " +
				"instead of k round trips. Do not script exploratory work where each next step depends on what you just read."
		case searchFiles:
			desc += " Inside the program, agentBridge.SearchFiles(pattern, glob) returns the same results as the " +
				"search_files tool (read-only: no writes, no shell, no other tools). Use this when a batch task can be " +
				"fully described from what you already know: one script can replace several search turns, typically " +
				"k -> 2-4 model turns instead of k round trips. Do not script exploratory work where each next step " +
				"depends on what you just read."
		}
		if t.bridgeNetwork {
			var web []string
			if t.bridgeTools["web_search"] != nil {
				web = append(web, "agentBridge.WebSearch(query)")
			}
			if t.bridgeTools["web_extract"] != nil {
				web = append(web, "agentBridge.WebExtract(url)")
			}
			if len(web) > 0 {
				verb := "are also available"
				if len(web) == 1 {
					verb = "is also available"
				}
				desc += " " + strings.Join(web, " and ") + " " + verb + "; a script that " +
					"references agentBridge then requires approval because it can reach the network."
			}
		}
	}
	return desc
}

// ParametersSchema implements Tool.
func (t *RunGoTool) ParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"code": map[string]any{
				"type":        "string",
				"description": "Go source to run. Prefer a complete `package main` program with imports and func main(); a bare function body is wrapped automatically.",
			},
			"args": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional command-line arguments exposed to the program via os.Args.",
			},
			"working_dir": map[string]any{
				"type":        "string",
				"description": "Directory to run the program in. Defaults to the agent workspace directory.",
			},
			"timeout_seconds": map[string]any{
				"type":        "integer",
				"description": "Timeout in seconds (default 30, maximum 120).",
			},
		},
		"required":             []string{"code"},
		"additionalProperties": false,
	}
}

type runGoArgs struct {
	Code           string   `json:"code"`
	Args           []string `json:"args"`
	WorkingDir     string   `json:"working_dir"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

// Go risk categories understood by security.allow_go_risks. A category is
// only ever consulted for sources the classifier already marks dangerous.
const (
	// GoRiskFileWrite covers file creation, mutation, rename, permission and
	// link changes (os.WriteFile, os.OpenFile, os.Create, os.Rename, ...).
	GoRiskFileWrite = "file-write"
	// GoRiskFileDelete covers deletions (os.Remove, os.RemoveAll).
	GoRiskFileDelete = "file-delete"
	// GoRiskProcessExec covers spawning processes (os/exec, os.StartProcess,
	// Command, Kill).
	GoRiskProcessExec = "process-exec"
	// GoRiskNetwork covers network imports (net, net/http, net/netip) and the
	// network-enabled script bridge.
	GoRiskNetwork = "network"
	// GoRiskUnsafe covers raw system access and scan obfuscation: syscall,
	// unsafe, cgo, plugin, os/signal, x/sys and dot imports.
	GoRiskUnsafe = "unsafe"
)

// goRiskRule names the risk category and reason for one dangerous import or
// selector.
type goRiskRule struct {
	risk   string
	reason string
}

var dangerousGoImports = map[string]goRiskRule{
	"os/exec":                  {GoRiskProcessExec, "external process execution (os/exec)"},
	"syscall":                  {GoRiskUnsafe, "raw system calls (syscall)"},
	"unsafe":                   {GoRiskUnsafe, "unsafe memory manipulation (unsafe)"},
	"C":                        {GoRiskUnsafe, "cgo native execution (import \"C\")"},
	"plugin":                   {GoRiskUnsafe, "dynamic plugin loading (plugin)"},
	"net":                      {GoRiskNetwork, "direct network access (net)"},
	"net/http":                 {GoRiskNetwork, "HTTP network access (net/http)"},
	"net/netip":                {GoRiskNetwork, "network access (net/netip)"},
	"os/signal":                {GoRiskUnsafe, "signal manipulation (os/signal)"},
	"golang.org/x/sys/unix":    {GoRiskUnsafe, "raw system calls (x/sys/unix)"},
	"golang.org/x/sys/windows": {GoRiskUnsafe, "raw system calls (x/sys/windows)"},
}

var dangerousGoSelectors = map[string]goRiskRule{
	"StartProcess":   {GoRiskProcessExec, "external process execution (StartProcess)"},
	"RemoveAll":      {GoRiskFileDelete, "recursive file deletion (RemoveAll)"},
	"Remove":         {GoRiskFileDelete, "file deletion (Remove)"},
	"WriteFile":      {GoRiskFileWrite, "file write (WriteFile)"},
	"OpenFile":       {GoRiskFileWrite, "file mutation (OpenFile)"},
	"Create":         {GoRiskFileWrite, "file creation/truncation (Create)"},
	"CreateTemp":     {GoRiskFileWrite, "file creation (CreateTemp)"},
	"Truncate":       {GoRiskFileWrite, "file truncation (Truncate)"},
	"Rename":         {GoRiskFileWrite, "file rename/overwrite (Rename)"},
	"Chmod":          {GoRiskFileWrite, "permission change (Chmod)"},
	"Chown":          {GoRiskFileWrite, "ownership change (Chown)"},
	"Symlink":        {GoRiskFileWrite, "symlink creation (Symlink)"},
	"Link":           {GoRiskFileWrite, "hardlink creation (Link)"},
	"Command":        {GoRiskProcessExec, "external process execution (Command)"},
	"CommandContext": {GoRiskProcessExec, "external process execution (CommandContext)"},
	"Kill":           {GoRiskProcessExec, "process kill (Kill)"},
}

// goRiskOrder fixes the emission order of risk categories so approval logs,
// tests and config comparisons are deterministic.
var goRiskOrder = []string{GoRiskFileWrite, GoRiskFileDelete, GoRiskProcessExec, GoRiskNetwork, GoRiskUnsafe}

// ClassifyGoCode inspects Go source using go/parser + go/ast (with directive
// and string fallback on unparseable fragments) to detect high-risk operations
// regardless of package aliases, dot imports, or raw-string imports.
func ClassifyGoCode(code string) (dangerous bool, reason string) {
	dangerous, reason, _ = classifyGoCodeRisks(code)
	return dangerous, reason
}

// classifyGoCodeRisks is ClassifyGoCode plus the full set of risk categories
// present in the source, in goRiskOrder. The set is complete rather than
// first-match: a script that both writes and deletes a file reports both, so
// security.allow_go_risks can never approve the write while the deletion
// rides along. reason keeps the old first-match wording for prompts.
func classifyGoCodeRisks(code string) (dangerous bool, reason string, risks []string) {
	riskSet := make(map[string]struct{}, len(goRiskOrder))
	add := func(risk, why string) {
		if _, seen := riskSet[risk]; seen {
			return
		}
		riskSet[risk] = struct{}{}
		if reason == "" {
			reason = why
		}
	}

	if strings.Contains(code, "//go:linkname") || strings.Contains(code, "#cgo") {
		add(GoRiskUnsafe, "compiler/cgo directive")
	}
	src := wrapGoSource(code)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		// Unparseable code: fall back to a conservative substring scan.
		for pkg, rule := range dangerousGoImports {
			if strings.Contains(code, pkg) {
				add(rule.risk, rule.reason)
			}
		}
		if strings.Contains(code, "import .") {
			add(GoRiskUnsafe, "dot import hides package calls from the safety scan")
		}
		if strings.Contains(code, "StartProcess") {
			add(GoRiskProcessExec, "potentially dangerous Go operation (StartProcess)")
		}
		if strings.Contains(code, "RemoveAll") {
			add(GoRiskFileDelete, "potentially dangerous Go operation (RemoveAll)")
		} else if strings.Contains(code, "Remove") {
			add(GoRiskFileDelete, "potentially dangerous Go operation (Remove)")
		}
		if strings.Contains(code, "Command") {
			add(GoRiskProcessExec, "potentially dangerous Go operation (Command)")
		}
		if strings.Contains(code, "syscall.") {
			add(GoRiskUnsafe, "potentially dangerous Go operation (syscall)")
		}
		return reportRisks(riskSet, reason)
	}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:linkname") || strings.Contains(c.Text, "#cgo") {
				add(GoRiskUnsafe, "compiler/cgo directive")
			}
		}
	}
	for _, imp := range file.Imports {
		pkgPath, uerr := strconv.Unquote(imp.Path.Value)
		if uerr != nil {
			continue
		}
		// A dot import drops the package qualifier from every call, so
		// "import . \"os\"" turns os.RemoveAll into a bare RemoveAll that the
		// selector scan cannot see. There is no legitimate reason for a
		// one-off snippet to obfuscate its calls; refuse them all.
		if imp.Name != nil && imp.Name.Name == "." {
			add(GoRiskUnsafe, "dot import ("+pkgPath+") hides package calls from the safety scan")
		}
		if rule, bad := dangerousGoImports[pkgPath]; bad {
			add(rule.risk, rule.reason)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok {
			switch ident.Name {
			case "syscall", "unsafe", "C":
				add(GoRiskUnsafe, fmt.Sprintf("raw system/unsafe call (%s.%s)", ident.Name, sel.Sel.Name))
				return true
			}
		}
		if rule, bad := dangerousGoSelectors[sel.Sel.Name]; bad {
			add(rule.risk, rule.reason)
		}
		return true
	})
	return reportRisks(riskSet, reason)
}

// reportRisks renders the collected set in goRiskOrder.
func reportRisks(riskSet map[string]struct{}, reason string) (bool, string, []string) {
	if len(riskSet) == 0 {
		return false, "", nil
	}
	risks := make([]string, 0, len(riskSet))
	for _, risk := range goRiskOrder {
		if _, ok := riskSet[risk]; ok {
			risks = append(risks, risk)
		}
	}
	return true, reason, risks
}

// appendRisk adds risk to risks (kept in goRiskOrder) when absent.
func appendRisk(risks []string, risk string) []string {
	for _, existing := range risks {
		if existing == risk {
			return risks
		}
	}
	out := append(risks, risk)
	slices.SortFunc(out, func(a, b string) int { return riskRank(a) - riskRank(b) })
	return out
}

func riskRank(risk string) int {
	for i, known := range goRiskOrder {
		if known == risk {
			return i
		}
	}
	return len(goRiskOrder)
}

// wrapGoSource normalizes code into a compilable package main file.
func wrapGoSource(code string) string {
	trimmed := strings.TrimSpace(code)
	if strings.HasPrefix(trimmed, "package ") {
		return code
	}
	if strings.Contains(code, "func main(") {
		return "package main\n\n" + code
	}
	return "package main\n\nfunc main() {\n" + code + "\n}\n"
}

// runGoApprovalKey derives the session-approval cache key. A non-empty surface
// marker ("rpc0", "rpc1:<tools>") is mixed in for bridge scripts so an approval
// for the same source without the bridge cannot be reused with bridge tools.
func runGoApprovalKey(dir, surface, code string) string {
	material := dir + "\x00" + code
	if surface != "" {
		material = dir + "\x00" + surface + "\x00" + code
	}
	sum := sha256.Sum256([]byte(material))
	return "run_go:" + hex.EncodeToString(sum[:])
}

// normalizeGoSource canonicalizes script source for security.allow_go_code
// hashing: CRLF/CR become LF and outer whitespace is trimmed, so a file signed
// on Windows and the same source pasted by the model hash identically. Any
// other edit changes the digest.
func normalizeGoSource(source string) string {
	source = strings.ReplaceAll(source, "\r\n", "\n")
	source = strings.ReplaceAll(source, "\r", "\n")
	return strings.TrimSpace(source)
}

// GoCodeHash returns the canonical security.allow_go_code digest of source:
// "sha256:<lowercase hex>" over the normalized source. `go-agent security
// allow-code` prints the same value for a file.
func GoCodeHash(source string) string {
	sum := sha256.Sum256([]byte(normalizeGoSource(source)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CanonicalGoCodeHash normalizes one security.allow_go_code entry: case-
// insensitive, the "sha256:" prefix is required, and the rest must be 64 hex
// characters. Globs are deliberately unsupported — a digest pins one exact
// source. It returns "" for anything else.
func CanonicalGoCodeHash(entry string) string {
	entry = strings.ToLower(strings.TrimSpace(entry))
	hexPart, ok := strings.CutPrefix(entry, "sha256:")
	if !ok || len(hexPart) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return ""
	}
	return "sha256:" + hexPart
}

// codeSummary renders a compact one-line description of code for approval
// prompts.
func codeSummary(code string) string {
	first := strings.TrimSpace(code)
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = strings.TrimSpace(first[:i])
	}
	const max = 80
	if len(first) > max {
		first = first[:max] + "…"
	}
	if first == "" {
		return "(empty)"
	}
	return first
}

// Execute implements Tool.
func (t *RunGoTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var args runGoArgs
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("run_go: invalid arguments: %w", err)
		}
	}
	if strings.TrimSpace(args.Code) == "" {
		return "", errors.New("run_go: code is required")
	}
	if strings.ContainsAny(args.Code, "\x00") {
		return "", errors.New("run_go: code must not contain NUL bytes")
	}
	for _, a := range args.Args {
		if strings.ContainsAny(a, "\x00") {
			return "", errors.New("run_go: args must not contain NUL bytes")
		}
	}
	// Defense in depth: the registry already omits run_go when the backend does
	// not see the host workspace, because the script is staged locally and the
	// loopback bridge is unreachable from a remote host.
	if t.backend != nil && !BackendSeesHostWorkspace(t.backend) {
		return "", errors.New("run_go: unavailable under this execution backend (the script cannot be staged on the remote host)")
	}

	dir := args.WorkingDir
	if dir == "" {
		dir = t.workDir
	} else if !filepath.IsAbs(dir) && t.workDir != "" {
		dir = filepath.Join(t.workDir, dir)
	}
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	if t.backend != nil && t.workDir != "" && dir != "" {
		if err := ensureDirWithinWorkspace(t.workDir, dir); err != nil {
			return "", fmt.Errorf("run_go: %w", err)
		}
	}

	wrapped := wrapGoSource(args.Code)
	bridgeScript, surface, bridgeToolNames := t.bridgePlan(wrapped)

	dangerous, reason, risks := classifyGoCodeRisks(args.Code)
	// The classifier only ever sees the model's source. The generated stub
	// imports net/http, so scanning it would mark every bridge script
	// dangerous. A network-enabled bridge is dangerous on its own: the script
	// gains a network channel the classifier cannot inspect.
	if bridgeScript && t.bridgeNetwork {
		if !dangerous {
			dangerous = true
			reason = "script bridge exposes web_search/web_extract (network access)"
		}
		risks = appendRisk(risks, GoRiskNetwork)
	}
	if t.guard != nil {
		// Key session allowlist by SHA-256 of full source + dir so two scripts
		// sharing the first line ("package main") can never collide. A bridge
		// script adds its surface marker so an approval granted for the same
		// code without the bridge is never reused with bridge tools attached.
		cacheKey := runGoApprovalKey(dir, surface, args.Code)
		// The prompt shows the script itself; codeSummary alone is always
		// "package main" and tells the reviewer nothing.
		detail := args.Code
		if len(args.Args) > 0 {
			detail = "args: " + strings.Join(args.Args, " ") + "\n\n" + detail
		}
		if bridgeScript {
			detail = bridgeApprovalLine(bridgeToolNames, t.bridgeNetwork) + "\n\n" + detail
		}
		if err := t.guard.CheckClassifiedKeyedSource(ctx, cacheKey, "run_go: "+codeSummary(args.Code), detail, dir, dangerous, reason, SourceApproval{Hash: GoCodeHash(args.Code), Risks: risks}); err != nil {
			return "", err
		}
	}

	timeout := runGoDefaultTimeout
	if args.TimeoutSeconds > 0 {
		maxSecs := int(runGoMaxTimeout / time.Second)
		if args.TimeoutSeconds >= maxSecs {
			timeout = runGoMaxTimeout
		} else {
			timeout = time.Duration(args.TimeoutSeconds) * time.Second
		}
	}
	if timeout <= 0 {
		timeout = runGoDefaultTimeout
	}

	scratchBase := runGoScratchBase()
	if t.backend != nil && dir != "" {
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			// Stage inside the mounted workspace so container backends (which mount
			// WorkingDir at /workspace) can see and compile the script module.
			scratchBase = dir
		}
	}
	tmpDir, err := os.MkdirTemp(scratchBase, "."+runGoTempPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("run_go: create temp dir: %w", err)
	}
	defer removeAllRetry(tmpDir)

	mainPath := filepath.Join(tmpDir, "main.go")
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(runGoGoMod), 0o600); err != nil {
		return "", fmt.Errorf("run_go: write go.mod: %w", err)
	}
	if err := os.WriteFile(mainPath, []byte(wrapped), 0o600); err != nil {
		return "", fmt.Errorf("run_go: write main.go: %w", err)
	}

	// The bridge is started only after the approval gate and closes when this
	// Execute call returns (normal exit, timeout, cancel or kill), which
	// cancels any in-flight tool call before the listener shuts down.
	var bridge *scriptBridge
	files := []string{mainPath}
	var extraEnv []string
	if bridgeScript {
		if started, startErr := t.startScriptBridge(ctx); startErr == nil {
			bridge = started
			defer bridge.close()
		}
		stubURL, stubToken := "", ""
		if bridge != nil {
			stubURL, stubToken = bridge.url, bridge.token
			extraEnv = bridge.env()
		}
		stubPath := filepath.Join(tmpDir, bridgeStubFile)
		stub := buildScriptBridgeStub(stubURL, stubToken, bridgeToolNames)
		if err := os.WriteFile(stubPath, []byte(stub), 0o600); err != nil {
			return "", fmt.Errorf("run_go: write bridge stub: %w", err)
		}
		files = append(files, stubPath)
	}

	if t.backend != nil {
		return t.executeBackend(ctx, tmpDir, mainPath, args.Args, dir, timeout)
	}
	return t.executeLocal(ctx, files, args.Args, dir, timeout, extraEnv)
}

func removeAllRetry(path string) {
	for i := 0; i < 4; i++ {
		if err := os.RemoveAll(path); err == nil || os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runGoScratchBase() string {
	dir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	sub := filepath.Join(dir, "go-agent", "rungo")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		return ""
	}
	return sub
}

// scrubbedEnv returns base (the process environment when nil) without
// secret-named variables.
func scrubbedEnv(base []string) []string {
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		isSecret := false
		for _, marker := range []string{"API_KEY", "SECRET", "TOKEN", "PASSWORD", "PASSWD", "PRIVATE_KEY", "AUTH_KEY", "ACCESS_KEY"} {
			if strings.Contains(upper, marker) {
				isSecret = true
				break
			}
		}
		if !isSecret {
			out = append(out, kv)
		}
	}
	return out
}

// executeLocal runs `go run` directly on the host with credential env vars
// scrubbed while keeping GOCACHE warm. scriptFiles are compiled as one package
// (main.go plus the generated bridge stub when present); extraEnv is appended
// after scrubbing so bridge variables survive while host secrets never do.
func (t *RunGoTool) executeLocal(ctx context.Context, scriptFiles []string, scriptArgs []string, dir string, timeout time.Duration, extraEnv []string) (string, error) {
	cmdArgs := append([]string{"run"}, scriptFiles...)
	cmdArgs = append(cmdArgs, scriptArgs...)
	cmd := exec.Command("go", cmdArgs...)
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Env = append(scrubbedEnv(envChild(t.env)), extraEnv...)
	out := newBoundedBuffer(runGoMaxOutput)
	cmd.Stdout = out
	cmd.Stderr = out
	setProcAttr(cmd)

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("run_go: failed to start go: %w (is the Go toolchain installed?)", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var runErr error
	var timedOut, canceled bool
	select {
	case runErr = <-done:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		canceled = errors.Is(runCtx.Err(), context.Canceled)
		killProcessTree(cmd)
		select {
		case runErr = <-done:
		case <-time.After(runGoKillGrace):
			runErr = errors.New("go process did not exit after kill")
		}
	}
	duration := time.Since(start)

	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	} else if runErr != nil {
		exitCode = -1
	}

	res := ExecResult{Output: out.String(), ExitCode: exitCode, Duration: duration, TimedOut: timedOut}
	text := runGoResultText(res, timeout, timedOut, canceled)

	switch {
	case timedOut:
		return text, fmt.Errorf("run_go: script timed out after %s", timeout)
	case canceled:
		if ctx.Err() != nil {
			return text, fmt.Errorf("run_go: script canceled: %w", ctx.Err())
		}
		return text, fmt.Errorf("run_go: script aborted: %w", runCtx.Err())
	case exitCode == -1 && runErr != nil:
		return text, fmt.Errorf("run_go: %w", runErr)
	}
	return text, nil
}

// executeBackend runs the script through an ExecBackend (for example Docker).
// When the scratch module was staged under dir, the container sees it at
// /workspace/<basename>/main.go and compiles into an exec-capable tmp dir under
// that mount so --read-only --tmpfs /tmp:noexec containers can run `go run`.
func (t *RunGoTool) executeBackend(ctx context.Context, tmpDir, mainPath string, scriptArgs []string, dir string, timeout time.Duration) (string, error) {
	runMain := mainPath
	envPrefix := ""
	if dir != "" && filepath.Dir(tmpDir) == dir {
		relDir := filepath.Base(tmpDir)
		containerDir := path.Join("/workspace", relDir)
		runMain = path.Join(containerDir, "main.go")
		// Provide exec-capable GOTMPDIR and writable GOCACHE under the mount.
		tmpSub := filepath.Join(tmpDir, ".gotmp")
		cacheSub := filepath.Join(tmpDir, ".gocache")
		_ = os.MkdirAll(tmpSub, 0o700)
		_ = os.MkdirAll(cacheSub, 0o700)
		envPrefix = fmt.Sprintf("GOTMPDIR=%s GOCACHE=%s ",
			quoteShellArg(path.Join(containerDir, ".gotmp")),
			quoteShellArg(path.Join(containerDir, ".gocache")))
	}
	parts := []string{"go", "run", quoteShellArg(runMain)}
	for _, a := range scriptArgs {
		parts = append(parts, quoteShellArg(a))
	}
	res, err := t.backend.Execute(ctx, ExecRequest{
		Command:    envPrefix + strings.Join(parts, " "),
		WorkingDir: dir,
		Timeout:    timeout,
	})
	canceled := err != nil && !res.TimedOut && ctx.Err() != nil
	text := runGoResultText(res, timeout, res.TimedOut, canceled)
	switch {
	case res.TimedOut:
		return text, fmt.Errorf("run_go: script timed out after %s", timeout)
	case canceled:
		return text, fmt.Errorf("run_go: script canceled: %w", ctx.Err())
	case err != nil:
		return text, fmt.Errorf("run_go: %w", err)
	}
	return text, nil
}

// runGoResultText formats an execution result the same way for host and
// sandbox runs, redacting credentials before the text enters the transcript.
func runGoResultText(res ExecResult, timeout time.Duration, timedOut, canceled bool) string {
	output := redact.Redact(res.Output)
	var b strings.Builder
	switch {
	case timedOut:
		fmt.Fprintf(&b, "status: timed out after %s (process tree killed)\n", timeout)
	case canceled:
		b.WriteString("status: canceled (process tree killed)\n")
	case res.ExitCode == -1:
		b.WriteString("status: failed to run\n")
	default:
		fmt.Fprintf(&b, "status: exited with code %d\n", res.ExitCode)
	}
	fmt.Fprintf(&b, "duration: %s\n", res.Duration.Round(time.Millisecond))
	b.WriteString("output:\n")
	b.WriteString(output)
	if output != "" && !strings.HasSuffix(output, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// quoteShellArg strictly POSIX single-quotes s so neither $(...), backticks,
// $VAR, newlines, nor trailing backslashes can ever be interpreted by sh -c.
func quoteShellArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
