package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/gateway"
	"github.com/Miku0139oao/go-agent/internal/retention"
)

// Profile cache limits (§13.5).
const (
	// profileLoadConcurrency bounds how many profiles load at once.
	profileLoadConcurrency = 2
	// profileLoadTimeout bounds one profile load (config, store, MCP).
	profileLoadTimeout = 60 * time.Second
	// profileCloseTimeout bounds unloading one profile runtime.
	profileCloseTimeout = 30 * time.Second
	// profileFailedCooldown keeps a failed profile from being retried for a
	// while; messages arriving in between fail closed immediately.
	profileFailedCooldown = 30 * time.Second
	// profileIdleReapInterval is how often the reaper looks for idle profiles.
	profileIdleReapInterval = 60 * time.Second
	// profileRetentionTimeout bounds the one retention sweep a profile runs
	// when it loads (§6.5).
	profileRetentionTimeout = 10 * time.Second
)

// Profile cache errors. Every failure to serve a matched route is wrapped in
// gateway.ErrProfileUnavailable for the router; these sentinels identify the
// cause for tests and logs.
var (
	// ErrProfileUnsandboxed reports a profile whose sandbox backend is local
	// while allow_local_unsandboxed_profiles is off. A local profile shares
	// this process and can read the primary home's credentials, so it is
	// refused by default.
	ErrProfileUnsandboxed = errors.New("profile has no sandbox (sandbox.backend is local or empty); set a docker/ssh backend or allow_local_unsandboxed_profiles")
	// ErrProfileCapacity reports that a new profile would exceed
	// max_resident_profiles and every resident profile is busy.
	ErrProfileCapacity = errors.New("profile capacity reached and every resident profile is busy")
	// ErrProfilePoisoned reports a profile whose runtime failed to close; it
	// is never reloaded in this process (restart the gateway).
	ErrProfilePoisoned = errors.New("profile runtime failed to close and is poisoned until the gateway restarts")
)

// entryState is one profile entry's lifecycle state. New acquires wait while
// an entry is loading or closing, then re-inspect it.
type entryState int

const (
	entryLoading entryState = iota
	entryReady
	entryClosing
	entryFailed
)

// profileEntry is one resident (or loading/failed) profile.
type profileEntry struct {
	name string
	// home is the canonical home key (case-folded on Windows/macOS).
	home string
	// dir is the home directory as resolved, for LoadRuntime.
	dir string

	state entryState
	rt    *Runtime
	// bundle is the gateway resources assembled from rt once ready.
	bundle *gateway.Resources

	// refs counts leases held by in-flight messages; lastUsed drives idle
	// eviction. Both are guarded by ProfileCache.mu.
	refs     int
	lastUsed time.Time

	// loadDone is closed once the load settles (success or failure).
	loadDone chan struct{}
	// closeDone is non-nil while a close is in progress and is closed when it
	// settles (removed, poisoned, or aborted as busy).
	closeDone chan struct{}

	err      error
	failedAt time.Time
	poisoned bool
}

// ProfileCacheOptions configures a ProfileCache.
type ProfileCacheOptions struct {
	// BaseHome is the base home holding profiles/<name> and the route table.
	BaseHome string
	// Gateway is the base home's gateway configuration (routes, policy,
	// scale_to_zero).
	Gateway config.GatewayConfig
	// Primary is the primary home's resources, returned for chats that are not
	// routed to a profile.
	Primary *gateway.Resources
	// Logger receives load/evict diagnostics. Optional.
	Logger *slog.Logger

	// Test hooks (unexported on purpose): load overrides LoadRuntime and
	// reapInterval/now tighten the reaper.
	load         func(context.Context, RuntimeOptions) (*Runtime, error)
	reapInterval time.Duration
	now          func() time.Time
}

// ProfileCache lazily loads profile runtimes on demand and unloads them when
// idle. It implements gateway.ProfileResolver: one gateway process serves the
// primary home plus any number of routed profiles, each with its own runtime,
// store, workspace and MCP connections.
//
// Lock ordering (§13.2): cache.mu is never held while a runtime loads or
// closes, while the router's eviction hook runs, or while waiting on a home
// lock. The eviction hook runs after cache.mu is released, so the router may
// take its per-chat mutexes freely.
type ProfileCache struct {
	mu        sync.Mutex
	entries   map[string]*profileEntry // canonical home
	baseHome  string
	baseCanon string
	primary   *gateway.Resources
	// primaryStateDB is the canonical primary state database path; a profile
	// whose state.db resolves to it is refused (§6.4).
	primaryStateDB string

	table       *gateway.ProfileRouteTable
	onUnmatched string
	allowLocal  bool
	maxResident int
	idleTimeout time.Duration

	sem chan struct{} // load semaphore, profileLoadConcurrency

	logger *slog.Logger
	closed bool

	// evictMu serializes evictions so one close never races another.
	evictMu sync.Mutex
	// evict is the router hook that detaches chats from a profile before its
	// runtime closes.
	evict func(ctx context.Context, profileName string, force bool) bool

	// refsChanged wakes CloseAll when a lease is released.
	refsChanged chan struct{}

	reaperCancel context.CancelFunc
	reaperDone   chan struct{}

	// statePath is <base>/gateway-state.json; lifecycle events and the
	// maintenance tick rewrite it atomically for `gateway status`.
	statePath string
	startedAt time.Time

	load         func(context.Context, RuntimeOptions) (*Runtime, error)
	now          func() time.Time
	reapInterval time.Duration
}

// NewProfileCache builds the cache for a gateway process. Routes and policy
// come from the base home's gateway configuration; the table is compiled once
// and the idle reaper starts only when there are enabled routes.
func NewProfileCache(opts ProfileCacheOptions) *ProfileCache {
	base := strings.TrimSpace(opts.BaseHome)
	now := opts.now
	if now == nil {
		now = time.Now
	}
	reapInterval := opts.reapInterval
	if reapInterval <= 0 {
		reapInterval = profileIdleReapInterval
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	c := &ProfileCache{
		entries:      make(map[string]*profileEntry),
		baseHome:     base,
		baseCanon:    canonicalPath(base),
		primary:      opts.Primary,
		table:        gateway.NewProfileRouteTable(opts.Gateway.ProfileRoutes, opts.Gateway.ProfileRouting.EffectiveOnUnmatched()),
		onUnmatched:  opts.Gateway.ProfileRouting.EffectiveOnUnmatched(),
		allowLocal:   opts.Gateway.ProfileRouting.AllowLocalUnsandboxedProfiles,
		maxResident:  opts.Gateway.ScaleToZero.EffectiveMaxResident(),
		idleTimeout:  opts.Gateway.ScaleToZero.EffectiveIdleTimeout(),
		sem:          make(chan struct{}, profileLoadConcurrency),
		logger:       logger,
		refsChanged:  make(chan struct{}, 1),
		statePath:    filepath.Join(base, gatewayStateFileName),
		startedAt:    now(),
		load:         opts.load,
		now:          now,
		reapInterval: reapInterval,
	}
	if c.load == nil {
		c.load = LoadRuntime
	}
	if opts.Primary != nil && opts.Primary.Paths.StateDB != "" {
		c.primaryStateDB = canonicalPath(opts.Primary.Paths.StateDB)
	}
	if len(opts.Gateway.ProfileRoutes) > 0 {
		// The maintenance loop both reaps idle profiles and refreshes the
		// state file's mtime; `gateway status` treats an old file as stale.
		reaperCtx, cancel := context.WithCancel(context.Background())
		c.reaperCancel = cancel
		c.reaperDone = make(chan struct{})
		go c.reapLoop(reaperCtx)
		c.writeState()
	}
	return c
}

// SetEvictHook installs the router hook that detaches a profile's chats
// before its runtime closes. It must be set before the cache can evict (the
// gateway wires it right after building the router).
func (c *ProfileCache) SetEvictHook(fn func(ctx context.Context, profileName string, force bool) bool) {
	if c == nil {
		return
	}
	c.evictMu.Lock()
	c.evict = fn
	c.evictMu.Unlock()
}

// HasRoutes reports whether the cache was built with enabled routes.
func (c *ProfileCache) HasRoutes() bool {
	return c != nil && c.table.HasEnabled()
}

// ForChat implements gateway.ProfileResolver: it maps one inbound identity to
// the resources of the profile that should serve it. With no enabled routes
// every chat is primary, so a route-less gateway behaves exactly as before.
func (c *ProfileCache) ForChat(ctx context.Context, id gateway.RouteIdentity) (*gateway.Resources, func(), error) {
	if c == nil || c.primary == nil || !c.table.HasEnabled() {
		return c.primaryResources(), func() {}, nil
	}
	name, ok := c.table.Match(id)
	if !ok {
		switch c.onUnmatched {
		case config.OnUnmatchedPrimary:
			return c.primaryResources(), func() {}, nil
		default:
			return nil, nil, fmt.Errorf("%w (%s)", gateway.ErrRouteUnmatched, id.Platform)
		}
	}
	if strings.TrimSpace(name) == "" || name == config.DefaultProfileName {
		// A route pointing at "default" means the primary home directly; it
		// never enters the cache.
		return c.primaryResources(), func() {}, nil
	}
	return c.acquire(ctx, name)
}

// primaryResources returns the primary bundle, or an empty one for a
// zero-value cache (tests).
func (c *ProfileCache) primaryResources() *gateway.Resources {
	if c == nil || c.primary == nil {
		return &gateway.Resources{}
	}
	return c.primary
}

// acquire returns the ready bundle for the named profile, loading it if
// needed. The returned release must be called exactly once when the message
// is done; it is idempotent.
func (c *ProfileCache) acquire(ctx context.Context, name string) (*gateway.Resources, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	_, home, err := config.ResolveProfileHome(c.baseHome, name)
	if err != nil {
		return nil, nil, unavailable(name, err)
	}
	info, err := os.Stat(home)
	if err != nil {
		return nil, nil, unavailable(name, fmt.Errorf("profile home %s is missing: %w", home, err))
	}
	if !info.IsDir() {
		return nil, nil, unavailable(name, fmt.Errorf("profile home %s is not a directory", home))
	}
	canonical := canonicalPath(home)
	if c.primaryStateDB != "" && canonicalPath(filepath.Join(home, "state.db")) == c.primaryStateDB {
		return nil, nil, unavailable(name, errors.New("profile state database resolves to the primary home's state database"))
	}
	if canonical == c.baseCanon {
		return nil, nil, unavailable(name, errors.New("profile home resolves to the base home"))
	}

	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, nil, unavailable(name, errors.New("the gateway is shutting down"))
		}
		entry := c.entries[canonical]
		if entry == nil {
			if c.residentLocked() >= c.maxResident {
				victim := c.idleVictimLocked()
				if victim == nil {
					c.mu.Unlock()
					return nil, nil, unavailable(name, ErrProfileCapacity)
				}
				victim.state = entryClosing
				victim.closeDone = make(chan struct{})
				c.mu.Unlock()
				// Evict the LRU idle profile, then loop: its slot frees only
				// once its runtime actually closed.
				if c.closeEntry(victim, false) == closeBusy {
					return nil, nil, unavailable(name, ErrProfileCapacity)
				}
				continue
			}
			entry = &profileEntry{
				name:     name,
				home:     canonical,
				dir:      home,
				state:    entryLoading,
				lastUsed: c.now(),
				loadDone: make(chan struct{}),
			}
			c.entries[canonical] = entry
			c.mu.Unlock()
			c.loadEntry(entry)
			continue
		}
		switch entry.state {
		case entryLoading:
			done := entry.loadDone
			c.mu.Unlock()
			if !waitChan(ctx, done) {
				return nil, nil, unavailable(name, ctx.Err())
			}
			continue
		case entryClosing:
			done := entry.closeDone
			c.mu.Unlock()
			if done != nil && !waitChan(ctx, done) {
				return nil, nil, unavailable(name, ctx.Err())
			}
			continue
		case entryFailed:
			if entry.poisoned {
				err := entry.err
				c.mu.Unlock()
				return nil, nil, unavailable(name, fmt.Errorf("%w: %v", ErrProfilePoisoned, err))
			}
			if c.now().Sub(entry.failedAt) < profileFailedCooldown {
				err := entry.err
				c.mu.Unlock()
				return nil, nil, unavailable(name, err)
			}
			// Cooldown expired: forget the failure and try again.
			delete(c.entries, canonical)
			c.mu.Unlock()
			continue
		case entryReady:
			entry.refs++
			entry.lastUsed = c.now()
			bundle := entry.bundle
			c.mu.Unlock()
			return bundle, c.releaseFunc(canonical), nil
		default:
			c.mu.Unlock()
			return nil, nil, unavailable(name, errors.New("profile entry in an unknown state"))
		}
	}
}

// waitChan waits for done or ctx.
func waitChan(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// residentLocked counts entries that hold or will hold a runtime.
func (c *ProfileCache) residentLocked() int {
	n := 0
	for _, entry := range c.entries {
		if entry.state == entryReady || entry.state == entryLoading || entry.state == entryClosing {
			n++
		}
	}
	return n
}

// idleVictimLocked returns the least-recently-used ready entry with no lease,
// or nil when every resident profile is busy.
func (c *ProfileCache) idleVictimLocked() *profileEntry {
	var victim *profileEntry
	for _, entry := range c.entries {
		if entry.state != entryReady || entry.refs > 0 {
			continue
		}
		if victim == nil || entry.lastUsed.Before(victim.lastUsed) {
			victim = entry
		}
	}
	return victim
}

// releaseFunc returns an idempotent lease release for one entry.
func (c *ProfileCache) releaseFunc(canonical string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if entry, ok := c.entries[canonical]; ok {
				if entry.refs > 0 {
					entry.refs--
				}
				entry.lastUsed = c.now()
			}
			c.mu.Unlock()
			select {
			case c.refsChanged <- struct{}{}:
			default:
			}
		})
	}
}

// loadEntry loads one profile runtime. It runs with cache.mu released and
// bounds itself with profileLoadTimeout, independent of the caller that
// happened to trigger the load.
func (c *ProfileCache) loadEntry(entry *profileEntry) {
	loadCtx, cancel := context.WithTimeout(context.Background(), profileLoadTimeout)
	defer cancel()
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-loadCtx.Done():
		c.settleLoadFailure(entry, loadCtx.Err())
		return
	}
	rt, err := c.load(loadCtx, RuntimeOptions{HomeDir: entry.dir, Role: RoleProfile})
	if err == nil && !c.allowLocal && rt.ExecBackend == nil {
		// Fail closed before the profile can serve anything: a local profile
		// shares this process with the primary home and can read its
		// credentials and databases.
		err = ErrProfileUnsandboxed
	}
	if err != nil {
		if rt != nil {
			_ = rt.Close()
		}
		c.settleLoadFailure(entry, err)
		return
	}
	entry.bundle = profileResources(rt)
	c.runProfileRetention(loadCtx, rt)
	c.mu.Lock()
	entry.rt = rt
	entry.state = entryReady
	entry.lastUsed = c.now()
	c.mu.Unlock()
	c.logger.Info("profile loaded", "profile", entry.name, "home", entry.dir)
	close(entry.loadDone)
	c.writeState()
}

// settleLoadFailure marks the entry failed and wakes waiters.
func (c *ProfileCache) settleLoadFailure(entry *profileEntry, err error) {
	c.mu.Lock()
	entry.state = entryFailed
	entry.err = err
	entry.failedAt = c.now()
	c.mu.Unlock()
	c.logger.Warn("profile load failed", "profile", entry.name, "home", entry.dir, "error", err)
	close(entry.loadDone)
	c.writeState()
}

// profileResources assembles the gateway resources of a loaded profile
// runtime. ExtraTools carries the profile's MCP tools only; cron management
// is stripped (§8.2).
func profileResources(rt *Runtime) *gateway.Resources {
	return &gateway.Resources{
		Name:            rt.Profile,
		Config:          rt.Cfg,
		Paths:           rt.Paths,
		Store:           rt.Store,
		Memory:          rt.Memory,
		ReviewMemory:    rt.ReviewMemoryWriter(),
		SkillsLoader:    rt.SkillsLoader,
		SkillsManager:   rt.SkillsManager,
		ReviewSkills:    rt.ReviewSkillsManager(),
		WorkingDir:      rt.WorkDir,
		ExtraTools:      rt.ProfileExtraTools(),
		ProviderFactory: rt.ProviderFor,
		BTWProvider:     rt.BTWProvider,
		BTWModel:        rt.BTWModel,
		Backend:         rt.ExecBackend,
		Env:             rt.Env,
		Hooks:           rt.Hooks,
		SessionSearcher: rt.SessionSearcher(),
		MCP:             rt.MCP,
	}
}

// runProfileRetention runs the profile's one bounded retention sweep at load
// time (§6.5): resident profiles never accumulate unbounded history just
// because only the primary home schedules retention. It runs synchronously —
// bounded by profileRetentionTimeout — so no goroutine can outlive the store.
func (c *ProfileCache) runProfileRetention(ctx context.Context, rt *Runtime) {
	if rt.Cfg == nil || !rt.Cfg.Retention.Enabled {
		return
	}
	sweepCtx, cancel := context.WithTimeout(ctx, profileRetentionTimeout)
	defer cancel()
	if _, err := retention.Sweep(sweepCtx, retention.Options{
		Store:   rt.Store,
		HomeDir: rt.Paths.Home,
		TmpDir:  rt.Paths.TmpDir,
		Config:  rt.Cfg.Retention,
	}); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		c.logger.Warn("profile retention sweep failed", "profile", rt.Profile, "error", err)
	}
}

// reapLoop periodically unloads idle profiles.
func (c *ProfileCache) reapLoop(ctx context.Context) {
	defer close(c.reaperDone)
	ticker := time.NewTicker(c.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.reapOnce()
			// Heartbeat: a state file that stops refreshing is how
			// `gateway status` detects a wedged or dead gateway.
			c.writeState()
		}
	}
}

// writeState atomically rewrites <base>/gateway-state.json with the current
// profile lifecycle state (§4.8), keeping `gateway status` truthful in a
// separate process.
func (c *ProfileCache) writeState() {
	if c == nil || c.statePath == "" {
		return
	}
	c.mu.Lock()
	state := gatewayStateFile{
		PID:                os.Getpid(),
		StartedAt:          c.startedAt,
		Routes:             c.table.RouteCount(),
		IdleTimeoutMinutes: int(c.idleTimeout / time.Minute),
	}
	for _, entry := range c.entries {
		info := gatewayProfileState{
			Name:     entry.name,
			Home:     entry.dir,
			State:    entryStateName(entry.state),
			LastUsed: entry.lastUsed,
		}
		if entry.state == entryFailed {
			if entry.err != nil {
				info.Error = entry.err.Error()
			}
			state.Failed = append(state.Failed, info)
			continue
		}
		state.Loaded = append(state.Loaded, info)
	}
	c.mu.Unlock()
	sortedProfileStates(state.Loaded)
	sortedProfileStates(state.Failed)
	if err := writeGatewayState(c.statePath, state); err != nil {
		c.logger.Warn("gateway state file write failed", "path", c.statePath, "error", err)
	}
}

// entryStateName renders an entry state for the state file.
func entryStateName(s entryState) string {
	switch s {
	case entryLoading:
		return "loading"
	case entryReady:
		return "ready"
	case entryClosing:
		return "closing"
	case entryFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// reapOnce unloads every ready profile idle for longer than the configured
// timeout. Running background work defers an unload (the eviction hook
// reports busy); the entry stays ready and the next tick retries.
func (c *ProfileCache) reapOnce() {
	if c.idleTimeout <= 0 {
		return // explicit 0: never unload
	}
	now := c.now()
	var victims []*profileEntry
	c.mu.Lock()
	for _, entry := range c.entries {
		if entry.state == entryReady && entry.refs == 0 && now.Sub(entry.lastUsed) >= c.idleTimeout {
			entry.state = entryClosing
			entry.closeDone = make(chan struct{})
			victims = append(victims, entry)
		}
	}
	c.mu.Unlock()
	for _, entry := range victims {
		c.closeEntry(entry, false)
	}
}

// closeOutcome reports what closeEntry did.
type closeOutcome int

const (
	// closeDone means the runtime closed and the entry is gone.
	closeDone closeOutcome = iota
	// closeBusy means the profile still has work; the entry is ready again.
	closeBusy
	// closePoisoned means the runtime failed to close; the entry will never
	// be reloaded in this process.
	closePoisoned
	// closeGone means another closer finished the entry first.
	closeGone
)

// closeEntry unloads one profile: it detaches the profile's chats through the
// eviction hook, closes the runtime and removes the entry. closeBusy means
// the profile turned out busy (the entry goes back to ready); closePoisoned
// means its runtime failed to close (a second SQLite handle on the same home
// could corrupt state, so it is never reloaded until a restart). Called
// without cache.mu held; serialized by evictMu.
func (c *ProfileCache) closeEntry(entry *profileEntry, force bool) closeOutcome {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	// Re-check under the lock: another closer may have finished this entry.
	c.mu.Lock()
	if c.entries[entry.home] != entry || entry.state != entryClosing {
		c.mu.Unlock()
		return closeGone
	}
	rt := entry.rt
	hook := c.evict // evictMu is held; evictHook() would deadlock here
	c.mu.Unlock()

	if hook != nil {
		ctx, cancel := context.WithTimeout(context.Background(), profileCloseTimeout)
		ok := hook(ctx, entry.name, force)
		cancel()
		if !ok && !force {
			c.mu.Lock()
			if c.entries[entry.home] == entry && entry.state == entryClosing {
				entry.state = entryReady
				entry.lastUsed = c.now()
				c.finishCloseLocked(entry)
			}
			c.mu.Unlock()
			c.writeState()
			return closeBusy
		}
	}

	var closeErr error
	if rt != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), profileCloseTimeout)
		closeErr = rt.CloseWithContext(closeCtx)
		cancel()
	}

	c.mu.Lock()
	entry.rt = nil
	entry.bundle = nil
	if closeErr != nil {
		entry.state = entryFailed
		entry.poisoned = true
		entry.err = fmt.Errorf("%w: %v", ErrProfilePoisoned, closeErr)
		entry.failedAt = c.now()
		c.finishCloseLocked(entry)
		c.mu.Unlock()
		c.logger.Error("profile runtime failed to close; poisoning until restart",
			"profile", entry.name, "error", closeErr)
		c.writeState()
		return closePoisoned
	}
	delete(c.entries, entry.home)
	c.finishCloseLocked(entry)
	c.mu.Unlock()
	c.logger.Info("profile unloaded", "profile", entry.name)
	c.writeState()
	return closeDone
}

// finishCloseLocked closes the entry's closeDone (once) and clears it.
func (c *ProfileCache) finishCloseLocked(entry *profileEntry) {
	if entry.closeDone != nil {
		close(entry.closeDone)
		entry.closeDone = nil
	}
}

// evictHook snapshots the router hook.
func (c *ProfileCache) evictHook() func(context.Context, string, bool) bool {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	return c.evict
}

// CloseAll shuts every resident profile down, in parallel, sharing ctx as the
// deadline (§13.4). It first waits for loading entries to settle, then for
// leases to drain, runs the force eviction hook (which cancels background
// jobs), and closes each runtime. A profile that fails to close is poisoned
// and logged; shutdown continues.
func (c *ProfileCache) CloseAll(ctx context.Context) {
	if c == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	cancel, done := c.reaperCancel, c.reaperDone
	entries := make([]*profileEntry, 0, len(c.entries))
	for _, entry := range c.entries {
		entries = append(entries, entry)
	}
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}

	hook := c.evictHook()
	var wg sync.WaitGroup
	for _, entry := range entries {
		wg.Add(1)
		go func(entry *profileEntry) {
			defer wg.Done()
			// Let an in-flight load settle (bounded): its runtime must be
			// closed too.
			c.mu.Lock()
			state, loadDone := entry.state, entry.loadDone
			c.mu.Unlock()
			if state == entryLoading {
				select {
				case <-loadDone:
				case <-ctx.Done():
					c.logger.Error("profile load did not settle before the shutdown deadline",
						"profile", entry.name)
					return
				}
			}
			c.mu.Lock()
			if c.entries[entry.home] != entry {
				c.mu.Unlock()
				return
			}
			if entry.state == entryFailed && entry.rt == nil {
				delete(c.entries, entry.home)
				c.mu.Unlock()
				return
			}
			entry.state = entryClosing
			entry.closeDone = make(chan struct{})
			refs := entry.refs
			c.mu.Unlock()
			// Wait for outstanding leases (turns already drained by the
			// router; this covers stragglers) within the deadline.
			for refs > 0 && ctx.Err() == nil {
				select {
				case <-c.refsChanged:
				case <-ctx.Done():
				}
				c.mu.Lock()
				refs = entry.refs
				c.mu.Unlock()
			}
			if hook != nil {
				if !hook(ctx, entry.name, true) {
					c.logger.Warn("profile still busy while shutting down; closing anyway",
						"profile", entry.name)
				}
			}
			c.mu.Lock()
			rt := entry.rt
			entry.rt = nil
			entry.bundle = nil
			c.mu.Unlock()
			var closeErr error
			if rt != nil {
				closeErr = rt.CloseWithContext(ctx)
			}
			c.mu.Lock()
			if closeErr != nil {
				entry.state = entryFailed
				entry.poisoned = true
				entry.err = fmt.Errorf("%w: %v", ErrProfilePoisoned, closeErr)
				c.finishCloseLocked(entry)
				c.mu.Unlock()
				c.logger.Error("profile runtime failed to close during shutdown",
					"profile", entry.name, "error", closeErr)
				return
			}
			delete(c.entries, entry.home)
			c.finishCloseLocked(entry)
			c.mu.Unlock()
		}(entry)
	}
	wg.Wait()
	// Final state: every profile closed; the pid going away is what marks the
	// file stale for `gateway status`.
	c.writeState()
}

// unavailable wraps a profile-serving failure for the router. Both the
// router-visible classification and the specific cause stay errors.Is-able.
func unavailable(name string, err error) error {
	return fmt.Errorf("%w: profile %q: %w", gateway.ErrProfileUnavailable, name, err)
}

// canonicalPath makes a filesystem path comparable: absolute, symlinks
// resolved when possible, and case-folded on the platforms whose filesystems
// are case-insensitive.
func canonicalPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	p = filepath.Clean(p)
	switch runtime.GOOS {
	case "windows", "darwin":
		p = strings.ToLower(p)
	}
	return p
}
