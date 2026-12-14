package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Per-server lazy start: `mcp_servers.<name>.lazy: true` defers that server's
// dial until a session first uses one of its tools, while its tool metadata
// stays discoverable through the existing mcp_search / mcp_describe / mcp_call
// path via a validated on-disk schema cache. The defaults (lazy disabled,
// no schema cache) keep the historical eager behavior.

const (
	defaultLazyDialTimeout = 30 * time.Second
	defaultLazyRetryBase   = 5 * time.Second
	defaultLazyRetryMax    = 2 * time.Minute
)

// lazyServer is the manager-side state of one lazily started server. Every
// field is guarded by Manager.mu.
type lazyServer struct {
	cfg         ServerConfig
	loaded      bool          // schema cache load attempted
	cachedTools []cachedTool  // validated cache entries
	cachedAt    time.Time     // FetchedAt of the cache entries
	dialing     chan struct{} // non-nil while a dial is in flight
	failures    int           // consecutive failed dials
	retryAt     time.Time     // cooldown end after a failure
	lastErr     error         // error of the last failed dial
}

// lazyLookupKind classifies how an exposed tool name resolved to a lazy
// server.
type lazyLookupKind int

const (
	lazyLookupNone lazyLookupKind = iota
	lazyLookupPrefix
	lazyLookupCache
	lazyLookupAmbiguous
)

// SetDenyNetwork applies the security.network=off policy to every dial path:
// ConnectAll, ConnectServer, StartServer, background reconnects and embedders.
// Call it before any connect or lazy start; changing it while a dial is in
// flight is not guaranteed to affect that dial.
func (m *Manager) SetDenyNetwork(deny bool) {
	m.mu.Lock()
	m.denyNetwork = deny
	m.mu.Unlock()
}

// SetSchemaCacheDir sets the directory holding per-server schema caches; ""
// disables the cache. Call it before any connect or lazy start.
func (m *Manager) SetSchemaCacheDir(dir string) {
	m.mu.Lock()
	m.cacheDir = strings.TrimSpace(dir)
	m.mu.Unlock()
}

// SetMediaDir sets the directory where binary tool-result content (images)
// is saved; "" disables saving and the transcript carries markers only. Call
// it before any tool call.
func (m *Manager) SetMediaDir(dir string) {
	m.mu.Lock()
	m.mediaDir = strings.TrimSpace(dir)
	m.mu.Unlock()
}

// MediaDir reports the configured media directory ("" when unset).
func (m *Manager) MediaDir() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mediaDir
}

// AddLazy registers servers that should be dialed on first use instead of at
// startup. It performs no dialing and no disk I/O. Empty names are skipped;
// a duplicate replaces the previous entry.
func (m *Manager) AddLazy(cfgs []ServerConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if m.lazy == nil {
		m.lazy = make(map[string]*lazyServer)
	}
	for _, cfg := range cfgs {
		name := strings.TrimSpace(cfg.Name)
		if name == "" {
			continue
		}
		cfg.Name = name
		m.lazy[name] = &lazyServer{cfg: cfg}
	}
}

// HasLazyServers reports whether any lazy server is registered.
func (m *Manager) HasLazyServers() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.lazy) > 0
}

// LazyServerNames returns the registered lazy server names, sorted. Connected
// servers keep their entry.
func (m *Manager) LazyServerNames() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0, len(m.lazy))
	for name := range m.lazy {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// StartServer dials one lazy server if it is not connected. Concurrent callers
// share a single dial; a failed dial arms a 5s→2m cooldown that fails fast
// with the last error. Caller cancellation is not recorded as a dial failure.
func (m *Manager) StartServer(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return errors.New("mcp manager is closed")
		}
		if conn, ok := m.servers[name]; ok && !conn.dead {
			m.mu.Unlock()
			return nil
		}
		ls := m.lazy[name]
		if ls == nil {
			m.mu.Unlock()
			return fmt.Errorf("mcp server %q is not registered", name)
		}
		now := time.Now()
		if now.Before(ls.retryAt) {
			lastErr := ls.lastErr
			wait := ls.retryAt.Sub(now)
			m.mu.Unlock()
			if lastErr == nil {
				lastErr = errors.New("previous dial failed")
			}
			return fmt.Errorf("mcp server %q: %v (retrying in %s)", name, lastErr, wait.Round(time.Second))
		}
		if ls.dialing != nil {
			ch := ls.dialing
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ch:
			}
			continue
		}
		ls.dialing = make(chan struct{})
		cfg := ls.cfg
		timeout := m.lazyDialTimeout
		if timeout <= 0 {
			timeout = defaultLazyDialTimeout
		}
		m.mu.Unlock()

		dialCtx, cancel := context.WithTimeout(ctx, timeout)
		dialErr := m.dialLazyServer(dialCtx, cfg)
		cancel()
		m.finishLazyDial(ls, ctx, dialErr)
		if dialErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Report the failure with the cooldown that was just armed; the exact
		// wording matches the fast-fail branch above.
		m.mu.RLock()
		wait := time.Until(ls.retryAt)
		m.mu.RUnlock()
		return fmt.Errorf("mcp server %q: %v (retrying in %s)", name, dialErr, wait.Round(time.Second))
	}
}

// dialLazyServer runs one dial/registration, converting a panic in the
// transport layer into an error so the single-flight channel is always
// released by the caller.
func (m *Manager) dialLazyServer(ctx context.Context, cfg ServerConfig) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("dial panicked: %v", r)
		}
	}()
	return m.ConnectServer(ctx, cfg)
}

// finishLazyDial records the outcome of one dial under m.mu and releases every
// waiter. The channel belongs to the lazy entry captured when the dial began,
// even if AddLazy replaced the map entry meanwhile.
func (m *Manager) finishLazyDial(ls *lazyServer, callerCtx context.Context, dialErr error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if waiters := ls.dialing; waiters != nil {
		close(waiters)
		ls.dialing = nil
	}
	if dialErr == nil {
		ls.failures = 0
		ls.lastErr = nil
		ls.retryAt = time.Time{}
		return
	}
	if callerCtx.Err() != nil {
		// The caller gave up; that is not evidence the server is broken.
		return
	}
	ls.failures++
	ls.lastErr = dialErr
	ls.retryAt = time.Now().Add(lazyBackoff(ls.failures, m.lazyRetryBase, m.lazyRetryMax))
}

// lazyBackoff doubles from base to max with the failure count.
func lazyBackoff(failures int, base, max time.Duration) time.Duration {
	if base <= 0 {
		base = defaultLazyRetryBase
	}
	if max <= 0 {
		max = defaultLazyRetryMax
	}
	d := base
	for i := 1; i < failures && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// ensureLazyCache loads one lazy server's schema cache at most once. It never
// holds m.mu across disk I/O.
func (m *Manager) ensureLazyCache(name string) {
	m.mu.RLock()
	ls := m.lazy[name]
	if ls == nil || ls.loaded || m.cacheDir == "" {
		m.mu.RUnlock()
		return
	}
	cfg := ls.cfg
	dir := m.cacheDir
	m.mu.RUnlock()

	file, ok := loadSchemaCache(dir, cfg)

	m.mu.Lock()
	defer m.mu.Unlock()
	ls = m.lazy[name] // AddLazy may have replaced the entry while reading
	if ls == nil || ls.loaded {
		return
	}
	ls.loaded = true
	if !ok {
		return
	}
	ls.cachedAt = file.FetchedAt
	ls.cachedTools = append(ls.cachedTools[:0], file.Tools...)
}

// refreshCachedTools records a connected server's live tool list in its lazy
// entry (if any) and rewrites the on-disk cache. It runs for eager servers too
// so flipping `lazy: true` later starts from a warm cache.
func (m *Manager) refreshCachedTools(cfg ServerConfig, connTools []tools.Tool) {
	entries := make([]cachedTool, 0, len(connTools))
	for _, t := range connTools {
		rt, ok := t.(*remoteTool)
		if !ok {
			continue
		}
		entries = append(entries, cachedTool{
			Name:        rt.name,
			RemoteName:  rt.remoteName,
			Description: rt.description,
			Schema:      rt.schema,
			ReadOnly:    rt.readOnly,
		})
	}
	now := time.Now()
	m.mu.Lock()
	if ls := m.lazy[cfg.Name]; ls != nil {
		ls.loaded = true
		ls.cachedTools = entries
		ls.cachedAt = now
	}
	dir := m.cacheDir
	m.mu.Unlock()
	if dir != "" {
		_ = storeSchemaCache(dir, cfg, entries, now)
	}
}

// lazyServerForTool resolves an exposed tool name to its owning lazy server.
// Resolution order: unique prefix candidate; otherwise the unique validated
// cache that names the tool; two or more prefix candidates are ambiguous (the
// longest-prefix heuristic is deliberately not used: sanitizeName collapses
// characters, so it could pick the wrong owner). A live exact-name match is
// handled by the caller before this runs.
func (m *Manager) lazyServerForTool(exposed string) (server string, matches []string, kind lazyLookupKind) {
	m.mu.RLock()
	names := make([]string, 0, len(m.lazy))
	for name := range m.lazy {
		names = append(names, name)
	}
	m.mu.RUnlock()
	if len(names) == 0 {
		return "", nil, lazyLookupNone
	}
	sort.Strings(names)
	var candidates []string
	for _, name := range names {
		if strings.HasPrefix(exposed, "mcp_"+sanitizeName(name)+"_") {
			candidates = append(candidates, name)
		}
	}
	switch len(candidates) {
	case 0:
		return "", nil, lazyLookupNone
	case 1:
		return candidates[0], nil, lazyLookupPrefix
	}
	for _, name := range candidates {
		m.ensureLazyCache(name)
	}
	var owners []string
	m.mu.RLock()
	for _, name := range candidates {
		if ls := m.lazy[name]; ls != nil && ls.cacheHasTool(exposed) {
			owners = append(owners, name)
		}
	}
	m.mu.RUnlock()
	if len(owners) == 1 {
		return owners[0], nil, lazyLookupCache
	}
	return "", candidates, lazyLookupAmbiguous
}

// cacheHasTool reports whether the validated cache contains the exposed name.
// Callers hold m.mu.
func (ls *lazyServer) cacheHasTool(name string) bool {
	for _, tool := range ls.cachedTools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

// lazyServersWithoutCache returns sorted lazy server names that are not
// connected and have no cached tool entries, so callers can tell the model how
// to start them.
func (m *Manager) lazyServersWithoutCache() []string {
	m.mu.RLock()
	names := make([]string, 0, len(m.lazy))
	for name := range m.lazy {
		names = append(names, name)
	}
	m.mu.RUnlock()
	sort.Strings(names)
	for _, name := range names {
		m.ensureLazyCache(name)
	}
	var out []string
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, name := range names {
		ls := m.lazy[name]
		if ls == nil {
			continue
		}
		if _, connected := m.servers[name]; connected {
			continue
		}
		if len(ls.cachedTools) == 0 {
			out = append(out, name)
		}
	}
	return out
}

// SearchToolInfos returns the live tools plus the validated cached tools of
// lazy servers that are not currently connected, sorted by exposed name. A
// live entry always wins over a cached one with the same name.
func (m *Manager) SearchToolInfos() []ToolInfo {
	live := m.ToolInfos()
	out := make([]ToolInfo, 0, len(live))
	seen := make(map[string]bool, len(live))
	for _, info := range live {
		seen[info.Name] = true
		out = append(out, info)
	}

	m.mu.RLock()
	names := make([]string, 0, len(m.lazy))
	for name := range m.lazy {
		names = append(names, name)
	}
	m.mu.RUnlock()
	sort.Strings(names)
	for _, name := range names {
		m.ensureLazyCache(name)
	}

	m.mu.RLock()
	for _, name := range names {
		ls := m.lazy[name]
		if ls == nil {
			continue
		}
		if _, connected := m.servers[name]; connected {
			continue // live truth is already included
		}
		for _, tool := range ls.cachedTools {
			if seen[tool.Name] {
				continue
			}
			seen[tool.Name] = true
			out = append(out, ToolInfo{
				Name:        tool.Name,
				Server:      name,
				RemoteName:  tool.RemoteName,
				Description: tool.Description,
				ReadOnly:    tool.ReadOnly,
				Lazy:        true,
				Cached:      true,
				CachedAt:    ls.cachedAt,
			})
		}
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// maybeDropLazyConn is watch's post-reconnect decision: a lazy server whose
// reconnect budget was exhausted returns to lazy-idle so the next use dials it
// with a fresh budget, while eager servers keep today's behavior (the dead
// conn stays registered). dropConn's identity check makes this safe when a
// concurrent reconnect or on-demand start already replaced the connection.
func (m *Manager) maybeDropLazyConn(conn *serverConn) {
	m.mu.RLock()
	_, lazy := m.lazy[conn.cfg.Name]
	m.mu.RUnlock()
	if lazy {
		m.dropConn(conn)
	}
}

// tryCallLive executes a tool against a live session. ok is false when the
// tool is unknown or its server connection is marked dead (a replacement will
// be dialed on demand); in that case callers fall through to lazy resolution.
func (m *Manager) tryCallLive(ctx context.Context, exposedName string, args json.RawMessage) (string, error, bool) {
	m.mu.RLock()
	var (
		session           *sdk.ClientSession
		remote            string
		server            string
		mediaDir          string
		dead              bool
		requireUserBearer bool
	)
	for _, t := range m.tools {
		rt, ok := t.(*remoteTool)
		if !ok || rt.name != exposedName {
			continue
		}
		if conn, ok := m.servers[rt.server]; ok && conn != nil {
			session = conn.session
			remote = rt.remoteName
			server = rt.server
			mediaDir = m.mediaDir
			dead = conn.dead
			requireUserBearer = rt.requireUserBearer
		}
		break
	}
	m.mu.RUnlock()
	if session == nil || dead {
		return "", nil, false
	}
	if requireUserBearer {
		if err := checkUserBearer(ctx); err != nil {
			return "", err, true
		}
	}
	out, err := callSession(ctx, session, exposedName, server, remote, args, mediaDir)
	return out, err, true
}
