package redact

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

const redacted = "[REDACTED]"

func TestPlaceholderValue(t *testing.T) {
	if Placeholder != redacted {
		t.Fatalf("Placeholder = %q, want %q", Placeholder, redacted)
	}
}

func TestRedactPatterns(t *testing.T) {
	pemRSA := "-----BEGIN RSA PRIVATE KEY-----\n" +
		"MIIEowIBAAKCAQEA7exampleexampleexample\n" +
		"-----END RSA PRIVATE KEY-----"
	pemPKCS8 := "-----BEGIN PRIVATE KEY-----\n" +
		"c2VjcmV0LWNvbnRlbnQ=\n" +
		"-----END PRIVATE KEY-----"

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "pem rsa block",
			input: "key follows:\n" + pemRSA + "\nafter",
			want:  "key follows:\n" + redacted + "\nafter",
		},
		{
			name:  "pem pkcs8 block",
			input: pemPKCS8,
			want:  redacted,
		},
		{
			name:  "anthropic key",
			input: "key sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789 done",
			want:  "key " + redacted + " done",
		},
		{
			name:  "openai project key",
			input: "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789",
			want:  redacted,
		},
		{
			name:  "generic openai-style key",
			input: "token=sk-abcdefghijklmnopqrstuvwxyz012345",
			want:  "token=" + redacted,
		},
		{
			name:  "short sk prefix untouched",
			input: "my sk-test key",
			want:  "my sk-test key",
		},
		{
			name:  "github personal token",
			input: strings.Join([]string{"ghp", "abcdefghijklmnopqrstuvwxyz0123456789"}, "_"),
			want:  redacted,
		},
		{
			name:  "github fine grained token",
			input: strings.Join([]string{"github", "pat", "11ABCDEFGabcdefghijkl", "0123456789"}, "_"),
			want:  redacted,
		},
		{
			name:  "discord bot token",
			input: strings.Join([]string{"MTIzNDU2Nzg5MDEyMzQ1Njc4OTA", "GhIjKl", "abcdefghijklmnopqrstuvwxyzA"}, "."),
			want:  redacted,
		},
		{
			name:  "aws access key id",
			input: strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, ""),
			want:  redacted,
		},
		{
			name:  "slack token",
			input: strings.Join([]string{"xoxb", "123456789012", "abcdefghijklmnop"}, "-"),
			want:  redacted,
		},
		{
			name:  "google oauth access token",
			input: "token " + strings.Join([]string{"ya29", "a0AfH6SMBexampleexampleexample1234"}, ".") + " end",
			want:  "token " + redacted + " end",
		},
		{
			name:  "google oauth refresh token",
			input: strings.Join([]string{"1//0gExampleRefreshTokenExampleExample1234"}, ""),
			want:  redacted,
		},
		{
			name:  "google oauth client secret",
			input: strings.Join([]string{"GOCSPX", "abcdefghijklmnop1234"}, "-"),
			want:  redacted,
		},
		{
			name:  "authorization bearer",
			input: "Authorization: Bearer abcdef123456789",
			want:  "Authorization: Bearer " + redacted,
		},
		{
			name:  "authorization basic case insensitive",
			input: "authorization: basic dXNlcjpwYXNzd29yZA==",
			want:  "authorization: basic " + redacted,
		},
		{
			name:  "authorization bot",
			input: "Authorization: Bot MTIzNDU2.NzY1",
			want:  "Authorization: Bot " + redacted,
		},
		{
			name:  "uri credentials",
			input: "postgres://admin:hunter2pass@db.example.com:5432/main",
			want:  "postgres://admin:" + redacted + "@db.example.com:5432/main",
		},
		{
			name:  "uri credentials with https",
			input: "https://user:tokenvalue123@example.com/path?q=1",
			want:  "https://user:" + redacted + "@example.com/path?q=1",
		},
		{
			name:  "env assignment unquoted",
			input: "OPENAI_API_KEY=abcdefgh12345",
			want:  "OPENAI_API_KEY=" + redacted,
		},
		{
			name:  "env assignment quoted with export",
			input: `export MY_SECRET_TOKEN="supersecretvalue"`,
			want:  `export MY_SECRET_TOKEN="` + redacted + `"`,
		},
		{
			name:  "env assignment single quoted",
			input: "DB_PASSWORD='p@ssw0rd!'",
			want:  "DB_PASSWORD='" + redacted + "'",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := New().Redact(tc.input); got != tc.want {
				t.Fatalf("Redact(%q) = %q, want %q", tc.input, got, tc.want)
			}
			// Redaction is idempotent.
			if got := New().Redact(tc.want); got != tc.want {
				t.Fatalf("second Redact changed %q to %q", tc.want, got)
			}
		})
	}
}

func TestEnvAssignmentSkipsPlaceholders(t *testing.T) {
	cases := []string{
		"OPENAI_API_KEY=${OPENAI_API_KEY}",
		"API_TOKEN=$SOME_TOKEN_VAR",
		"SECRET_KEY=[REDACTED]",
		`PASSWORD="[REDACTED]"`,
		"PASSWORD=short",
		"MAX_TOKENS=4096",
		"PATH=/usr/local/bin",
		"TOKEN=",
	}
	for _, input := range cases {
		if got := New().Redact(input); got != input {
			t.Errorf("Redact(%q) = %q, want unchanged", input, got)
		}
	}
}

func TestOrdinaryTextUntouched(t *testing.T) {
	inputs := []string{
		`func main() { fmt.Println("hello, world") }`,
		"The quick brown fox jumps over the lazy dog.",
		"See https://example.com/docs/getting-started for details.",
		"User id 123e4567-e89b-12d3-a456-426614174000 is valid.",
		"contact us at hello@example.com",
		"2026-12-01T10:00:00Z",
		"SELECT * FROM messages WHERE id = 42;",
		"a = b + c",
		"",
	}
	for _, input := range inputs {
		if got := New().Redact(input); got != input {
			t.Errorf("Redact(%q) = %q, want unchanged", input, got)
		}
	}
}

func TestRegisterSecret(t *testing.T) {
	r := New()
	r.RegisterSecret("mysupersecretvalue")
	got := r.Redact("before mysupersecretvalue after")
	want := "before " + redacted + " after"
	if got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}

	// Registering twice is harmless.
	r.RegisterSecret("mysupersecretvalue")
	if got := r.Redact("mysupersecretvalue"); got != redacted {
		t.Fatalf("after duplicate registration = %q", got)
	}

	// Short and empty values are ignored so ordinary words survive.
	for _, short := range []string{"", "short", "1234567"} {
		r.RegisterSecret(short)
	}
	if got := r.Redact("short and 1234567 survive"); got != "short and 1234567 survive" {
		t.Fatalf("short secret mangled text: %q", got)
	}

	// Exactly eight runes is accepted.
	r.RegisterSecret("12345678")
	if got := r.Redact("x 12345678 y"); got != "x "+redacted+" y" {
		t.Fatalf("eight-rune secret not redacted: %q", got)
	}
}

func TestRegisterSecretsLongestFirst(t *testing.T) {
	r := New()
	r.RegisterSecrets("abcdefgh12345678", "abcdefgh12345678XYZ")
	// If the shorter secret were replaced first the trailing "XYZ" would
	// survive, so this also pins the longest-first ordering.
	got := r.Redact("x abcdefgh12345678XYZ y")
	want := "x " + redacted + " y"
	if got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}
}

func TestRegisterSecretsVariadic(t *testing.T) {
	r := New()
	r.RegisterSecrets("first-secret-value", "second-secret-value")
	got := r.Redact("a first-secret-value b second-secret-value c")
	want := "a " + redacted + " b " + redacted + " c"
	if got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}
}

func TestExactSecretBeatsPatterns(t *testing.T) {
	r := New()
	// An opaque secret that matches no curated pattern is still removed.
	r.RegisterSecret("opaque runtime credential")
	got := r.Redact("use opaque runtime credential here")
	if strings.Contains(got, "opaque runtime credential") {
		t.Fatalf("runtime secret survived: %q", got)
	}
}

func TestDefaultHelpers(t *testing.T) {
	if Default() == nil {
		t.Fatal("Default() = nil")
	}
	const secret = "default-redactor-secret-42"
	RegisterSecret(secret)
	got := Redact("value " + secret + " here")
	if strings.Contains(got, secret) {
		t.Fatalf("package RegisterSecret did not redact: %q", got)
	}
	if !strings.Contains(got, Placeholder) {
		t.Fatalf("missing placeholder: %q", got)
	}
	// The package helper and Default() share state.
	if got := Default().Redact(secret); got != Placeholder {
		t.Fatalf("Default().Redact = %q, want %q", got, Placeholder)
	}
}

func TestZeroValueRedactor(t *testing.T) {
	var r Redactor
	r.RegisterSecret("zero-value-secret")
	if got := r.Redact("zero-value-secret"); got != Placeholder {
		t.Fatalf("zero value Redact = %q", got)
	}
}

func TestConcurrentRegisterAndRedact(t *testing.T) {
	r := New()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				r.RegisterSecret(fmt.Sprintf("concurrent-secret-%d-%d-value", i, j))
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				out := r.Redact(fmt.Sprintf("text %d-%d sk-ant-api03-abcdefghijklmnopqrstuvwxyz", i, j))
				if !strings.Contains(out, Placeholder) {
					t.Errorf("concurrent Redact missed the key pattern: %q", out)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	if got := r.Redact("concurrent-secret-3-7-value"); got != Placeholder {
		t.Fatalf("concurrently registered secret not redacted: %q", got)
	}
}
