package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/auth"
	"github.com/Miku0139oao/go-agent/internal/config"
)

func TestFormatAuthStatus(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultConfig()
	cfg.Auth = config.AuthConfig{Mode: config.AuthModeSubscription, Provider: "claude"}
	creds := []*auth.Credential{
		{
			Provider:     "claude",
			AccessToken:  "access-token-abcdef",
			RefreshToken: "refresh-token-abcdef",
			ExpiresAt:    now.Add(6 * time.Hour),
			AccountEmail: "me@example.com",
			PlanType:     "max",
		},
		{
			Provider:     "codex",
			AccessToken:  "access-token-abcdef",
			RefreshToken: "refresh-token-abcdef",
			ExpiresAt:    now.Add(time.Minute),
		},
	}
	out := formatAuthStatus(cfg, creds, "/home/x/.go-agent/auth", now)
	for _, want := range []string{
		"auth mode: subscription",
		"subscription provider: claude",
		"auth dir: /home/x/.go-agent/auth",
		"me@example.com",
		"max",
		"valid",
		"refresh due",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "gemini") || !strings.Contains(out, "antigravity") {
		t.Fatalf("status output omits supported providers:\n%s", out)
	}

	empty := formatAuthStatus(cfg, nil, "/auth", now)
	if !strings.Contains(empty, "not logged in") || !strings.Contains(empty, "go-agent login") {
		t.Fatalf("empty status lacks guidance:\n%s", empty)
	}
}

func TestAuthCredentialState(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		cred *auth.Credential
		want string
	}{
		{"nil", nil, "not logged in"},
		{"valid", &auth.Credential{ExpiresAt: now.Add(time.Hour)}, "valid"},
		{"refresh due", &auth.Credential{ExpiresAt: now.Add(time.Minute), RefreshToken: "refresh-token"}, "refresh due"},
		{"expired with refresh", &auth.Credential{ExpiresAt: now.Add(-time.Hour), RefreshToken: "refresh-token"}, "refresh due"},
		{"expired without refresh", &auth.Credential{ExpiresAt: now.Add(-time.Hour)}, "expired (login required)"},
		{"unknown expiry with refresh", &auth.Credential{RefreshToken: "refresh-token"}, "refreshable"},
		{"unknown expiry without refresh", &auth.Credential{}, "expired (login required)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authCredentialState(tc.cred, now); got != tc.want {
				t.Fatalf("authCredentialState = %q, want %q", got, tc.want)
			}
		})
	}
}
