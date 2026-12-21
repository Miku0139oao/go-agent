package mcpserve

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
)

func TestSettingsFromDefaults(t *testing.T) {
	s := SettingsFrom(config.MCPServeConfig{})
	if s.Listen != DefaultListen {
		t.Fatalf("Listen = %q, want %q", s.Listen, DefaultListen)
	}
	want := Limits{
		PerGuestPerDay:      DefaultPerGuestPerDay,
		PerGuestPerMinute:   DefaultPerGuestPerMinute,
		GlobalPerDay:        DefaultGlobalPerDay,
		PerGuestConcurrency: DefaultPerGuestConcurrent,
		ProConcurrency:      DefaultProConcurrency,
		GlobalConcurrency:   DefaultGlobalConcurrent,
	}
	if s.Limits != want {
		t.Fatalf("Limits = %+v, want %+v", s.Limits, want)
	}
	if s.Turn.Timeout != DefaultTimeoutSeconds*time.Second || s.Turn.MaxIterations != DefaultMaxIterations {
		t.Fatalf("Turn = %+v, want %ds/%d iterations", s.Turn, DefaultTimeoutSeconds, DefaultMaxIterations)
	}
	if s.Memory.MaxMessages != DefaultMemoryMessages || s.Memory.MaxChars != DefaultMemoryChars ||
		s.Memory.IdleReset != DefaultMemoryIdleHours*time.Hour {
		t.Fatalf("Memory = %+v, want defaults", s.Memory)
	}
	if s.MaxMessageChars != DefaultMaxMessageChars {
		t.Fatalf("MaxMessageChars = %d, want %d", s.MaxMessageChars, DefaultMaxMessageChars)
	}
}

func TestSettingsFromOverridesAndNegativeLimits(t *testing.T) {
	s := SettingsFrom(config.MCPServeConfig{
		Listen: "0.0.0.0:9999",
		Limits: config.MCPServeLimits{
			PerGuestPerDay:    -1,
			GlobalPerDay:      50,
			PerGuestPerMinute: 0,
		},
		Turn:            config.MCPServeTurn{TimeoutSeconds: 30, MaxIterations: 4},
		Memory:          config.MCPServeMemory{MaxMessages: 8, MaxChars: 4000, IdleResetHours: 1},
		MaxMessageChars: 500,
	})
	if s.Listen != "0.0.0.0:9999" {
		t.Fatalf("Listen = %q", s.Listen)
	}
	if s.Limits.PerGuestPerDay != -1 {
		t.Fatalf("negative per-guest limit was replaced: %+v", s.Limits)
	}
	if s.Limits.PerGuestPerMinute != DefaultPerGuestPerMinute {
		t.Fatalf("zero per-minute did not fall back to the default: %+v", s.Limits)
	}
	if s.Limits.GlobalPerDay != 50 {
		t.Fatalf("GlobalPerDay = %d", s.Limits.GlobalPerDay)
	}
	if s.Turn.Timeout != 30*time.Second || s.Turn.MaxIterations != 4 {
		t.Fatalf("Turn = %+v", s.Turn)
	}
	if s.Memory.MaxMessages != 8 || s.Memory.MaxChars != 4000 || s.Memory.IdleReset != time.Hour {
		t.Fatalf("Memory = %+v", s.Memory)
	}
	if s.MaxMessageChars != 500 {
		t.Fatalf("MaxMessageChars = %d", s.MaxMessageChars)
	}
}

func TestSettingsFromNegativeTimeoutAndIdleNever(t *testing.T) {
	s := SettingsFrom(config.MCPServeConfig{
		Turn:   config.MCPServeTurn{TimeoutSeconds: -5},
		Memory: config.MCPServeMemory{IdleResetHours: -1},
	})
	// A guest turn is never unbounded: a nonsensical timeout falls back to the
	// default instead of producing an already-expired deadline.
	if s.Turn.Timeout != DefaultTimeoutSeconds*time.Second {
		t.Fatalf("Timeout = %s, want the %ds default", s.Turn.Timeout, DefaultTimeoutSeconds)
	}
	// A negative idle reset disables the reset (0 means "unset" and takes the
	// 24h default).
	if s.Memory.IdleReset != 0 {
		t.Fatalf("IdleReset = %s, want 0 (never reset)", s.Memory.IdleReset)
	}
	if got := SettingsFrom(config.MCPServeConfig{}); got.Memory.IdleReset != DefaultMemoryIdleHours*time.Hour {
		t.Fatalf("default IdleReset = %s, want %dh", got.Memory.IdleReset, DefaultMemoryIdleHours)
	}
}

func TestValidateListen(t *testing.T) {
	cases := []struct {
		listen        string
		allowExternal bool
		want          string
		wantErr       string
	}{
		{listen: "", want: DefaultListen},
		{listen: "127.0.0.1:8071", want: "127.0.0.1:8071"},
		{listen: "localhost:9000", want: "localhost:9000"},
		{listen: "[::1]:8071", want: "[::1]:8071"},
		{listen: "0.0.0.0:8071", wantErr: "allow_external"},
		{listen: ":8071", wantErr: "allow_external"},
		{listen: "192.168.1.5:8071", wantErr: "allow_external"},
		{listen: "0.0.0.0:8071", allowExternal: true, want: "0.0.0.0:8071"},
		{listen: "not-an-address", wantErr: "invalid listen address"},
		{listen: "127.0.0.1", wantErr: "invalid listen address"},
	}
	for _, tc := range cases {
		got, err := ValidateListen(tc.listen, tc.allowExternal)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateListen(%q, %t) err = %v, want containing %q", tc.listen, tc.allowExternal, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ValidateListen(%q, %t): %v", tc.listen, tc.allowExternal, err)
		}
		if got != tc.want {
			t.Fatalf("ValidateListen(%q, %t) = %q, want %q", tc.listen, tc.allowExternal, got, tc.want)
		}
	}
}

func TestRateLimiterWindow(t *testing.T) {
	r := newRateLimiter()
	id := Identity{Client: "web", Guest: "g1"}
	now := time.Date(2026, 12, 11, 10, 0, 5, 0, time.UTC)

	for i := 0; i < 3; i++ {
		if ok, retry := r.allow(id, now, 3); !ok {
			t.Fatalf("allow %d refused (retry %d)", i, retry)
		}
	}
	ok, retry := r.allow(id, now, 3)
	if ok {
		t.Fatal("4th request allowed under a limit of 3")
	}
	if retry < 1 || retry > 55 {
		t.Fatalf("retryAfter = %d, want 1..55 seconds", retry)
	}

	// A different guest has its own window.
	if ok, _ := r.allow(Identity{Client: "web", Guest: "g2"}, now, 3); !ok {
		t.Fatal("second guest refused")
	}
	// The next minute starts a fresh window.
	if ok, _ := r.allow(id, now.Add(time.Minute), 3); !ok {
		t.Fatal("request refused in the next minute")
	}
	// Negative limit is unlimited.
	for i := 0; i < 10; i++ {
		if ok, _ := r.allow(id, now, -1); !ok {
			t.Fatal("negative limit refused a request")
		}
	}
}

func TestRateLimiterSweepsOldWindowsAndFailsClosed(t *testing.T) {
	r := newRateLimiter()
	r.maxEntries = 4
	now := time.Date(2026, 12, 11, 10, 0, 5, 0, time.UTC)
	for i := 0; i < 4; i++ {
		if ok, _ := r.allow(Identity{Client: "web", Guest: "spoof-" + strconv.Itoa(i)}, now, 100); !ok {
			t.Fatalf("fill %d refused", i)
		}
	}
	// At the cap with only current-minute entries: a new identity is refused
	// instead of growing the map.
	if ok, retry := r.allow(Identity{Client: "web", Guest: "new"}, now, 100); ok || retry < 1 {
		t.Fatalf("over-cap allow = (%t, retry %d), want fail-closed with retry", ok, retry)
	}
	// An identity already tracked still gets its own window.
	if ok, _ := r.allow(Identity{Client: "web", Guest: "spoof-0"}, now, 100); !ok {
		t.Fatal("tracked identity refused at the cap")
	}
	// Next minute: stale windows are swept (once) and the new identity fits.
	if ok, _ := r.allow(Identity{Client: "web", Guest: "fresh"}, now.Add(time.Minute), 100); !ok {
		t.Fatal("fresh identity refused after the minute rolled over")
	}
	r.mu.Lock()
	size := len(r.window)
	r.mu.Unlock()
	if size != 1 {
		t.Fatalf("window map has %d entries after sweep, want 1", size)
	}
	// The sweep runs at most once per minute: refilling the cap within the
	// same minute fails closed instead of sweeping again.
	next := now.Add(time.Minute)
	for i := 0; i < 3; i++ {
		if ok, _ := r.allow(Identity{Client: "web", Guest: "post-" + strconv.Itoa(i)}, next, 100); !ok {
			t.Fatalf("post-sweep fill %d refused", i)
		}
	}
	if ok, _ := r.allow(Identity{Client: "web", Guest: "post-full"}, next, 100); ok {
		t.Fatal("new identity allowed past the cap in the same minute after one sweep")
	}
}

func TestConcurrencyLimiter(t *testing.T) {
	c := newConcurrencyLimiter(1, 3)
	a := Identity{Client: "web", Guest: "a"}
	b := Identity{Client: "web", Guest: "b"}
	if !c.acquire(a) {
		t.Fatal("first acquire refused")
	}
	if c.acquire(a) {
		t.Fatal("per-guest cap ignored")
	}
	if !c.acquire(b) {
		t.Fatal("second guest refused under global cap 3")
	}
	c.release(a)
	if !c.acquire(a) {
		t.Fatal("acquire after release refused")
	}
	// Fill the global cap.
	c2 := newConcurrencyLimiter(10, 1)
	if !c2.acquire(a) {
		t.Fatal("global acquire 1 refused")
	}
	if c2.acquire(b) {
		t.Fatal("global cap ignored")
	}
	// Unlimited caps.
	c3 := newConcurrencyLimiter(-1, -1)
	for i := 0; i < 5; i++ {
		if !c3.acquire(a) {
			t.Fatal("unlimited limiter refused")
		}
	}
	c3.release(a)
}

func TestValidGuestID(t *testing.T) {
	for _, ok := range []string{"u-123", "A.b_c", "shared", "conv_0123456789abcdef"} {
		if !ValidGuestID(ok) {
			t.Fatalf("ValidGuestID(%q) = false", ok)
		}
	}
	bad := []string{"", " ", "a b", "guest|other", "gäste", strings.Repeat("a", 129)}
	for _, id := range bad {
		if ValidGuestID(id) {
			t.Fatalf("ValidGuestID(%q) = true", id)
		}
	}
	if !validConversationID(newConversationID()) {
		t.Fatal("minted conversation id is not valid")
	}
}
