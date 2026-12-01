// Package redact scrubs credentials from text before it is logged, rendered
// in the terminal, or sent to a model.
//
// It works in two layers:
//
//  1. Exact runtime secrets registered with RegisterSecret (API keys loaded
//     from .env, tokens captured from tool output, ...), matched literally.
//  2. A small curated set of compiled patterns for well-known credential
//     formats: PEM private keys, OpenAI/Anthropic-style API keys, GitHub and
//     Slack tokens, Discord bot tokens, AWS access key IDs, Authorization
//     headers, credentials embedded in URIs, and sensitive KEY=VALUE
//     assignments.
//
// The pattern set is deliberately conservative: precision matters more than
// recall because mangling ordinary text is worse than missing an exotic
// credential format. Runtime secrets have no such limitation, so registering
// values is the most reliable defence.
package redact

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// Placeholder replaces every redacted secret.
const Placeholder = "[REDACTED]"

// minSecretRunes is the shortest runtime secret RegisterSecret accepts.
// Shorter values are almost always ordinary words ("error", "true", "8080")
// and redacting every occurrence would mangle normal text.
const minSecretRunes = 8

// Redactor holds registered runtime secrets and applies them plus the curated
// patterns. The zero value is usable; New returns an equivalent instance. All
// methods are safe for concurrent use.
type Redactor struct {
	mu sync.RWMutex
	// secrets holds distinct secret values sorted longest first, so a secret
	// that contains another secret is replaced before its substring can
	// produce a partial replacement. The slice is copy-on-write: readers may
	// keep a reference after releasing the lock.
	secrets []string
}

// New returns an empty Redactor.
func New() *Redactor {
	return &Redactor{}
}

// RegisterSecret records secret as an exact value to redact. Empty values and
// values shorter than 8 runes are ignored so that common words are not
// mangled. Registering the same secret twice is a no-op.
func (r *Redactor) RegisterSecret(secret string) {
	if secret == "" || utf8.RuneCountInString(secret) < minSecretRunes {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.secrets {
		if existing == secret {
			return
		}
	}
	next := make([]string, len(r.secrets)+1)
	copy(next, r.secrets)
	next[len(r.secrets)] = secret
	sort.Slice(next, func(i, j int) bool {
		if len(next[i]) != len(next[j]) {
			return len(next[i]) > len(next[j])
		}
		return next[i] < next[j]
	})
	r.secrets = next
}

// RegisterSecrets registers every value; short values are ignored.
func (r *Redactor) RegisterSecrets(secrets ...string) {
	for _, secret := range secrets {
		r.RegisterSecret(secret)
	}
}

// Redact returns input with registered secrets and recognised credential
// patterns replaced by Placeholder. Input with nothing to redact is returned
// unchanged.
func (r *Redactor) Redact(input string) string {
	if input == "" {
		return input
	}
	r.mu.RLock()
	secrets := r.secrets
	r.mu.RUnlock()

	out := input
	for _, secret := range secrets {
		out = strings.ReplaceAll(out, secret, Placeholder)
	}
	for _, p := range fixedPatterns {
		out = p.re.ReplaceAllString(out, p.repl)
	}
	return redactEnvAssignments(out)
}

// replacement is one compiled pattern and its replacement template.
type replacement struct {
	re   *regexp.Regexp
	repl string
}

// fixedPatterns are the curated high-precision credential formats. Order is
// mostly irrelevant because replacements produce Placeholder, which no other
// pattern matches; specific key prefixes are listed before the generic "sk-"
// form for clarity.
var fixedPatterns = []replacement{
	// PEM private key blocks (complete or truncated without END footer).
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), Placeholder},
	{regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*`), Placeholder},
	// Anthropic and OpenAI project keys before the generic "sk-" form.
	{regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`), Placeholder},
	{regexp.MustCompile(`sk-proj-[A-Za-z0-9_-]{20,}`), Placeholder},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`), Placeholder},
	// GitHub personal-access, OAuth, app, server and refresh tokens.
	{regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`), Placeholder},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`), Placeholder},
	// Discord bot tokens: base64 user ID, timestamp, HMAC signature.
	{regexp.MustCompile(`\b[A-Za-z0-9_-]{24,28}\.[A-Za-z0-9_-]{6}\.[A-Za-z0-9_-]{27,}\b`), Placeholder},
	// AWS access key IDs.
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), Placeholder},
	// Slack bot/user/app/refresh tokens.
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`), Placeholder},
	// Google OAuth access tokens (ya29....) and refresh tokens (1//...).
	{regexp.MustCompile(`\bya29\.[A-Za-z0-9_-]{20,}`), Placeholder},
	{regexp.MustCompile(`\b1//[A-Za-z0-9_-]{20,}`), Placeholder},
	// Google OAuth client secrets.
	{regexp.MustCompile(`\bGOCSPX-[A-Za-z0-9_-]{10,}\b`), Placeholder},
	// URI userinfo keeps the user name, drops the password; excludes URL/JSON/HTML delimiters.
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@?#"',<>()[\]{};]+:)([^/\s@?#"',<>()[\]{};]+)(@)`), "${1}" + Placeholder + "${3}"},
}

// authHeaderPattern matches Authorization headers while preserving scheme and
// skipping env placeholders like ${TOKEN} and already-redacted [REDACTED].
var authHeaderPattern = regexp.MustCompile(`(?i)(Authorization["']?\s*:\s*["']?(?:Bearer|Basic|Bot)\s+)(\[REDACTED\]|\$\{[A-Za-z_][A-Za-z0-9_]*\}|[^\s"',;)}\]<>]+)`)

// envAssignmentPattern matches UPPER_SNAKE_CASE sensitive env assignments
// (avoiding camelCase source identifiers like MaxTokens or lowercase code
// variables like token = strings.TrimSpace(...)), supporting quoted values
// with spaces as well as unquoted values.
var envAssignmentPattern = regexp.MustCompile(
	`\b((?:[A-Z][A-Z0-9_]*)?(?:API_KEY|SECRET|TOKEN|PASSWORD|PASSWD|PRIVATE_KEY)(?:_[A-Z0-9_]+)?\b[ \t]*=[ \t]*)(?:"([^"\r\n]{8,})"|'([^'\r\n]{8,})'|(\[REDACTED\]|\$\{[A-Za-z_][A-Za-z0-9_]*\}|[^\s"',;)}\]=]{8,}))`)

var envPlaceholderPattern = regexp.MustCompile(`^\$(?:\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)

func redactAuthHeaders(input string) string {
	matches := authHeaderPattern.FindAllStringSubmatchIndex(input, -1)
	if len(matches) == 0 {
		return input
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		value := input[m[4]:m[5]]
		if shouldSkipValue(value) {
			continue
		}
		b.WriteString(input[last:m[0]])
		b.WriteString(input[m[2]:m[3]])
		b.WriteString(Placeholder)
		last = m[1]
	}
	b.WriteString(input[last:])
	return b.String()
}

// redactEnvAssignments replaces the value of sensitive KEY=VALUE assignments,
// leaving the key intact. Values that are already Placeholder, or that are
// shell/env placeholders such as ${VAR} or $VAR, are left alone so config
// templates survive redaction.
func redactEnvAssignments(input string) string {
	input = redactAuthHeaders(input)
	matches := envAssignmentPattern.FindAllStringSubmatchIndex(input, -1)
	if len(matches) == 0 {
		return input
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		// Submatch groups: [2:4]=prefix, [4:6]=double-quoted, [6:8]=single-quoted, [8:10]=unquoted.
		var value, quote string
		switch {
		case m[4] >= 0:
			value, quote = input[m[4]:m[5]], `"`
		case m[6] >= 0:
			value, quote = input[m[6]:m[7]], `'`
		default:
			value = input[m[8]:m[9]]
		}
		if shouldSkipValue(value) {
			continue
		}
		b.WriteString(input[last:m[0]])
		b.WriteString(input[m[2]:m[3]])
		b.WriteString(quote)
		b.WriteString(Placeholder)
		b.WriteString(quote)
		last = m[1]
	}
	b.WriteString(input[last:])
	return b.String()
}

// shouldSkipValue reports whether an assignment value must be preserved:
// already-redacted text and strict shell/env placeholders ($VAR / ${VAR}) are
// not secrets, whereas passwords starting with '$' (like $2a$... hashes) are.
func shouldSkipValue(value string) bool {
	if value == Placeholder {
		return true
	}
	return envPlaceholderPattern.MatchString(value)
}

// defaultRedactor backs the package-level helpers.
var defaultRedactor = New()

// Default returns the process-wide Redactor used by the package-level helpers.
func Default() *Redactor {
	return defaultRedactor
}

// RegisterSecret registers an exact secret with the default Redactor.
func RegisterSecret(secret string) {
	defaultRedactor.RegisterSecret(secret)
}

// Redact scrubs input with the default Redactor.
func Redact(input string) string {
	return defaultRedactor.Redact(input)
}
