package tools

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"strings"
	"sync"
)

// ApprovalMode controls how CommandGuard treats commands.
type ApprovalMode string

const (
	// ApprovalAsk runs safe commands immediately and asks the approval
	// handler about commands classified as dangerous.
	ApprovalAsk ApprovalMode = "ask"
	// ApprovalAskAll asks the approval handler about every command, safe or
	// dangerous.
	ApprovalAskAll ApprovalMode = "ask-all"
	// ApprovalYOLO allows every command without asking.
	ApprovalYOLO ApprovalMode = "yolo"
	// ApprovalDenyDangerous allows ordinary commands but refuses ones that
	// match the dangerous-command classifier.
	ApprovalDenyDangerous ApprovalMode = "deny-dangerous"
	// ApprovalPlan is read-only planning: the agent may inspect the workspace
	// (file reads, searches and a small allowlist of read-only shell
	// commands) but cannot modify files or run anything with side effects.
	// The runner also tells the model it is planning and to finish its turn
	// with a plan. The user switches back to another mode to execute.
	ApprovalPlan ApprovalMode = "plan"
)

// ApprovalDecision is the answer returned by an ApprovalHandler.
type ApprovalDecision string

const (
	// DecisionAllowOnce allows this single invocation.
	DecisionAllowOnce ApprovalDecision = "allow-once"
	// DecisionAllowSession allows this exact command for the rest of the
	// process session without asking again.
	DecisionAllowSession ApprovalDecision = "allow-session"
	// DecisionAllowAlways switches the guard to ApprovalYOLO: this and every
	// later command run without asking. It is the button form of /yolo.
	DecisionAllowAlways ApprovalDecision = "allow-always"
	// DecisionDeny refuses the command.
	DecisionDeny ApprovalDecision = "deny"
)

// ApprovalRequest describes a command awaiting user approval.
type ApprovalRequest struct {
	ID         string
	Command    string
	Reason     string
	WorkingDir string
	// Detail is display-only content for the prompt (for run_go, the full
	// source and arguments). It never appears in refusal errors or cache keys.
	Detail string
}

// ApprovalHandler asks a human (or policy) whether a command may run.
type ApprovalHandler interface {
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// ApprovalFunc adapts a function to ApprovalHandler.
type ApprovalFunc func(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)

// RequestApproval implements ApprovalHandler.
func (f ApprovalFunc) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	return f(ctx, req)
}

type dangerRule struct {
	re     *regexp.Regexp
	reason string
}

// NetworkCommandPattern matches commands that reach the network. It backs the
// security.network=off policy: such commands are classified as dangerous so
// "ask" prompts and "deny-dangerous" refuses. Package managers that fetch over
// the network are deliberately absent: refusing go build, npm install or pip
// install would break normal builds, and each of those ultimately runs through
// a binary that still needs to fetch — a guardrail, not a sandbox.
const NetworkCommandPattern = `\b(curl|wget|iwr|irm|invoke-webrequest|invoke-restmethod|nc|ncat|netcat|telnet|ssh|scp|sftp|ftp|ping|tracert|traceroute|nslookup|dig|host|whois|openssl\s+s_client|Test-NetConnection)\b`

var networkCommandRE = regexp.MustCompile(NetworkCommandPattern)

// IsNetworkCommand reports whether cmd reaches the network.
func IsNetworkCommand(cmd string) bool {
	normalized := strings.ToLower(whitespaceRun.ReplaceAllString(strings.TrimSpace(cmd), " "))
	if normalized == "" {
		return false
	}
	return networkCommandRE.MatchString(normalized)
}

// The rules are applied to the lower-cased, whitespace-normalized command.
// Both POSIX shell and Windows cmd/PowerShell syntax are covered. Network
// commands are not listed here: they are classified as dangerous only when the
// guard is told the session's network policy is off (see SetDenyNetwork).
var dangerRules = []dangerRule{
	{regexp.MustCompile(`\brm\s+(-[a-z]+\s+)*-[a-z]*(r[a-z]*f|f[a-z]*r)\b|\brm\s+--recursive\b[^|;&]*--force\b|\brm\s+--force\b[^|;&]*--recursive\b`), "recursive forced delete (rm -rf)"},
	{regexp.MustCompile(`\brm\b[^|;&]*\s-[a-z]*r[a-z]*\b|\brm\b[^|;&]*\s--recursive\b`), "recursive delete (rm -r)"},
	{regexp.MustCompile(`\b(remove-item|del|rd|rmdir|ri|erase)\b[^|;&]*\s-(recurse|r)\b`), "recursive delete (PowerShell -Recurse)"},
	{regexp.MustCompile(`\b(del|erase)\b[^|;&]*\s/(s|f|q)\b`), "recursive/forced delete (del /s)"},
	{regexp.MustCompile(`\b(rd|rmdir)\b[^|;&]*\s/s\b`), "recursive directory delete (rd /s)"},
	{regexp.MustCompile(`\bsudo\b`), "privilege escalation (sudo)"},
	{regexp.MustCompile(`\bsu\s+-|\bsu\s+[a-z]`), "privilege escalation (su)"},
	{regexp.MustCompile(`\brunas\b`), "privilege escalation (runas)"},
	{regexp.MustCompile(`\bstart-process\b[^|;&]*\s-verb\s+runas\b`), "privilege escalation (Start-Process -Verb RunAs)"},
	{regexp.MustCompile(`\b(curl|wget|iwr|invoke-webrequest|irm|invoke-restmethod)\b[^|;&]*\|\s*(?:\S*/)?(sh|bash|zsh|dash|iex|invoke-expression|powershell|pwsh|cmd)\b`), "remote content piped to a shell"},
	{regexp.MustCompile(`\binvoke-expression\b|\biex\b`), "dynamic code execution (Invoke-Expression)"},
	{regexp.MustCompile(`\b(powershell|pwsh)(\.exe)?\b[^|;&]*\s-(encodedcommand|enc|e)\b`), "encoded PowerShell command"},
	{regexp.MustCompile(`\bgit\s+push\b[^|;&]*--force\b|\bgit\s+push\b[^|;&]*\s-f\b`), "destructive git (force push)"},
	{regexp.MustCompile(`\bgit\s+reset\s+--hard\b`), "destructive git (reset --hard)"},
	{regexp.MustCompile(`\bgit\s+clean\b[^|;&]*\s-[a-z]*f`), "destructive git (clean -fd)"},
	{regexp.MustCompile(`\bmkfs(\.|\b)`), "disk formatting (mkfs)"},
	{regexp.MustCompile(`\bdd\b[^|;&]*\b(if|of)=`), "raw disk write (dd)"},
	{regexp.MustCompile(`\bformat\s+(/[a-z]|[a-z]:)`), "disk formatting (format)"},
	{regexp.MustCompile(`\bdiskpart\b`), "disk partitioning (diskpart)"},
	{regexp.MustCompile(`\bshutdown\b|\breboot\b|\bpoweroff\b`), "system shutdown/reboot"},
	{regexp.MustCompile(`\bstop-computer\b|\brestart-computer\b`), "system shutdown/reboot (PowerShell)"},
	{regexp.MustCompile(`\breg\s+delete\b`), "registry deletion (reg delete)"},
	{regexp.MustCompile(`\bchmod\s+-r\s+777\s+/\S*`), "insecure permission change (chmod -R 777 /...)"},
}

var whitespaceRun = regexp.MustCompile(`\s+`)

// commandStart anchors a command-name token at a command position: the start
// of the string or the char after a shell separator (; & | or a subshell
// paren), optionally behind a path such as /usr/bin or C:/Windows/System32.
const commandStart = `(?:^|[;&|(])\s*(?:[a-z]:[\\/])?(?:\S*[\\/])?`

// hardlineAnchoredRules match after wrapper words are removed (sudo, env,
// command, …) and are anchored at a command position, so quoted prose (a
// commit message mentioning mkfs) does not trip them.
var hardlineAnchoredRules = []dangerRule{
	{regexp.MustCompile(commandStart + `mkfs(?:\.[a-z0-9]+)?\b`), "format a filesystem (mkfs)"},
	{regexp.MustCompile(commandStart + `dd\b[^|;&]*\bof=/dev/(?:sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*`), "write to a raw block device (dd)"},
	{regexp.MustCompile(commandStart + `kill\s+(?:-[^\s]+\s+)*-1\b`), "kill every process (kill -1)"},
	{regexp.MustCompile(commandStart + `(?:shutdown|reboot|halt|poweroff)\b`), "system shutdown/reboot"},
	{regexp.MustCompile(commandStart + `init\s+[06]\b`), "init 0/6 (shutdown/reboot)"},
	{regexp.MustCompile(commandStart + `telinit\s+[06]\b`), "telinit 0/6 (shutdown/reboot)"},
	{regexp.MustCompile(commandStart + `systemctl\s+(?:poweroff|reboot|halt|kexec)\b`), "systemctl poweroff/reboot"},
	{regexp.MustCompile(commandStart + `(?:clear-disk|format-volume|stop-computer|restart-computer)\b`), "destructive Windows system command"},
	{regexp.MustCompile(commandStart + `format(?:\.com)?\s+[a-z]:`), "format a drive (format X:)"},
	{regexp.MustCompile(commandStart + `(?:del|erase|rd|rmdir)\b[^|;&]*\s["']?[a-z]:[\\/](?:\*|\.\*)?["']?(?:\s|$|[)|;&])`), "delete a drive root"},
}

// hardlinePositionlessRules have no command-name token to anchor (the redirect
// appears mid-command, the fork bomb is a function definition), so they run
// over the whole normalized command.
var hardlinePositionlessRules = []dangerRule{
	{regexp.MustCompile(`>\s*/dev/(?:sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*\b`), "redirect to a raw block device"},
	{regexp.MustCompile(`:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`), "fork bomb"},
}

// shellCarriers are commands whose argument is executed as shell code, so the
// quoted payload is scanned as a command rather than as prose.
var shellCarriers = map[string]bool{
	"eval": true, "sh": true, "bash": true, "zsh": true, "ksh": true,
	"dash": true, "source": true, "pwsh": true, "powershell": true, "cmd": true,
}

// splitShellSegments splits a normalized command at shell separators so a
// command position can be judged per segment. It does not understand quoting;
// a separator inside a quoted string is treated as one, which can only make
// the floor more conservative.
func splitShellSegments(normalized string) []string {
	return strings.FieldsFunc(normalized, func(r rune) bool {
		switch r {
		case ';', '&', '|', '(', ')', '\n', '\r':
			return true
		}
		return false
	})
}

// commandBase reduces a token to its command name: quotes and a directory
// prefix stripped, backslashes normalized, .exe dropped.
func commandBase(tok string) string {
	tok = strings.Trim(tok, "\"'`")
	tok = strings.ReplaceAll(tok, `\`, "/")
	if idx := strings.LastIndex(tok, "/"); idx >= 0 {
		tok = tok[idx+1:]
	}
	tok = strings.TrimSuffix(tok, ".exe")
	return strings.ToLower(tok)
}

// protectedDeleteTarget reports whether an rm operand names a root whose
// recursive forced deletion has no recovery path: /, a drive root, a POSIX
// system directory, the home directory, or a Windows system directory.
func protectedDeleteTarget(tok string) bool {
	t := strings.ToLower(strings.Trim(tok, "\"'`"))
	t = strings.ReplaceAll(t, `\`, "/")
	t = strings.TrimSuffix(t, "*") // "/etc/*" names the directory itself
	t = strings.TrimRight(t, "/")  // "/etc/" and "/" (which becomes empty)
	if t == "" {
		return true // "/"
	}
	if t == "~" || strings.HasPrefix(t, "~/") ||
		t == "$home" || t == "${home}" ||
		t == "%userprofile%" {
		// Only the home directory itself (and ~/*, already canonicalized
		// away); subpaths are ordinary project removals.
		return true
	}
	if len(t) == 2 && t[1] == ':' && t[0] >= 'a' && t[0] <= 'z' {
		return true // C:
	}
	cleaned := path.Clean(t)
	switch cleaned {
	case "/", "/home", "/root", "/etc", "/usr", "/var", "/bin", "/sbin", "/boot", "/lib":
		return true
	}
	if len(cleaned) > 2 && cleaned[1] == ':' {
		switch cleaned[2:] {
		case "/windows", "/users", "/program files", "/programdata":
			return true
		}
	}
	return false
}

// hardlineSegmentReason inspects one shell segment. It resolves the command
// after wrapper words (sudo/doas/command/exec/env), flags sudo's root-shell
// and stdin-password forms, recurses into shell-carrier payloads (sh -c …,
// eval …), and applies the procedural rm rule for recursive forced deletion
// of a protected root.
func hardlineSegmentReason(segment string, depth int) string {
	fields := strings.Fields(segment)
	i := 0
	for i < len(fields) {
		base := commandBase(fields[i])
		switch base {
		case "sudo", "doas":
			i++
			for i < len(fields) && strings.HasPrefix(fields[i], "-") && !strings.HasPrefix(fields[i], "--") {
				body := strings.TrimLeft(fields[i], "-")
				if strings.Contains(body, "s") {
					// -s opens a root shell, -S reads the password from
					// stdin (the password-piping form); both are hardlined.
					return "sudo -s/-S (root shell or stdin password)"
				}
				// Short flags that consume the next word as a value.
				if len(body) == 1 && strings.ContainsRune("ugcprtUC", rune(body[0])) {
					i++
				}
				i++
			}
			continue
		case "command", "exec", "builtin", "nohup":
			i++
			for i < len(fields) && strings.HasPrefix(fields[i], "-") {
				i++
			}
			continue
		case "env":
			i++
			for i < len(fields) && (strings.HasPrefix(fields[i], "-") || strings.Contains(fields[i], "=")) {
				i++
			}
			continue
		}
		break
	}
	if i >= len(fields) {
		return ""
	}
	base := commandBase(fields[i])
	rest := strings.Join(fields[i:], " ")

	// A shell carrier's argument is code, not prose: scan the payload as a
	// command of its own (bounded depth). Flags between the carrier and the
	// payload (-c, -lc, -Command, /c …) are skipped; for cmd.exe only its
	// own /c and /k switches are flags (other /x tokens are paths).
	if depth < 2 && shellCarriers[base] && i+1 < len(fields) {
		j := i + 1
		for j < len(fields) {
			tok := fields[j]
			isFlag := strings.HasPrefix(tok, "-") ||
				(base == "cmd" && (strings.EqualFold(tok, "/c") || strings.EqualFold(tok, "/k")))
			if !isFlag {
				break
			}
			j++
		}
		if j < len(fields) {
			payload := strings.Join(fields[j:], " ")
			payload = strings.NewReplacer(`"`, " ", `'`, " ").Replace(payload)
			if reason := hardlineReasonDepth(payload, depth+1); reason != "" {
				return reason
			}
		}
	}

	if base == "rm" {
		recursive, forced := false, false
		var operands []string
		endOfFlags := false
		for _, a := range fields[i+1:] {
			if !endOfFlags && a == "--" {
				endOfFlags = true
				continue
			}
			if !endOfFlags && strings.HasPrefix(a, "-") && a != "-" {
				if strings.HasPrefix(a, "--") {
					switch a {
					case "--recursive":
						recursive = true
					case "--force":
						forced = true
					}
					continue
				}
				body := a[1:]
				if strings.ContainsAny(body, "rR") {
					recursive = true
				}
				if strings.Contains(body, "f") {
					forced = true
				}
				continue
			}
			operands = append(operands, a)
		}
		if recursive && forced {
			for _, op := range operands {
				if protectedDeleteTarget(op) {
					return "recursive forced delete of a protected root (rm -rf)"
				}
			}
		}
	}

	for _, rule := range hardlineAnchoredRules {
		if rule.re.MatchString(rest) {
			return rule.reason
		}
	}
	return ""
}

// maskQuotedSpans blanks the contents of single- and double-quoted spans so
// positionless rules do not fire on quoted prose.
func maskQuotedSpans(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
			b.WriteByte(' ')
		case r == '"' || r == '\'':
			quote = r
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hardlineCommandReason returns a non-empty reason when cmd is on the
// unconditional floor. It must never consult the approval mode: the floor
// applies before yolo, deny-dangerous, ask-all and always-approve alike.
func hardlineCommandReason(normalized string) string {
	return hardlineReasonDepth(normalized, 0)
}

func hardlineReasonDepth(normalized string, depth int) string {
	for _, segment := range splitShellSegments(normalized) {
		if reason := hardlineSegmentReason(segment, depth); reason != "" {
			return reason
		}
	}
	masked := maskQuotedSpans(normalized)
	for _, rule := range hardlinePositionlessRules {
		if rule.re.MatchString(masked) {
			return rule.reason
		}
	}
	return ""
}

// ClassifyCommand inspects a shell command and reports whether it is
// high-risk, together with a human-readable reason. It understands both POSIX
// and Windows PowerShell/cmd syntax.
func ClassifyCommand(cmd string) (dangerous bool, reason string) {
	return classifyWithNetworkPolicy(cmd, false)
}

// classifyWithNetworkPolicy is ClassifyCommand plus the session's network
// policy: when denyNetwork is set, network-reaching commands are dangerous.
func classifyWithNetworkPolicy(cmd string, denyNetwork bool) (dangerous bool, reason string) {
	normalized := strings.ToLower(whitespaceRun.ReplaceAllString(strings.TrimSpace(cmd), " "))
	if normalized == "" {
		return false, ""
	}
	if denyNetwork && networkCommandRE.MatchString(normalized) {
		return true, "network access (security.network is off)"
	}
	for _, rule := range dangerRules {
		if rule.re.MatchString(normalized) {
			return true, rule.reason
		}
	}
	return false, ""
}

// denyGlob is one compiled security.deny_commands rule: a case-insensitive
// glob (* any run, ? one character) matched against the whole normalized
// command.
type denyGlob struct {
	pattern string
	re      *regexp.Regexp
}

func compileDenyGlob(pattern string) denyGlob {
	normalized := strings.ToLower(strings.TrimSpace(whitespaceRun.ReplaceAllString(pattern, " ")))
	var b strings.Builder
	b.WriteString("^")
	for _, r := range normalized {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return denyGlob{pattern: pattern}
	}
	return denyGlob{pattern: pattern, re: re}
}

// CommandGuard applies an ApprovalMode to commands before execution.
// It is safe for concurrent use.
type CommandGuard struct {
	mu           sync.RWMutex
	mode         ApprovalMode
	modeCeiling  ApprovalMode // widest mode SetMode may reach; empty = no ceiling
	handler      ApprovalHandler
	allowed      map[string]struct{} // session allowlist for DecisionAllowSession
	denyNetwork  bool                // security.network=off: network commands are dangerous
	denyGlobs    []denyGlob          // security.deny_commands: unconditional refusals
	allowGlobs   []denyGlob          // security.allow_commands: skip approval on a match
	allowGoCode  map[string]struct{} // security.allow_go_code: signed run_go source digests
	allowGoRisks map[string]struct{} // security.allow_go_risks: run_go risk categories
	nextID       uint64
}

// NewCommandGuard creates a guard with the given mode and handler. A nil
// handler is permitted; in ApprovalAsk mode dangerous commands and in
// ApprovalAskAll mode every command are refused rather than silently allowed.
func NewCommandGuard(mode ApprovalMode, handler ApprovalHandler) *CommandGuard {
	return &CommandGuard{
		mode:         mode,
		handler:      handler,
		allowed:      make(map[string]struct{}),
		allowGoCode:  make(map[string]struct{}),
		allowGoRisks: make(map[string]struct{}),
	}
}

// Mode returns the current approval mode.
func (g *CommandGuard) Mode() ApprovalMode {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.mode
}

// PlanMode reports whether the guard is in the read-only plan mode.
func (g *CommandGuard) PlanMode() bool {
	return g.Mode() == ApprovalPlan
}

// SetMode changes the approval mode. When a ceiling is installed, a mode
// wider than the ceiling is clamped down to it, so neither /yolo nor an
// "allow always" decision can widen a guard past its home's policy.
func (g *CommandGuard) SetMode(mode ApprovalMode) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.modeCeiling != "" && approvalModeRank(mode) > approvalModeRank(g.modeCeiling) {
		mode = g.modeCeiling
	}
	g.mode = mode
}

// SetModeCeiling caps how permissive the guard may become: every later SetMode
// (including the yolo mode /yolo and DecisionAllowAlways install) that is
// wider than mode is clamped to mode. An empty mode removes the cap. A primary
// home installs no ceiling; a profile installs its own configured mode, so its
// chats can narrow the mode but never widen it.
func (g *CommandGuard) SetModeCeiling(mode ApprovalMode) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.modeCeiling = mode
}

// ModeCeiling returns the installed ceiling ("" when there is none).
func (g *CommandGuard) ModeCeiling() ApprovalMode {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.modeCeiling
}

// approvalModeRank orders modes by how permissive they are for dangerous
// commands, from most restrictive to widest: plan is read-only, deny-dangerous
// refuses dangerous commands, ask-all and ask allow them only after approval,
// yolo runs them directly. Unknown and empty modes rank widest so they can
// never sneak past a ceiling.
func approvalModeRank(mode ApprovalMode) int {
	switch mode {
	case ApprovalPlan:
		return -1
	case ApprovalDenyDangerous:
		return 0
	case ApprovalAskAll:
		return 1
	case ApprovalAsk:
		return 2
	case ApprovalYOLO:
		return 3
	default:
		return 3
	}
}

// planReadOnlyCommands are the simple commands plan mode may run. Each one
// only reads; none of them writes, deletes or spawns arbitrary code through
// its own flags.
var planReadOnlyCommands = map[string]bool{
	"ls": true, "dir": true, "pwd": true, "cat": true, "head": true,
	"tail": true, "wc": true, "file": true, "stat": true, "du": true,
	"df": true, "tree": true, "grep": true, "rg": true, "echo": true,
	"true": true, "which": true, "whereis": true, "printenv": true,
	"uname": true, "whoami": true, "id": true, "date": true,
}

// planGitReadOnlySubs are git subcommands that never modify the worktree,
// index, refs or configuration.
var planGitReadOnlySubs = map[string]bool{
	"status": true, "diff": true, "log": true, "show": true, "blame": true,
	"rev-parse": true, "ls-files": true, "ls-tree": true, "shortlog": true,
	"describe": true, "grep": true,
}

// planGitListOnlySubs list state when they have no positional operands:
// `git branch` lists, but `git branch new` creates a branch and `git tag v1`
// creates a tag. Only known listing flags are accepted.
var planGitListOnlySubs = map[string]bool{
	"branch": true, "tag": true, "remote": true,
}

// planModeRefusal refuses everything plan mode cannot prove is read-only. The
// error message tells the model how to proceed instead.
func planModeRefusal(displayCmd string) error {
	if planModeCommandAllowed(displayCmd) {
		return nil
	}
	return fmt.Errorf("command refused: approval mode is %q (read-only) and %q is not a read-only command; investigate with read-only tools and read-only commands (ls, cat, grep, git status/diff/log, ...), then present a plan — the user leaves plan mode to execute it", ApprovalPlan, displayCmd)
}

// planModeCommandAllowed reports whether cmd is on plan mode's read-only
// allowlist. This is a policy guardrail, not a sandbox: it splits on shell
// separators, refuses output redirection and command substitution, and
// refuses anything it does not recognize.
func planModeCommandAllowed(cmd string) bool {
	normalized := strings.ToLower(whitespaceRun.ReplaceAllString(strings.TrimSpace(cmd), " "))
	if normalized == "" {
		return false
	}
	// Command substitution and output redirection hide writes inside an
	// otherwise read-only command.
	if strings.Contains(normalized, "$(") ||
		strings.Contains(normalized, "`") ||
		strings.Contains(normalized, "<(") ||
		strings.Contains(normalized, ">") {
		return false
	}
	for _, segment := range splitShellSegments(normalized) {
		fields := strings.Fields(segment)
		if len(fields) == 0 {
			continue
		}
		base := commandBase(fields[0])
		if base == "git" {
			if !planGitSegmentAllowed(fields[1:]) {
				return false
			}
			continue
		}
		if !planReadOnlyCommands[base] {
			return false
		}
	}
	return true
}

// planGitSegmentAllowed judges the arguments after a bare `git`. Global flags
// before the subcommand (-C, -c) are not accepted: -c can inject aliases that
// shell out, so only the subcommand itself is trusted.
func planGitSegmentAllowed(args []string) bool {
	if len(args) == 0 {
		return false
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	if planGitReadOnlySubs[sub] {
		for _, a := range rest {
			if strings.HasPrefix(a, "--output") {
				return false // git diff/log --output=<file> writes a file
			}
		}
		return true
	}
	if planGitListOnlySubs[sub] {
		for _, a := range rest {
			switch a {
			case "-a", "--all", "-r", "--remotes", "-v", "--verbose", "-vv",
				"-l", "--list", "--show-current", "--no-color", "--color":
				continue
			}
			if strings.HasPrefix(a, "--sort=") || strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--contains=") {
				continue
			}
			return false
		}
		return true
	}
	return false
}

// SetHandler replaces the approval handler.
func (g *CommandGuard) SetHandler(h ApprovalHandler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.handler = h
}

// SetDenyNetwork turns the security.network=off policy on or off for this
// guard: while on, commands that reach the network are classified as
// dangerous (asked in "ask" mode, refused in "deny-dangerous").
func (g *CommandGuard) SetDenyNetwork(deny bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.denyNetwork = deny
}

// SetDenyCommands installs the operator's security.deny_commands globs. Like
// the built-in hardline floor, a match is refused in every approval mode —
// including yolo and always-approve — so an "allow always" decision cannot
// lift it.
func (g *CommandGuard) SetDenyCommands(globs []string) {
	compiled := make([]denyGlob, 0, len(globs))
	for _, pattern := range globs {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		compiled = append(compiled, compileDenyGlob(pattern))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.denyGlobs = compiled
}

// SetAllowCommands installs the operator's security.allow_commands globs. A
// match lets the command skip the approval prompt in "ask" and
// "deny-dangerous" modes. It is consulted only after the hardline floor, plan
// mode and the network policy, so a match can skip an approval but never a
// policy refusal; ask-all keeps asking about every command.
func (g *CommandGuard) SetAllowCommands(globs []string) {
	compiled := make([]denyGlob, 0, len(globs))
	for _, pattern := range globs {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		compiled = append(compiled, compileDenyGlob(pattern))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowGlobs = compiled
}

// SetAllowGoCode installs the operator's security.allow_go_code entries:
// canonical "sha256:<64 hex>" digests of run_go source (see GoCodeHash).
// Malformed entries are ignored here; config validation rejects them up
// front. A match skips the approval prompt in "ask" and "deny-dangerous"
// modes only.
func (g *CommandGuard) SetAllowGoCode(hashes []string) {
	set := make(map[string]struct{}, len(hashes))
	for _, entry := range hashes {
		if canonical := CanonicalGoCodeHash(entry); canonical != "" {
			set[canonical] = struct{}{}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowGoCode = set
}

// normalizeCommand lower-cases cmd and collapses whitespace runs, matching
// the normalization applied to deny/allow glob patterns.
func normalizeCommand(cmd string) string {
	return strings.ToLower(whitespaceRun.ReplaceAllString(strings.TrimSpace(cmd), " "))
}

// SetAllowGoRisks installs the operator's security.allow_go_risks categories
// (file-write, file-delete, process-exec, network, unsafe). A dangerous run_go
// source runs without approval only when every risk category it contains is
// listed here. The network category is never honored while
// security.network=off. Unknown categories never match a real risk.
func (g *CommandGuard) SetAllowGoRisks(categories []string) {
	set := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		if category = strings.ToLower(strings.TrimSpace(category)); category != "" {
			set[category] = struct{}{}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowGoRisks = set
}

// matchAllowGlob reports the first security.allow_commands pattern matching
// cmd, if any. Patterns are compiled from normalized text, so the command is
// normalized the same way before matching.
func (g *CommandGuard) matchAllowGlob(cmd string) (string, bool) {
	normalized := normalizeCommand(cmd)
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, glob := range g.allowGlobs {
		if glob.re != nil && glob.re.MatchString(normalized) {
			return glob.pattern, true
		}
	}
	return "", false
}

// goCodeAllowed reports whether sourceHash is signed by security.allow_go_code.
func (g *CommandGuard) goCodeAllowed(sourceHash string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.allowGoCode[sourceHash]
	return ok
}

// sourceRisksAllowed reports whether every risk category present in a run_go
// source is covered by security.allow_go_risks. The network category is never
// allowed while the network policy is off, and an empty risk set is never
// "allowed" (it would mean the source was not dangerous in the first place).
func (g *CommandGuard) sourceRisksAllowed(risks []string, denyNetwork bool) bool {
	if len(risks) == 0 {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, risk := range risks {
		if denyNetwork && risk == GoRiskNetwork {
			return false
		}
		if _, ok := g.allowGoRisks[risk]; !ok {
			return false
		}
	}
	return true
}

// SourceApproval carries run_go's source-level approval inputs.
type SourceApproval struct {
	// Hash is the canonical security.allow_go_code digest ("" when the caller
	// does not hash its source).
	Hash string
	// Risks are the run_go risk categories present in the source
	// (security.allow_go_risks vocabulary); empty for non-dangerous sources.
	Risks []string
}

// logAllowlistGrant records one allowlist grant together with the matched
// pattern or digest. The allowlist is a self-signed authorization, so every
// grant is audited — never silent.
func logAllowlistGrant(action, source, pattern string) {
	log.Printf("go-agent: approval allowlist: allowed %q (matched %s %q); no approval was asked", action, source, pattern)
}

// floorRefusal returns a refusal error for commands on the unconditional
// floor: the hardline list or an operator deny glob. It is consulted before
// the session allowlist and before any mode logic, so no decision (including
// allow-always) can make these commands runnable. A nil error means the floor
// does not apply.
func (g *CommandGuard) floorRefusal(displayCmd string) error {
	normalized := strings.ToLower(whitespaceRun.ReplaceAllString(strings.TrimSpace(displayCmd), " "))
	if reason := hardlineCommandReason(normalized); reason != "" {
		return fmt.Errorf("command refused: %s is blocked unconditionally (%s); this holds in every approval mode, including yolo and always-approve", displayCmd, reason)
	}
	g.mu.RLock()
	globs := g.denyGlobs
	g.mu.RUnlock()
	for _, glob := range globs {
		if glob.re != nil && glob.re.MatchString(normalized) {
			return fmt.Errorf("command refused: %s matches the security.deny_commands rule %q; it cannot run in any approval mode", displayCmd, glob.pattern)
		}
	}
	return nil
}

// RequireApproval asks the handler regardless of the approval mode: yolo and
// always-approve do not skip it, and with no handler configured the action is
// refused (fail closed). It backs the protected-instruction-file gate, where
// the point is that a human sees the write. DecisionAllowSession caches the
// exact action; DecisionAllowAlways also switches the guard to yolo as usual.
func (g *CommandGuard) RequireApproval(ctx context.Context, displayCmd, detail, workingDir, reason string) error {
	if strings.TrimSpace(displayCmd) == "" {
		return errors.New("refusing to approve an empty action")
	}
	if err := g.floorRefusal(displayCmd); err != nil {
		return err
	}
	// Plan mode refuses non-read-only actions before any approval prompt or
	// session allowlist can apply: an "allow always" decision taken in a wider
	// mode must not let a mutating action through while the user is planning.
	if g.PlanMode() {
		if err := planModeRefusal(displayCmd); err != nil {
			return err
		}
	}
	cacheKey := approvalCacheKey(workingDir, displayCmd)

	g.mu.Lock()
	_, preApproved := g.allowed[cacheKey]
	handler := g.handler
	g.nextID++
	id := fmt.Sprintf("approval-%d", g.nextID)
	g.mu.Unlock()

	if preApproved {
		return nil
	}
	if handler == nil {
		return fmt.Errorf("refused: %s requires human approval and no approval handler is configured", displayCmd)
	}
	decision, err := handler.RequestApproval(ctx, ApprovalRequest{
		ID:         id,
		Command:    displayCmd,
		Reason:     reason,
		WorkingDir: workingDir,
		Detail:     detail,
	})
	if err != nil {
		return fmt.Errorf("approval request for %s failed: %w", displayCmd, err)
	}
	switch decision {
	case DecisionAllowOnce:
		return nil
	case DecisionAllowSession:
		g.AllowSession(cacheKey)
		return nil
	case DecisionAllowAlways:
		g.SetMode(ApprovalYOLO)
		return nil
	case DecisionDeny:
		return fmt.Errorf("denied by user: %s", displayCmd)
	default:
		return fmt.Errorf("refused: approval handler returned unknown decision %q", decision)
	}
}

// networkPolicyRefusal is the refusal for a command that reaches the network
// while security.network is off. It is a policy refusal, not an approval
// prompt: no mode may override it.
func networkPolicyRefusal(displayCmd string) error {
	return fmt.Errorf("command refused: %s reaches the network and security.network is off; the policy applies in every approval mode, including yolo", displayCmd)
}

// AllowSession pre-approves an exact command for this session.
func (g *CommandGuard) AllowSession(cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowed[cmd] = struct{}{}
}

// ResetSessionAllowlist clears all session approvals.
func (g *CommandGuard) ResetSessionAllowlist() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowed = make(map[string]struct{})
}

type toolCallIDCtxKey struct{}

// WithToolCallID attaches the active LLM tool-call ID to ctx so downstream
// approval bridges (such as ACP) can correlate permission prompts with the
// active tool card.
func WithToolCallID(ctx context.Context, id string) context.Context {
	if strings.TrimSpace(id) == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallIDCtxKey{}, id)
}

// ToolCallIDFromContext returns the active LLM tool-call ID attached by
// WithToolCallID, or empty when absent.
func ToolCallIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(toolCallIDCtxKey{}).(string)
	return id
}

func approvalCacheKey(workingDir, key string) string {
	return workingDir + "\x00" + key
}

// Check decides whether cmd may run. It returns a descriptive error when the
// command is refused.
func (g *CommandGuard) Check(ctx context.Context, cmd, workingDir string) error {
	if strings.TrimSpace(cmd) == "" {
		return errors.New("refusing to run an empty command")
	}
	// The unconditional floor runs before the session allowlist and before
	// any mode logic: yolo, always-approve and a stale session approval all
	// still refuse these commands.
	if err := g.floorRefusal(cmd); err != nil {
		return err
	}
	// Plan mode is enforced before the session allowlist as well: only its
	// read-only allowlist may run while the user is planning.
	if g.PlanMode() {
		if err := planModeRefusal(cmd); err != nil {
			return err
		}
	}

	cacheKey := approvalCacheKey(workingDir, cmd)
	g.mu.Lock()
	mode := g.mode
	if mode == "" {
		mode = ApprovalAsk
	}
	_, preApproved := g.allowed[cacheKey]
	if !preApproved {
		_, preApproved = g.allowed[cmd]
	}
	handler := g.handler
	denyNetwork := g.denyNetwork
	var id string
	if !preApproved {
		g.nextID++
		id = fmt.Sprintf("approval-%d", g.nextID)
	}
	g.mu.Unlock()

	if preApproved {
		return nil
	}

	dangerous, reason := classifyWithNetworkPolicy(cmd, denyNetwork)
	// The operator allowlist is consulted only after the hardline floor, plan
	// mode and the network policy have had their say: a match can skip the
	// approval prompt, never a policy refusal. While the network is off a
	// matching network command stays on the refusal/prompt path.
	networkBlocked := denyNetwork && IsNetworkCommand(cmd)
	allowPattern := ""
	if !networkBlocked {
		allowPattern, _ = g.matchAllowGlob(cmd)
	}

	switch mode {
	case ApprovalPlan:
		// Normally handled above; re-check in case the mode changed between
		// the two reads.
		return planModeRefusal(cmd)
	case ApprovalYOLO:
		// yolo means "do not ask", not "ignore the operator's network
		// policy": a network-off session must not reach the network just
		// because approvals are disabled.
		if denyNetwork && IsNetworkCommand(cmd) {
			return networkPolicyRefusal(cmd)
		}
		return nil
	case ApprovalDenyDangerous:
		if !dangerous {
			return nil
		}
		if allowPattern != "" {
			logAllowlistGrant(cmd, "security.allow_commands", allowPattern)
			return nil
		}
		return fmt.Errorf("command refused: %s is classified as dangerous (%s) and approval mode is %q", cmd, reason, mode)
	case ApprovalAsk:
		// Safe commands run without prompting; only dangerous ones need a
		// human (or policy) decision.
		if !dangerous {
			return nil
		}
		if allowPattern != "" {
			logAllowlistGrant(cmd, "security.allow_commands", allowPattern)
			return nil
		}
		if handler == nil {
			return fmt.Errorf("command refused: %s is classified as dangerous (%s) and no approval handler is configured", cmd, reason)
		}
		return g.prompt(ctx, handler, id, cacheKey, cmd, "", workingDir, dangerous, reason)
	case ApprovalAskAll:
		if handler == nil {
			return fmt.Errorf("command refused: approval mode %q requires an approval handler for every command, but none is configured", mode)
		}
		return g.prompt(ctx, handler, id, cacheKey, cmd, "", workingDir, dangerous, reason)
	default:
		return fmt.Errorf("command refused: unknown approval mode %q", mode)
	}
}

// CheckClassified applies the guard's approval mode to an action the caller
// has already classified on its own terms.
func (g *CommandGuard) CheckClassified(ctx context.Context, cmd, workingDir string, dangerous bool, reason string) error {
	return g.CheckClassifiedKeyed(ctx, approvalCacheKey(workingDir, cmd), cmd, workingDir, dangerous, reason)
}

// CheckClassifiedKeyed behaves like CheckClassified while using cacheKey
// (for example a SHA-256 of full script source + workingDir) for session
// allowlist lookups/inserts, keeping displayCmd concise for user prompts.
func (g *CommandGuard) CheckClassifiedKeyed(ctx context.Context, cacheKey, displayCmd, workingDir string, dangerous bool, reason string) error {
	return g.checkClassified(ctx, cacheKey, displayCmd, "", workingDir, dangerous, reason, SourceApproval{})
}

// CheckClassifiedKeyedDetail behaves like CheckClassifiedKeyed and carries
// detail (display-only, e.g. the full script behind a summary) into the
// approval request.
func (g *CommandGuard) CheckClassifiedKeyedDetail(ctx context.Context, cacheKey, displayCmd, detail, workingDir string, dangerous bool, reason string) error {
	return g.checkClassified(ctx, cacheKey, displayCmd, detail, workingDir, dangerous, reason, SourceApproval{})
}

// CheckClassifiedKeyedSource behaves like CheckClassifiedKeyedDetail and also
// honors the run_go source allowlists: a source signed by
// security.allow_go_code, or whose every risk category is covered by
// security.allow_go_risks, runs without approval in ask and deny-dangerous
// modes. ask-all still asks, plan mode still refuses, the hardline floor and
// deny globs still win, and the network risk category is never honored while
// security.network=off.
func (g *CommandGuard) CheckClassifiedKeyedSource(ctx context.Context, cacheKey, displayCmd, detail, workingDir string, dangerous bool, reason string, source SourceApproval) error {
	return g.checkClassified(ctx, cacheKey, displayCmd, detail, workingDir, dangerous, reason, source)
}

func (g *CommandGuard) checkClassified(ctx context.Context, cacheKey, displayCmd, detail, workingDir string, dangerous bool, reason string, source SourceApproval) error {
	if strings.TrimSpace(displayCmd) == "" {
		return errors.New("refusing to run an empty command")
	}
	if err := g.floorRefusal(displayCmd); err != nil {
		return err
	}
	// Plan mode is read-only; a classified action (run_go, MCP calls) is only
	// allowed when the display command itself is on the read-only allowlist.
	if g.PlanMode() {
		if err := planModeRefusal(displayCmd); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cacheKey) == "" {
		cacheKey = approvalCacheKey(workingDir, displayCmd)
	}

	g.mu.Lock()
	mode := g.mode
	if mode == "" {
		mode = ApprovalAsk
	}
	_, preApproved := g.allowed[cacheKey]
	if !preApproved && cacheKey == approvalCacheKey(workingDir, displayCmd) {
		_, preApproved = g.allowed[displayCmd]
	}
	handler := g.handler
	denyNetwork := g.denyNetwork
	var id string
	if !preApproved {
		g.nextID++
		id = fmt.Sprintf("approval-%d", g.nextID)
	}
	g.mu.Unlock()

	if preApproved {
		return nil
	}

	// The caller's own classification wins, but the session network policy
	// still escalates a command it would otherwise allow.
	if denyNetwork && !dangerous && IsNetworkCommand(displayCmd) {
		dangerous = true
		reason = "network access (security.network is off)"
	}
	// The operator allowlist skips the approval prompt but never a policy
	// refusal: plan mode and the hardline floor already returned above, and a
	// network command stays blocked while the network policy is off.
	networkBlocked := denyNetwork && IsNetworkCommand(displayCmd)
	allowPattern := ""
	if !networkBlocked {
		allowPattern, _ = g.matchAllowGlob(displayCmd)
	}
	hashAllowed := source.Hash != "" && !networkBlocked && g.goCodeAllowed(source.Hash)
	risksAllowed := !networkBlocked && g.sourceRisksAllowed(source.Risks, denyNetwork)

	switch mode {
	case ApprovalPlan:
		// Normally handled above; re-check in case the mode changed between
		// the two reads.
		return planModeRefusal(displayCmd)
	case ApprovalYOLO:
		if denyNetwork && IsNetworkCommand(displayCmd) {
			return networkPolicyRefusal(displayCmd)
		}
		return nil
	case ApprovalDenyDangerous:
		if !dangerous {
			return nil
		}
		if allowPattern != "" {
			logAllowlistGrant(displayCmd, "security.allow_commands", allowPattern)
			return nil
		}
		if hashAllowed {
			logAllowlistGrant(displayCmd, "security.allow_go_code", source.Hash)
			return nil
		}
		if risksAllowed {
			logAllowlistGrant(displayCmd, "security.allow_go_risks", strings.Join(source.Risks, ","))
			return nil
		}
		return fmt.Errorf("command refused: %s is classified as dangerous (%s) and approval mode is %q", displayCmd, reason, mode)
	case ApprovalAsk:
		if !dangerous {
			return nil
		}
		if allowPattern != "" {
			logAllowlistGrant(displayCmd, "security.allow_commands", allowPattern)
			return nil
		}
		if hashAllowed {
			logAllowlistGrant(displayCmd, "security.allow_go_code", source.Hash)
			return nil
		}
		if risksAllowed {
			logAllowlistGrant(displayCmd, "security.allow_go_risks", strings.Join(source.Risks, ","))
			return nil
		}
		if handler == nil {
			return fmt.Errorf("command refused: %s is classified as dangerous (%s) and no approval handler is configured", displayCmd, reason)
		}
		return g.prompt(ctx, handler, id, cacheKey, displayCmd, detail, workingDir, dangerous, reason)
	case ApprovalAskAll:
		if handler == nil {
			return fmt.Errorf("command refused: approval mode %q requires an approval handler for every command, but none is configured", mode)
		}
		return g.prompt(ctx, handler, id, cacheKey, displayCmd, detail, workingDir, dangerous, reason)
	default:
		return fmt.Errorf("command refused: unknown approval mode %q", mode)
	}
}

// prompt asks handler about cmd and applies the returned decision. A return of
// nil means the command may run.
func (g *CommandGuard) prompt(ctx context.Context, handler ApprovalHandler, id, cacheKey, cmd, detail, workingDir string, dangerous bool, reason string) error {
	decision, err := handler.RequestApproval(ctx, ApprovalRequest{
		ID:         id,
		Command:    cmd,
		Reason:     reason,
		WorkingDir: workingDir,
		Detail:     detail,
	})
	if err != nil {
		return fmt.Errorf("approval request for %s failed: %w", cmd, err)
	}
	switch decision {
	case DecisionAllowOnce:
		return nil
	case DecisionAllowSession:
		g.AllowSession(cacheKey)
		return nil
	case DecisionAllowAlways:
		// The button form of /yolo: future commands in this guard (the chat,
		// in gateway deployments) run without asking.
		g.SetMode(ApprovalYOLO)
		return nil
	case DecisionDeny:
		if dangerous {
			return fmt.Errorf("command denied by user: %s (%s)", cmd, reason)
		}
		return fmt.Errorf("command denied by user: %s", cmd)
	default:
		return fmt.Errorf("command refused: approval handler returned unknown decision %q", decision)
	}
}
