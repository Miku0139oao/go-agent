package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// This file implements the file-safety policy shared by read_file, write_file
// and patch:
//
//  1. Credential stores are denied for reads and writes alike. Reading an SSH
//     key or a cloud token into the transcript is an exfiltration path; writing
//     into an authorized_keys file is persistence. The deny list is fixed and
//     user-independent: ~/.ssh, ~/.aws, ~/.gnupg, ~/.kube, ~/.docker, ~/.azure,
//     ~/.config/gh, ~/.config/gcloud, plus single-file stores such as .netrc,
//     .npmrc and .git-credentials.
//  2. Writes to agent-instruction files (AGENTS.md, CLAUDE.md, .go-agent.md,
//     SOUL.md and friends) always ask the human, even in yolo mode and even
//     after "allow always": they steer every future turn, so an unattended
//     write is a prompt-injection persistence vector. With no handler the
//     write fails closed.

// homeCredentialDirs are home-relative directories holding credential stores.
var homeCredentialDirs = [][]string{
	{".ssh"}, {".aws"}, {".gnupg"}, {".kube"}, {".docker"}, {".azure"},
	{".config", "gh"}, {".config", "gcloud"},
	// The agent's own home holds provider OAuth credentials, chat sessions and
	// the MCP schema cache. The cache is denied to file tools too: it is
	// agent-writable and rendered back to the model, so a forged entry would
	// be a durable prompt-injection channel (no tool needs to touch it).
	{".go-agent", "auth"}, {".go-agent", "mcp_cache"},
}

// homeCredentialFiles are home-relative single-file credential stores.
var homeCredentialFiles = [][]string{
	{".netrc"}, {"_netrc"}, {".pgpass"}, {".npmrc"}, {".pypirc"}, {".git-credentials"},
	{".go-agent", ".env"}, {".go-agent", "mcp_tokens.json"}, {".go-agent", "whatsapp.db"},
}

// projectCredentialNames are basenames denied anywhere on disk (case
// insensitive): project .env files carry API keys, .git-credentials can be
// cloned anywhere, and SSH private keys are dangerous wherever they sit.
var projectCredentialNames = map[string]bool{
	".env":             true,
	".git-credentials": true,
}

// gitCredentialPrefix reports a .env.* variant: .env.local, .env.production,
// .env.staging, ... but not the documented .env.example substitute.
func isBlockedProjectCredential(name string) bool {
	lower := strings.ToLower(name)
	if projectCredentialNames[lower] {
		return true
	}
	if strings.HasPrefix(lower, ".env.") && lower != ".env.example" && lower != ".env.sample" && lower != ".env.template" {
		return true
	}
	// OpenSSH private keys: id_rsa, id_ed25519, id_ecdsa, id_dsa (without .pub).
	if strings.HasPrefix(lower, "id_") && !strings.HasSuffix(lower, ".pub") {
		for _, alg := range []string{"rsa", "ed25519", "ecdsa", "dsa"} {
			if lower == "id_"+alg || strings.HasPrefix(lower, "id_"+alg+"_") {
				return true
			}
		}
	}
	return false
}

// CredentialDenyReason exposes credentialDenyReason to other packages (the
// gateway's outbound media loader) so "is this a credential store" has one
// implementation.
func CredentialDenyReason(path string) string { return credentialDenyReason(path) }

// credentialDenyReason reports whether path resolves into a credential store
// that reads and writes must refuse. Both the cleaned path and the symlink
// target are checked, so `~/.ssh -> ~/keys` cannot launder the name.
func credentialDenyReason(path string) string {
	candidates := []string{path}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		candidates = append(candidates, resolved)
	}
	home, _ := os.UserHomeDir()
	for _, candidate := range candidates {
		cleaned := filepath.Clean(candidate)
		for _, dir := range homeCredentialDirs {
			root := home
			ok := true
			if root == "" {
				ok = false
			}
			if ok {
				for _, part := range dir {
					root = filepath.Join(root, part)
				}
				rel, err := filepath.Rel(root, cleaned)
				if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return "~/" + strings.Join(dir, "/") + " is a credential store"
				}
			}
		}
		if home != "" {
			for _, file := range homeCredentialFiles {
				root := home
				for _, part := range file {
					root = filepath.Join(root, part)
				}
				if strings.EqualFold(cleaned, root) {
					return "~/" + strings.Join(file, "/") + " is a credential store"
				}
			}
		}
		if isBlockedProjectCredential(filepath.Base(cleaned)) {
			return fmt.Sprintf("%s is a credential file", filepath.Base(cleaned))
		}
		// The absolute on-disk forms of the per-user SSH stores.
		switch strings.ToLower(cleaned) {
		case "/etc/sudoers", "/etc/shadow", "/etc/passwd":
			return cleaned + " is a system credential store"
		}
	}
	return ""
}

// instructionFileBasenames steer future agent behavior; writes to them are
// gated by RequireApproval in every approval mode.
var instructionFileBasenames = map[string]bool{
	"agents.md":          true,
	"agents.override.md": true,
	"claude.md":          true,
	".go-agent.md":       true,
	"soul.md":            true,
	".cursorrules":       true,
}

// isInstructionFile reports whether path targets an agent-instruction file.
// Matching runs on both the given name and the symlink target; extra is a
// list of operator basename globs (* and ?), matched case-insensitively.
func isInstructionFile(path string, extra []string) bool {
	candidates := []string{path}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		candidates = append(candidates, resolved)
	}
	for _, candidate := range candidates {
		base := strings.ToLower(filepath.Base(candidate))
		if instructionFileBasenames[base] {
			return true
		}
		for _, pattern := range extra {
			if matchBasenameGlob(strings.ToLower(strings.TrimSpace(pattern)), base) {
				return true
			}
		}
	}
	return false
}

// matchBasenameGlob matches a case-folded basename against a * and ? glob.
func matchBasenameGlob(pattern, base string) bool {
	if pattern == "" {
		return false
	}
	var b strings.Builder
	b.WriteString("^")
	for _, r := range pattern {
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
	return err == nil && re.MatchString(base)
}

// instructionGate is the operator's protected-instruction policy. The zero
// value (nil pointer) means the gate is on with no extra patterns.
type instructionGate struct {
	disabled bool
	extra    []string
}

// FileSafetyOptions holds the operator's file-safety settings, as resolved
// from config. The zero value is the secure default: the instruction gate is
// on, no extra patterns.
type FileSafetyOptions struct {
	// DisableInstructionGate turns off the always-ask gate for instruction
	// files (security.protected_instruction_files: false).
	DisableInstructionGate bool
	// InstructionPatterns are extra basename globs (* and ?) gated like
	// AGENTS.md (security.protected_instruction_extra_patterns).
	InstructionPatterns []string
}

func (o FileSafetyOptions) gate() instructionGate {
	return instructionGate{disabled: o.DisableInstructionGate, extra: o.InstructionPatterns}
}

// checkFileSafety refuses credential paths outright and, for writes, requires
// human approval for instruction files. kind is "read", "write" or "patch";
// guard may be nil (no approval channel) in which case instruction writes
// fail closed.
func checkFileSafety(ctx context.Context, guard *CommandGuard, gate instructionGate, kind, path, detail, workDir string) error {
	if reason := credentialDenyReason(path); reason != "" {
		return fmt.Errorf("%s refused: %s (credential store; reads and writes are blocked)", kind, reason)
	}
	if kind == "read" || gate.disabled || !isInstructionFile(path, gate.extra) {
		return nil
	}
	display := fmt.Sprintf("%s %s", kind, path)
	reason := "writing an agent-instruction file (AGENTS.md/CLAUDE.md/.go-agent.md/SOUL.md) steers every future turn; it needs explicit human approval in every mode"
	if guard == nil {
		return fmt.Errorf("%s refused: %s requires human approval and no approval handler is configured", kind, path)
	}
	return guard.RequireApproval(ctx, display, detail, workDir, reason)
}
