package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/gateway"
)

// makeProfileHome creates <base>/profiles/<name> and returns its path.
func makeProfileHome(t *testing.T, base, name string) string {
	t.Helper()
	dir := filepath.Join(base, config.ProfilesDirName, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create profile home: %v", err)
	}
	return dir
}

// discordChatRoute routes one Discord channel to a profile.
func discordChatRoute(name, profile, chatID string) config.ProfileRoute {
	return config.ProfileRoute{Name: name, Platform: "discord", Profile: profile, ChatID: config.RouteID(chatID)}
}

// decodeCacheGateway pins presence-tracked scale_to_zero values (an explicit
// idle_timeout_minutes is only distinguishable through YAML decoding).
func decodeCacheGateway(t *testing.T, yamlText string) config.GatewayConfig {
	t.Helper()
	var cfg struct {
		Gateway config.GatewayConfig `yaml:"gateway"`
	}
	if err := yaml.Unmarshal([]byte(yamlText), &cfg); err != nil {
		t.Fatalf("decode gateway config: %v", err)
	}
	return cfg.Gateway
}

// cacheLoader is a fake profile loader counting calls and optionally blocking
// or failing.
type cacheLoader struct {
	mu      sync.Mutex
	calls   int
	dirs    []string
	block   chan struct{} // when non-nil, each load waits on it
	loadErr error
	onClose *atomic.Int32
}

func (l *cacheLoader) load(ctx context.Context, opts RuntimeOptions) (*Runtime, error) {
	l.mu.Lock()
	l.calls++
	l.dirs = append(l.dirs, opts.HomeDir)
	block := l.block
	err := l.loadErr
	l.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if opts.Role != RoleProfile {
		return nil, errors.New("test loader: expected RoleProfile")
	}
	return &Runtime{Profile: config.ProfileNameFromHome(opts.HomeDir), WorkDir: opts.HomeDir, Cfg: nil}, nil
}

func (l *cacheLoader) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// newTestCache builds a cache whose loader is fake; allowLocal governs the
// sandbox gate.
func newTestCache(t *testing.T, base string, primary *gateway.Resources, gw config.GatewayConfig, loader *cacheLoader) *ProfileCache {
	t.Helper()
	if primary == nil {
		primary = &gateway.Resources{Name: "default"}
	}
	return NewProfileCache(ProfileCacheOptions{
		BaseHome: base,
		Gateway:  gw,
		Primary:  primary,
		load:     loader.load,
	})
}

// chatIdentity is a Discord identity for one channel.
func chatIdentity(chatID string) gateway.RouteIdentity {
	return gateway.RouteIdentity{Platform: "discord", ChatIDs: []string{chatID}}
}

// TestProfileCacheNoRoutesIsPrimary pins the zero-change contract: with no
// routes (or no resolver behavior) every chat gets the primary resources and
// the loader is never invoked.
func TestProfileCacheNoRoutesIsPrimary(t *testing.T) {
	base := t.TempDir()
	primary := &gateway.Resources{Name: "default"}
	loader := &cacheLoader{}
	cache := newTestCache(t, base, primary, config.GatewayConfig{}, loader)

	res, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil || res != primary {
		t.Fatalf("ForChat = %v, %v; want primary, nil", res, err)
	}
	release()
	if loader.callCount() != 0 {
		t.Fatalf("loader calls = %d, want 0", loader.callCount())
	}
}

// TestProfileCachePrimaryUnmatched pins on_unmatched=primary: unmatched chats
// fall back to the primary resources, Hermes style.
func TestProfileCachePrimaryUnmatched(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	primary := &gateway.Resources{Name: "default"}
	loader := &cacheLoader{}
	gw := decodeCacheGateway(t, `
gateway:
  profile_routing:
    on_unmatched: primary
  profile_routes:
    - {name: r1, platform: discord, profile: guest, chat_id: "c1"}
`)
	cache := newTestCache(t, base, primary, gw, loader)
	res, release, err := cache.ForChat(context.Background(), chatIdentity("other"))
	if err != nil || res != primary {
		t.Fatalf("unmatched ForChat = %v, %v; want primary fallback", res, err)
	}
	release()
	// The default policy is deny.
	gw.ProfileRouting.OnUnmatched = ""
	cache = newTestCache(t, base, primary, gw, loader)
	if _, _, err := cache.ForChat(context.Background(), chatIdentity("other")); !errors.Is(err, gateway.ErrRouteUnmatched) {
		t.Fatalf("deny ForChat err = %v, want ErrRouteUnmatched", err)
	}
}

// TestProfileCacheSingleFlight pins §13.1: concurrent acquires of one profile
// load it once, share the bundle, and count leases.
func TestProfileCacheSingleFlight(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	loader := &cacheLoader{block: make(chan struct{})}
	gw := config.GatewayConfig{ProfileRoutes: []config.ProfileRoute{discordChatRoute("r1", "guest", "c1")}}
	cache := newTestCache(t, base, nil, gw, loader)
	cache.allowLocal = true

	const n = 5
	var wg sync.WaitGroup
	results := make([]*gateway.Resources, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
			if err != nil {
				errs[i] = err
				return
			}
			results[i] = res
			time.Sleep(5 * time.Millisecond)
			release()
		}(i)
	}
	// Let the goroutines reach the load, then release it.
	time.Sleep(30 * time.Millisecond)
	close(loader.block)
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if results[i] != results[0] {
			t.Fatalf("goroutine %d got a different bundle", i)
		}
	}
	if loader.callCount() != 1 {
		t.Fatalf("loader calls = %d, want 1", loader.callCount())
	}
	// A later acquire reuses the ready entry.
	res, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil || res != results[0] {
		t.Fatalf("reuse ForChat = %v, %v", res, err)
	}
	release()
	if loader.callCount() != 1 {
		t.Fatalf("loader calls after reuse = %d, want 1", loader.callCount())
	}
}

// TestProfileCacheFailedCooldown pins §4.2/§13.1: a failed load fails closed
// immediately for 30 seconds, then the profile is retried.
func TestProfileCacheFailedCooldown(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	loader := &cacheLoader{loadErr: errors.New("boom")}
	gw := config.GatewayConfig{ProfileRoutes: []config.ProfileRoute{discordChatRoute("r1", "guest", "c1")}}
	now := time.Now()
	cache := newTestCache(t, base, nil, gw, loader)
	cache.now = func() time.Time { return now }

	_, _, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if !errors.Is(err, gateway.ErrProfileUnavailable) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("first failure = %v", err)
	}
	_, _, err = cache.ForChat(context.Background(), chatIdentity("c1"))
	if !errors.Is(err, gateway.ErrProfileUnavailable) {
		t.Fatalf("cooldown failure = %v", err)
	}
	if loader.callCount() != 1 {
		t.Fatalf("loader calls during cooldown = %d, want 1", loader.callCount())
	}

	// After the cooldown the profile is retried and, once healthy, serves.
	loader.mu.Lock()
	loader.loadErr = nil
	loader.mu.Unlock()
	cache.allowLocal = true
	now = now.Add(profileFailedCooldown + time.Second)
	res, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil || res == nil {
		t.Fatalf("retry ForChat = %v, %v", res, err)
	}
	release()
	if loader.callCount() != 2 {
		t.Fatalf("loader calls after cooldown = %d, want 2", loader.callCount())
	}
}

// TestProfileCacheMissingHome pins fail-closed behavior for a route whose
// profile home does not exist.
func TestProfileCacheMissingHome(t *testing.T) {
	base := t.TempDir()
	loader := &cacheLoader{}
	gw := config.GatewayConfig{ProfileRoutes: []config.ProfileRoute{discordChatRoute("r1", "ghost", "c1")}}
	cache := newTestCache(t, base, nil, gw, loader)
	_, _, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if !errors.Is(err, gateway.ErrProfileUnavailable) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing home err = %v", err)
	}
	if loader.callCount() != 0 {
		t.Fatalf("loader ran for a missing home")
	}
}

// TestProfileCacheUnsandboxed pins the sandbox gate: a local-backend profile
// is refused unless allow_local_unsandboxed_profiles is on.
func TestProfileCacheUnsandboxed(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	loader := &cacheLoader{} // fake runtime has ExecBackend nil = local
	gw := config.GatewayConfig{ProfileRoutes: []config.ProfileRoute{discordChatRoute("r1", "guest", "c1")}}
	cache := newTestCache(t, base, nil, gw, loader)

	_, _, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if !errors.Is(err, ErrProfileUnsandboxed) || !errors.Is(err, gateway.ErrProfileUnavailable) {
		t.Fatalf("unsandboxed err = %v", err)
	}

	gw.ProfileRouting.AllowLocalUnsandboxedProfiles = true
	cache = newTestCache(t, base, nil, gw, loader)
	res, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil || res == nil {
		t.Fatalf("allow_local acquire = %v, %v", res, err)
	}
	release()
}

// TestProfileCacheIdleUnload pins §4.4: an idle profile unloads after the
// configured timeout, a leased one does not, and a busy eviction hook defers
// the unload.
func TestProfileCacheIdleUnload(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	loader := &cacheLoader{}
	gw := decodeCacheGateway(t, `
gateway:
  scale_to_zero:
    idle_timeout_minutes: 1
  profile_routes:
    - {name: r1, platform: discord, profile: guest, chat_id: "c1"}
`)
	now := time.Now()
	cache := newTestCache(t, base, nil, gw, loader)
	cache.allowLocal = true
	cache.now = func() time.Time { return now }

	res, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	_ = res

	// Leased: no unload even after the timeout.
	now = now.Add(2 * time.Minute)
	cache.reapOnce()
	if loader.callCount() != 1 {
		t.Fatal("leased profile was unloaded")
	}
	// Busy eviction hook: the unload is deferred and the entry stays ready.
	cache.SetEvictHook(func(context.Context, string, bool) bool { return false })
	release()
	now = now.Add(2 * time.Minute)
	cache.reapOnce()
	res2, release2, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil || res2 != res {
		t.Fatalf("after deferred unload ForChat = %v, %v; want the same ready bundle", res2, err)
	}
	release2()
	if loader.callCount() != 1 {
		t.Fatalf("loader calls after deferred unload = %d", loader.callCount())
	}
	// Idle and unblocked: unload, then reload on the next message.
	cache.SetEvictHook(func(context.Context, string, bool) bool { return true })
	now = now.Add(2 * time.Minute)
	cache.reapOnce()
	res3, release3, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil || res3 == res {
		t.Fatalf("after unload ForChat = %v, %v; want a fresh bundle", res3, err)
	}
	release3()
	if loader.callCount() != 2 {
		t.Fatalf("loader calls after reload = %d, want 2", loader.callCount())
	}
}

// TestProfileCacheIdleTimeoutZeroNeverUnloads pins the explicit-0 semantics.
func TestProfileCacheIdleTimeoutZeroNeverUnloads(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	loader := &cacheLoader{}
	gw := decodeCacheGateway(t, `
gateway:
  scale_to_zero:
    idle_timeout_minutes: 0
  profile_routes:
    - {name: r1, platform: discord, profile: guest, chat_id: "c1"}
`)
	now := time.Now()
	cache := newTestCache(t, base, nil, gw, loader)
	cache.allowLocal = true
	cache.now = func() time.Time { return now }
	_, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	now = now.Add(90 * 24 * time.Hour)
	cache.reapOnce()
	if len(cache.entries) != 1 {
		t.Fatalf("entries = %d after reap with idle timeout 0", len(cache.entries))
	}
}

// TestProfileCacheMaxResident pins §4.6: a new profile evicts the LRU idle
// one; when every resident profile is busy the acquire fails closed.
func TestProfileCacheMaxResident(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	makeProfileHome(t, base, "guest2")
	loader := &cacheLoader{}
	gw := config.GatewayConfig{
		ScaleToZero: config.ScaleToZeroConfig{MaxResidentProfiles: 1},
		ProfileRoutes: []config.ProfileRoute{
			discordChatRoute("r1", "guest", "c1"),
			discordChatRoute("r2", "guest2", "c2"),
		},
	}
	now := time.Now()
	cache := newTestCache(t, base, nil, gw, loader)
	cache.allowLocal = true
	cache.now = func() time.Time { return now }

	_, release1, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil {
		t.Fatalf("acquire guest: %v", err)
	}
	release1()
	now = now.Add(time.Second)
	res2, release2, err := cache.ForChat(context.Background(), chatIdentity("c2"))
	if err != nil || res2.ProfileName() != "guest2" {
		t.Fatalf("acquire guest2 = %v, %v", res2, err)
	}
	if loader.callCount() != 2 {
		t.Fatalf("loader calls = %d, want 2", loader.callCount())
	}
	// guest2 is leased: guest cannot evict it and must fail closed.
	_, _, err = cache.ForChat(context.Background(), chatIdentity("c1"))
	if !errors.Is(err, ErrProfileCapacity) || !errors.Is(err, gateway.ErrProfileUnavailable) {
		t.Fatalf("capacity err = %v", err)
	}
	release2()
	// Once released, guest evicts the idle guest2.
	now = now.Add(time.Second)
	if _, release3, err := cache.ForChat(context.Background(), chatIdentity("c1")); err != nil {
		t.Fatalf("acquire guest after release: %v", err)
	} else {
		release3()
	}
}

// TestProfileCacheCloseAll pins §13.4: shutdown closes every resident profile,
// refuses new acquires and cancels the reaper.
func TestProfileCacheCloseAll(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	makeProfileHome(t, base, "guest2")
	loader := &cacheLoader{}
	gw := config.GatewayConfig{ProfileRoutes: []config.ProfileRoute{
		discordChatRoute("r1", "guest", "c1"),
		discordChatRoute("r2", "guest2", "c2"),
	}}
	cache := newTestCache(t, base, nil, gw, loader)
	cache.allowLocal = true

	for _, chat := range []string{"c1", "c2"} {
		_, release, err := cache.ForChat(context.Background(), chatIdentity(chat))
		if err != nil {
			t.Fatalf("acquire %s: %v", chat, err)
		}
		release()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cache.CloseAll(ctx)
	if got := len(cache.entries); got != 0 {
		t.Fatalf("entries after CloseAll = %d", got)
	}
	if _, _, err := cache.ForChat(context.Background(), chatIdentity("c1")); !errors.Is(err, gateway.ErrProfileUnavailable) {
		t.Fatalf("ForChat after CloseAll = %v", err)
	}
	if cache.reaperCancel != nil {
		select {
		case <-cache.reaperDone:
		default:
			t.Fatal("reaper still running after CloseAll")
		}
	}
}

// readCacheState loads gateway-state.json from a base home for assertions.
func readCacheState(t *testing.T, base string) gatewayStateFile {
	t.Helper()
	state, _, err := readGatewayState(base)
	if err != nil {
		t.Fatalf("read gateway state: %v", err)
	}
	return state
}

// TestProfileCacheStateFile pins §4.8: the cache keeps <base>/gateway-state.json
// truthful across load, evict and shutdown so `gateway status` in another
// process sees the runtime.
func TestProfileCacheStateFile(t *testing.T) {
	base := t.TempDir()
	makeProfileHome(t, base, "guest")
	loader := &cacheLoader{}
	gw := decodeCacheGateway(t, `
gateway:
  scale_to_zero:
    idle_timeout_minutes: 1
  profile_routes:
    - {name: r1, platform: discord, profile: guest, chat_id: "c1"}
`)
	now := time.Now()
	cache := newTestCache(t, base, nil, gw, loader)
	cache.allowLocal = true
	cache.now = func() time.Time { return now }

	state := readCacheState(t, base)
	if state.PID != os.Getpid() || state.Routes != 1 || state.IdleTimeoutMinutes != 1 {
		t.Fatalf("initial state = %+v", state)
	}
	if len(state.Loaded) != 0 || len(state.Failed) != 0 {
		t.Fatalf("initial state lists profiles: %+v", state)
	}

	_, release, err := cache.ForChat(context.Background(), chatIdentity("c1"))
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	state = readCacheState(t, base)
	if len(state.Loaded) != 1 || state.Loaded[0].Name != "guest" || state.Loaded[0].State != "ready" {
		t.Fatalf("loaded state = %+v", state.Loaded)
	}

	now = now.Add(2 * time.Minute)
	cache.reapOnce()
	state = readCacheState(t, base)
	if len(state.Loaded) != 0 {
		t.Fatalf("state after eviction = %+v", state.Loaded)
	}

	// A failed profile shows up under failed with its cause.
	makeProfileHome(t, base, "ghost")
	loader.mu.Lock()
	loader.loadErr = errors.New("boom")
	loader.block = nil
	loader.mu.Unlock()
	ghostCfg := gw
	ghostCfg.ProfileRoutes = []config.ProfileRoute{discordChatRoute("r2", "ghost", "c2")}
	ghostCache := newTestCache(t, base, nil, ghostCfg, loader)
	ghostCache.allowLocal = true
	if _, _, err := ghostCache.ForChat(context.Background(), chatIdentity("c2")); err == nil {
		t.Fatal("ghost acquire succeeded")
	}
	state = readCacheState(t, base)
	if len(state.Failed) != 1 || state.Failed[0].Name != "ghost" || !strings.Contains(state.Failed[0].Error, "boom") {
		t.Fatalf("failed state = %+v", state.Failed)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cache.CloseAll(ctx)
	ghostCache.CloseAll(ctx)
}

// TestPrintGatewayRuntimeState pins the `gateway status` runtime section and
// its staleness rules (§4.8).
func TestPrintGatewayRuntimeState(t *testing.T) {
	base := t.TempDir()
	var buf strings.Builder
	printGatewayRuntimeState(&buf, base)
	if buf.Len() != 0 {
		t.Fatalf("absent state file printed %q", buf.String())
	}

	// A live state (this process) with a fresh mtime reads live.
	state := gatewayStateFile{
		PID:                os.Getpid(),
		StartedAt:          time.Now().Add(-time.Hour),
		Routes:             2,
		IdleTimeoutMinutes: 15,
		Loaded:             []gatewayProfileState{{Name: "guest", Home: "/h/guest", State: "ready"}},
	}
	if err := writeGatewayState(filepath.Join(base, gatewayStateFileName), state); err != nil {
		t.Fatalf("write state: %v", err)
	}
	buf.Reset()
	printGatewayRuntimeState(&buf, base)
	out := buf.String()
	if !strings.Contains(out, "Gateway runtime: live") || !strings.Contains(out, "profile guest: ready") {
		t.Fatalf("live output = %q", out)
	}

	// A dead pid reads stale.
	state.PID = 0
	if err := writeGatewayState(filepath.Join(base, gatewayStateFileName), state); err != nil {
		t.Fatalf("write state: %v", err)
	}
	buf.Reset()
	printGatewayRuntimeState(&buf, base)
	if out := buf.String(); !strings.Contains(out, "stale") {
		t.Fatalf("dead-pid output = %q", out)
	}
}

// TestLoadRuntimeRoleProfile pins §4.3/§4.5 with the real loader: a profile
// runtime works in <home>/workspace, holds the home lock until Close, and a
// second process-load of the same home is refused.
func TestLoadRuntimeRoleProfile(t *testing.T) {
	base := t.TempDir()
	home := makeProfileHome(t, base, "guest")
	ctx := context.Background()

	rt, err := LoadRuntime(ctx, RuntimeOptions{HomeDir: home, Role: RoleProfile})
	if err != nil {
		t.Fatalf("LoadRuntime(RoleProfile): %v", err)
	}
	if rt.Profile != "guest" {
		t.Fatalf("Profile = %q", rt.Profile)
	}
	wantWorkDir := filepath.Join(home, "workspace")
	if filepath.Clean(rt.WorkDir) != filepath.Clean(wantWorkDir) {
		t.Fatalf("WorkDir = %q, want %q", rt.WorkDir, wantWorkDir)
	}
	if info, err := os.Stat(rt.WorkDir); err != nil || !info.IsDir() {
		t.Fatalf("workspace missing: %v", err)
	}
	if rt.HomeLock == nil {
		t.Fatal("profile runtime holds no home lock")
	}

	if _, err := LoadRuntime(ctx, RuntimeOptions{HomeDir: home, Role: RoleProfile}); !errors.Is(err, config.ErrHomeLocked) {
		t.Fatalf("second load err = %v, want ErrHomeLocked", err)
	}

	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The lock is released: a fresh load succeeds.
	rt2, err := LoadRuntime(ctx, RuntimeOptions{HomeDir: home, Role: RoleProfile})
	if err != nil {
		t.Fatalf("LoadRuntime after Close: %v", err)
	}
	_ = rt2.Close()
	// The primary home is never locked.
	primary, err := LoadRuntime(ctx, RuntimeOptions{HomeDir: base})
	if err != nil {
		t.Fatalf("primary LoadRuntime: %v", err)
	}
	if primary.HomeLock != nil {
		t.Fatal("primary runtime holds a home lock")
	}
	_ = primary.Close()
}

// TestProfileExtraToolsExcludesCron pins §8.2: a profile runtime's extras
// never carry the cron management tool, while the primary runtime keeps it.
func TestProfileExtraToolsExcludesCron(t *testing.T) {
	rt := &Runtime{Cfg: config.DefaultConfig(), Store: nil}
	for _, tool := range rt.ProfileExtraTools() {
		if tool.Name() == "cronjob_manage" {
			t.Fatal("ProfileExtraTools contains cronjob_manage")
		}
	}
	// With a store, the primary extras include cronjob_manage.
	base := t.TempDir()
	primary, err := LoadRuntime(context.Background(), RuntimeOptions{HomeDir: base})
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}
	defer func() { _ = primary.Close() }()
	found := false
	for _, tool := range primary.ExtraTools(false) {
		if tool.Name() == "cronjob_manage" {
			found = true
		}
	}
	if !found {
		t.Fatal("primary ExtraTools is missing cronjob_manage")
	}
}
