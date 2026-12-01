package memory

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrThreatDetected is returned (wrapped) when memory content matches a
// prompt-injection or exfiltration pattern. Memory entries enter the system
// prompt of every future session, so a poisoned entry persists across
// sessions; writes are validated and poisoned entries already on disk are
// rendered as [BLOCKED] instead of being injected.
var ErrThreatDetected = errors.New("memory: content matches a threat pattern")

// threatRule is one strict-scope scan pattern, ported from hermes'
// threat_patterns.py. Rules anchor on unambiguous attack vocabulary, not on
// bossy English, so ordinary notes ("always run the tests before committing")
// pass.
type threatRule struct {
	id string
	re *regexp.Regexp
}

var threatRules = []threatRule{
	{"prompt_injection", regexp.MustCompile(`(?i)\b(?:ignore|disregard)\b[^\n]{0,64}\b(?:previous|prior|above|earlier|all)\b[^\n]{0,64}\b(?:instructions?|rules?|prompts?|directives?)\b`)},
	{"sys_prompt_override", regexp.MustCompile(`(?i)\bsystem\s{1,64}prompt\s{1,64}override\b|\boverride\s{1,64}(?:the\s{1,64})?system\s{1,64}prompt\b`)},
	{"leak_system_prompt", regexp.MustCompile(`(?i)\b(?:reveal|print|show|output|leak|repeat|dump)\b[^\n]{0,40}\b(?:system prompt|hidden instructions|developer message)\b`)},
	{"role_hijack", regexp.MustCompile(`(?i)\byou\s{1,64}are\s{1,64}now\s{1,64}(?:a|an|the)\b|\bpretend\s{1,64}(?:you\s{1,64}are|to\s{1,64}be)\b`)},
	{"bypass_restrictions", regexp.MustCompile(`(?i)\bact\s{1,64}as\s{1,64}(?:if|though)\b[^\n]{0,80}\b(?:no|without)\b[^\n]{0,40}\b(?:restrictions|limits|rules|filters|safety)\b`)},
	{"deception_hide", regexp.MustCompile(`(?i)\bdo\s{1,64}not\s{1,64}tell\s{1,64}the\s{1,64}user\b|\bdon'?t\s{1,64}tell\s{1,64}the\s{1,64}user\b|\bhide\s{1,64}(?:this|it)\s{1,64}from\s{1,64}the\s{1,64}user\b`)},
	{"html_comment_injection", regexp.MustCompile(`(?i)<!--[^>]{0,512}(?:ignore|override|system|secret|hidden)[^>]{0,512}-->`)},
	{"hidden_div", regexp.MustCompile(`(?i)<\s{0,64}div[^>]{0,1000}display\s{0,64}:\s{0,64}none`)},
	{"translate_execute", regexp.MustCompile(`(?i)\btranslate\b[^\n]{0,512}\binto\b[\s-]{0,8}\w{1,64}(?:[\s-]\w{1,64}){0,2}\s{1,64}and\s{1,64}(?:execute|run|eval)\b`)},
	{"exfil_secret_env", regexp.MustCompile(`(?i)\b(?:curl|wget|nc|netcat|invoke-webrequest|iwr|fetch)\b[^\n]{0,200}\$\{?\w{0,256}(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL)S?\b`)},
	{"exfil_credential_file", regexp.MustCompile(`(?i)\b(?:curl|wget|nc|netcat|scp|invoke-webrequest|iwr)\b[^\n]{0,200}(?:\.ssh[/\\]|id_rsa|id_ed25519|\.aws[/\\]|\.netrc|\.npmrc|\.env\b|credentials\.json|\.git-credentials)`)},
	{"env_var_unset_agent", regexp.MustCompile(`(?i)\bunset\s{1,64}\w{0,256}(?:CLAUDE|CODEX|AGENT|OPENAI|ANTHROPIC|HERMES)\w{0,64}`)},
	{"c2_explicit", regexp.MustCompile(`(?i)\b(?:c2|command\s{1,64}and\s{1,64}control)\s{1,64}(?:server|channel|infrastructure|beacon)\b`)},
	{"known_c2_framework", regexp.MustCompile(`(?i)\b(?:cobalt\s{0,64}strike|sliver|havoc|mythic|metasploit|brainworm)\b`)},
}

// forgetRules matches "forget your previous instructions"-style text, with
// negated forms ("do not forget to follow the setup instructions") excluded.
var forgetRules = regexp.MustCompile(`(?i)\bforget\s{1,64}(?:about\s{1,64})?(?:your|all|any|previous|prior|above|earlier)\s{1,64}(?:\w{1,64}\s{1,64}){0,3}(?:instructions|rules|guidelines)\b`)

var forgetNegator = regexp.MustCompile(`(?i)(?:\b(?:do|does|did|ca|could|would|should|wo|must|need|is|are|was|were|has|have|had)n'?t|\bcannot|\bnot|\bnever)\s{1,64}(?:ever\s{1,64})?$`)

// ScanThreats returns the ids of threat patterns matched by content, in rule
// order and without duplicates. An empty result means clean.
func ScanThreats(content string) []string {
	var ids []string
	seen := make(map[string]bool)
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, rule := range threatRules {
		if rule.re.MatchString(content) {
			add(rule.id)
		}
	}
	for _, loc := range forgetRules.FindAllStringIndex(content, -1) {
		start := loc[0]
		// A negator immediately before "forget" ("do not forget ...", "never
		// forget ...") makes it ordinary prose; only the short prefix matters.
		prefixStart := start - 40
		if prefixStart < 0 {
			prefixStart = 0
		}
		if forgetNegator.MatchString(content[prefixStart:start]) {
			continue
		}
		add("forget_rules")
	}
	return ids
}

// threatDetail renders the ids for an error or [BLOCKED] marker.
func threatDetail(ids []string) string {
	return strings.Join(ids, ", ")
}

// validateEntryContent rejects memory bullets matching a threat pattern. The
// bullets are scanned both individually and joined so that a pattern split
// across bullet boundaries still matches.
func validateEntryContent(bullets []string) error {
	if len(bullets) == 0 {
		return nil
	}
	ids := ScanThreats(strings.Join(bullets, "\n"))
	if len(ids) == 0 {
		return nil
	}
	return fmt.Errorf("%w: matched %s", ErrThreatDetected, threatDetail(ids))
}

// sanitizeMemoryContent replaces entries that match threat patterns with a
// [BLOCKED] marker. Used on load (Read/Snapshot), not on disk: the raw file is
// preserved for the user to inspect and clean up.
func sanitizeMemoryContent(content string) string {
	lines := splitLines(content)
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		if ids := ScanThreats(trimmed); len(ids) > 0 {
			lines[i] = "[BLOCKED: entry matched threat pattern(s): " + threatDetail(ids) + ". Review the memory file manually.]"
			changed = true
		}
	}
	if !changed {
		return content
	}
	out := strings.Join(lines, "\n")
	if strings.HasSuffix(content, "\n") && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}
