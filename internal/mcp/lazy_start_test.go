package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Miku0139oao/go-agent/internal/tools"
)

// newEchoTransport builds a fresh in-memory MCP echo server and returns the
// client side of its transport. The returned server session must stay open for
// the duration of the connection; callers close it in cleanup.
func newEchoTransport() (sdk.Transport, *sdk.ServerSession, error) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	srv.AddTool(echoTool(), echoHandler)
	srv.AddTool(boomTool(), boomHandler)
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	session, err := srv.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		return nil, nil, err
	}
	return clientTransport, session, nil
}

// inMemoryDial returns a dialFunc that serves a fresh echo server per dial and
// counts dials. Safe to call from any goroutine.
func inMemoryDial(t *testing.T, mgr *Manager, dials *atomic.Int32) func(context.Context, ServerConfig) (*serverConn, error) {
	t.Helper()
	return func(ctx context.Context, cfg ServerConfig) (*serverConn, error) {
		dials.Add(1)
		transport, session, err := newEchoTransport()
		if err != nil {
			return nil, fmt.Errorf("start echo server: %w", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return mgr.dialTransport(ctx, cfg, transport)
	}
}

func wantContains(t *testing.T, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("output does not contain %q:\n%s", needle, haystack)
	}
}

// ---------------------------------------------------------------------------
// registration and single-flight dialing
// ---------------------------------------------------------------------------

func TestAddLazyDoesNotDial(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})
	if got := mgr.LazyServerNames(); len(got) != 1 || got[0] != "fs" {
		t.Fatalf("LazyServerNames = %v, want [fs]", got)
	}
	if !mgr.HasLazyServers() {
		t.Fatal("HasLazyServers = false")
	}
	if names := mgr.ServerNames(); len(names) != 0 {
		t.Fatalf("AddLazy connected servers: %v", names)
	}
	if dials.Load() != 0 {
		t.Fatalf("AddLazy dialed %d times", dials.Load())
	}
	if err := mgr.StartServer(context.Background(), "unknown"); err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("StartServer(unknown) = %v", err)
	}
}

func TestStartServerSingleFlight(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	inner := inMemoryDial(t, mgr, &dials)
	mgr.dialFunc = func(ctx context.Context, cfg ServerConfig) (*serverConn, error) {
		time.Sleep(50 * time.Millisecond) // widen the single-flight window
		return inner(ctx, cfg)
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = mgr.StartServer(context.Background(), "fs")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: StartServer = %v", i, err)
		}
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("concurrent callers dialed %d times, want 1", got)
	}
	if names := mgr.ServerNames(); len(names) != 1 || names[0] != "fs" {
		t.Fatalf("ServerNames = %v, want [fs]", names)
	}
}

func TestStartServerCooldown(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("dial refused")
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	err := mgr.StartServer(context.Background(), "fs")
	if err == nil || !strings.Contains(err.Error(), "dial refused") || !strings.Contains(err.Error(), "retrying in") {
		t.Fatalf("first StartServer = %v", err)
	}
	// While the cooldown is armed the error must fail fast with the last error.
	err = mgr.StartServer(context.Background(), "fs")
	if err == nil || !strings.Contains(err.Error(), "dial refused") || !strings.Contains(err.Error(), "retrying in") {
		t.Fatalf("cooldown StartServer = %v", err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("cooldown dialed %d times, want 1", got)
	}
}

func TestStartServerTimeout(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	mgr.lazyDialTimeout = 30 * time.Millisecond
	var dials atomic.Int32
	mgr.dialFunc = func(ctx context.Context, _ ServerConfig) (*serverConn, error) {
		dials.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	mgr.AddLazy([]ServerConfig{{Name: "slow", Command: "fake"}})

	start := time.Now()
	err := mgr.StartServer(context.Background(), "slow")
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("StartServer = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("StartServer ignored lazyDialTimeout (took %s)", time.Since(start))
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
}

func TestStartServerNetworkDenied(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	mgr.SetDenyNetwork(true)
	mgr.AddLazy([]ServerConfig{{Name: "remote", Transport: "http", URL: "https://example.invalid/mcp"}})

	err := mgr.StartServer(context.Background(), "remote")
	if err == nil || !strings.Contains(err.Error(), "security.network is off") {
		t.Fatalf("StartServer = %v, want network-off refusal", err)
	}
	if got := dials.Load(); got != 0 {
		t.Fatalf("denied lazy dial still invoked dialFunc %d times", got)
	}
	if names := mgr.ServerNames(); len(names) != 0 {
		t.Fatalf("denied lazy dial registered servers: %v", names)
	}
}

func TestStartServerCallerCancelIsNotAFailure(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	blocking := true
	mgr.dialFunc = func(ctx context.Context, cfg ServerConfig) (*serverConn, error) {
		dials.Add(1)
		if blocking {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		transport, session, err := newEchoTransport()
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = session.Close() })
		return mgr.dialTransport(ctx, cfg, transport)
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	err := mgr.StartServer(ctx, "fs")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("StartServer = %v, want context.Canceled", err)
	}

	mgr.mu.RLock()
	retryAt := mgr.lazy["fs"].retryAt
	mgr.mu.RUnlock()
	if !retryAt.IsZero() {
		t.Fatalf("caller cancellation armed a cooldown until %s", retryAt)
	}

	blocking = false
	if err := mgr.StartServer(context.Background(), "fs"); err != nil {
		t.Fatalf("StartServer after cancel = %v", err)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2", got)
	}
}

func TestStartServerRedialsDeadConn(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	if err := mgr.StartServer(context.Background(), "fs"); err != nil {
		t.Fatalf("first StartServer: %v", err)
	}
	mgr.mu.Lock()
	first := mgr.servers["fs"]
	first.dead = true // simulate the watcher marking a terminated session
	mgr.mu.Unlock()

	if err := mgr.StartServer(context.Background(), "fs"); err != nil {
		t.Fatalf("second StartServer: %v", err)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials = %d, want 2 (dead conn must be replaced)", got)
	}
	mgr.mu.RLock()
	second := mgr.servers["fs"]
	mgr.mu.RUnlock()
	if second == first {
		t.Fatal("dead connection was not replaced")
	}
	if second.dead {
		t.Fatal("replacement connection is marked dead")
	}
}

func TestMaybeDropLazyConn(t *testing.T) {
	newConn := func(name string) *serverConn {
		return &serverConn{cfg: ServerConfig{Name: name}}
	}

	t.Run("lazy dead conn is dropped", func(t *testing.T) {
		mgr := NewManager()
		defer mgr.Close()
		mgr.AddLazy([]ServerConfig{{Name: "fs"}})
		conn := newConn("fs")
		mgr.mu.Lock()
		mgr.servers["fs"] = conn
		mgr.rebuildLocked()
		mgr.mu.Unlock()
		mgr.maybeDropLazyConn(conn)
		if names := mgr.ServerNames(); len(names) != 0 {
			t.Fatalf("lazy conn still registered: %v", names)
		}
	})

	t.Run("stale conn is not dropped", func(t *testing.T) {
		mgr := NewManager()
		defer mgr.Close()
		mgr.AddLazy([]ServerConfig{{Name: "fs"}})
		old := newConn("fs")
		replacement := newConn("fs")
		mgr.mu.Lock()
		mgr.servers["fs"] = replacement
		mgr.mu.Unlock()
		mgr.maybeDropLazyConn(old)
		if names := mgr.ServerNames(); len(names) != 1 {
			t.Fatalf("replacement conn was dropped: %v", names)
		}
	})

	t.Run("eager conn keeps today's behavior", func(t *testing.T) {
		mgr := NewManager()
		defer mgr.Close()
		conn := newConn("eager")
		mgr.mu.Lock()
		mgr.servers["eager"] = conn
		mgr.mu.Unlock()
		mgr.maybeDropLazyConn(conn)
		if names := mgr.ServerNames(); len(names) != 1 {
			t.Fatalf("eager conn was dropped: %v", names)
		}
	})
}

// ---------------------------------------------------------------------------
// resolution
// ---------------------------------------------------------------------------

func TestLazyServerForToolResolution(t *testing.T) {
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	extraCfg := ServerConfig{Name: "fs_extra", Command: "fake"}

	mgr := NewManager()
	defer mgr.Close()
	mgr.AddLazy([]ServerConfig{fsCfg})

	if server, matches, kind := mgr.lazyServerForTool("mcp_fs_echo"); kind != lazyLookupPrefix || server != "fs" || len(matches) != 0 {
		t.Fatalf("single prefix = (%q, %v, %v)", server, matches, kind)
	}
	if _, _, kind := mgr.lazyServerForTool("mcp_other_echo"); kind != lazyLookupNone {
		t.Fatalf("unrelated tool kind = %v, want none", kind)
	}

	mgr.AddLazy([]ServerConfig{extraCfg})
	server, matches, kind := mgr.lazyServerForTool("mcp_fs_extra_echo")
	if kind != lazyLookupAmbiguous {
		t.Fatalf("two prefix candidates kind = %v, want ambiguous", kind)
	}
	if server != "" || len(matches) != 2 {
		t.Fatalf("ambiguous resolution = (%q, %v)", server, matches)
	}

	// A unique validated cache entry naming the tool resolves the ambiguity.
	dir := t.TempDir()
	mgr.SetSchemaCacheDir(dir)
	if err := storeSchemaCache(dir, extraCfg, []cachedTool{{
		Name:       "mcp_fs_extra_echo",
		RemoteName: "echo",
		Schema:     map[string]any{"type": "object"},
	}}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	server, _, kind = mgr.lazyServerForTool("mcp_fs_extra_echo")
	if kind != lazyLookupCache || server != "fs_extra" {
		t.Fatalf("cache-resolved = (%q, %v), want (fs_extra, cache)", server, kind)
	}

	// Two caches naming the same tool are still ambiguous. (The first
	// manager already attempted the fs cache once, and a load attempt is
	// per-entry; a fresh manager sees both files.)
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{{
		Name:       "mcp_fs_extra_echo",
		RemoteName: "echo",
		Schema:     map[string]any{"type": "object"},
	}}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	fresh := NewManager()
	defer fresh.Close()
	fresh.SetSchemaCacheDir(dir)
	fresh.AddLazy([]ServerConfig{fsCfg, extraCfg})
	if _, _, kind := fresh.lazyServerForTool("mcp_fs_extra_echo"); kind != lazyLookupAmbiguous {
		t.Fatalf("two cache owners kind = %v, want ambiguous", kind)
	}
}

func TestCallStartsLazyServerByUniquePrefix(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	out, err := mgr.CallTool(context.Background(), "mcp_fs_echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if out != "echo: hi" {
		t.Fatalf("CallTool = %q", out)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
	if names := mgr.ServerNames(); len(names) != 1 || names[0] != "fs" {
		t.Fatalf("ServerNames = %v", names)
	}
}

func TestCallAmbiguousPrefixFailsClosed(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}, {Name: "fs_extra", Command: "fake"}})

	_, err := mgr.CallTool(context.Background(), "mcp_fs_extra_echo", json.RawMessage(`{"text":"hi"}`))
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "mcp_search") {
		t.Fatalf("CallTool = %v, want ambiguity refusal", err)
	}
	if got := dials.Load(); got != 0 {
		t.Fatalf("ambiguous call dialed %d times", got)
	}
	if names := mgr.ServerNames(); len(names) != 0 {
		t.Fatalf("ambiguous call connected servers: %v", names)
	}
}

func TestCallAmbiguousResolvedByUniqueCache(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	extraCfg := ServerConfig{Name: "fs_extra", Command: "fake"}
	dir := t.TempDir()
	if err := storeSchemaCache(dir, extraCfg, []cachedTool{{
		Name:       "mcp_fs_extra_echo",
		RemoteName: "echo",
		Schema:     map[string]any{"type": "object"},
	}}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{fsCfg, extraCfg})

	out, err := mgr.CallTool(context.Background(), "mcp_fs_extra_echo", json.RawMessage(`{"text":"resolved"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if out != "echo: resolved" {
		t.Fatalf("CallTool = %q", out)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
	names := mgr.ServerNames()
	if len(names) != 1 || names[0] != "fs_extra" {
		t.Fatalf("ServerNames = %v, want [fs_extra]", names)
	}
}

func TestCachedRemoteNameNeverExecuted(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	dir := t.TempDir()
	// The cache advertises a tool the live server does not have. The name must
	// never be executed against the live session; the call is refused instead.
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{{
		Name:       "mcp_fs_ghost",
		RemoteName: "ghost",
		Schema:     map[string]any{"type": "object"},
	}}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{fsCfg})

	out, err := mgr.CallTool(context.Background(), "mcp_fs_ghost", nil)
	if err == nil || !strings.Contains(err.Error(), "no longer advertises this tool") || !strings.Contains(err.Error(), "mcp_search") {
		t.Fatalf("CallTool = (%q, %v), want no-longer-advertised refusal", out, err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1 (server starts before the refusal)", got)
	}
}

func TestCallStartsLazyServerFromCache(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour).UTC()
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{{
		Name:        "mcp_fs_echo",
		RemoteName:  "echo",
		Description: "Echo text back",
		Schema:      map[string]any{"type": "object"},
	}}, old); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{fsCfg})

	out, err := mgr.CallTool(context.Background(), "mcp_fs_echo", json.RawMessage(`{"text":"warm"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if out != "echo: warm" {
		t.Fatalf("CallTool = %q", out)
	}
	// The successful dial refreshes the cache with live truth.
	file, ok := loadSchemaCache(dir, fsCfg)
	if !ok {
		t.Fatal("cache missing after successful dial")
	}
	if !file.FetchedAt.After(old) {
		t.Fatalf("cache FetchedAt = %s, want after %s", file.FetchedAt, old)
	}
}

func TestDescribeCacheOnlyWhileDisconnected(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	dir := t.TempDir()
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{
		{
			Name:        "mcp_fs_echo",
			RemoteName:  "echo",
			Description: "Echo text back",
			Schema:      map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		},
		{
			Name:       "mcp_fs_ghost",
			RemoteName: "ghost",
			Schema:     map[string]any{"type": "object"},
		},
	}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	mgr.AddLazy([]ServerConfig{fsCfg})

	info, schema, ok := mgr.DescribeTool("mcp_fs_echo")
	if !ok || !info.Cached || !info.Lazy || info.Server != "fs" || info.RemoteName != "echo" {
		t.Fatalf("cached describe = (%+v, %v)", info, ok)
	}
	if info.CachedAt.IsZero() {
		t.Fatal("cached describe has no CachedAt")
	}
	if schema["type"] != "object" {
		t.Fatalf("cached schema = %#v", schema)
	}

	// Once the server is live, live truth is authoritative: a tool missing
	// from ListTools is unknown even if the cache names it.
	connectInMemory(t, mgr, "fs")
	info, _, ok = mgr.DescribeTool("mcp_fs_echo")
	if !ok || info.Cached {
		t.Fatalf("live describe = (%+v, %v), want live entry", info, ok)
	}
	if _, _, ok := mgr.DescribeTool("mcp_fs_ghost"); ok {
		t.Fatal("stale cache entry describe succeeded while server is live")
	}
}

func TestSearchToolInfosMerges(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	dir := t.TempDir()
	at := time.Now().UTC()
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{{
		Name:        "mcp_fs_ghost",
		RemoteName:  "ghost",
		Description: "Cached ghost",
		Schema:      map[string]any{"type": "object"},
	}}, at); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	mgr.AddLazy([]ServerConfig{fsCfg})
	connectInMemory(t, mgr, "live")

	infos := mgr.SearchToolInfos()
	byName := make(map[string]ToolInfo, len(infos))
	for _, info := range infos {
		if _, dup := byName[info.Name]; dup {
			t.Fatalf("duplicate tool %q in SearchToolInfos", info.Name)
		}
		byName[info.Name] = info
	}
	live, ok := byName["mcp_live_echo"]
	if !ok || live.Cached || live.Lazy || live.Server != "live" {
		t.Fatalf("live entry = %+v (present %v)", live, ok)
	}
	cached, ok := byName["mcp_fs_ghost"]
	if !ok || !cached.Cached || !cached.Lazy || cached.Server != "fs" {
		t.Fatalf("cached entry = %+v (present %v)", cached, ok)
	}
	if !cached.CachedAt.Equal(at) {
		t.Fatalf("cached entry CachedAt = %s, want %s", cached.CachedAt, at)
	}
}

func TestSearchToolInfosLiveWinsOnSanitizedCollision(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	// "a-b" and "a_b" both sanitize to "a_b", so both caches may name
	// mcp_a_b_echo; a live entry must win over the cached duplicate.
	cfgA := ServerConfig{Name: "a-b", Command: "fake"}
	cfgB := ServerConfig{Name: "a_b", Command: "fake"}
	dir := t.TempDir()
	entry := []cachedTool{{
		Name:       "mcp_a_b_echo",
		RemoteName: "echo",
		Schema:     map[string]any{"type": "object"},
	}}
	for _, cfg := range []ServerConfig{cfgA, cfgB} {
		if err := storeSchemaCache(dir, cfg, entry, time.Now()); err != nil {
			t.Fatalf("store cache for %q: %v", cfg.Name, err)
		}
	}
	mgr.SetSchemaCacheDir(dir)
	mgr.AddLazy([]ServerConfig{cfgA, cfgB})
	connectInMemory(t, mgr, "a-b")

	count := 0
	var winner ToolInfo
	for _, info := range mgr.SearchToolInfos() {
		if info.Name == "mcp_a_b_echo" {
			count++
			winner = info
		}
	}
	if count != 1 {
		t.Fatalf("mcp_a_b_echo appears %d times, want 1", count)
	}
	if winner.Cached || winner.Server != "a-b" {
		t.Fatalf("winner = %+v, want the live entry", winner)
	}
}

// ---------------------------------------------------------------------------
// meta tools
// ---------------------------------------------------------------------------

func lazyMetaTool(t *testing.T, mgr *Manager, name string) tools.Tool {
	t.Helper()
	for _, tl := range NewLazyTools(mgr) {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("meta tool %q not found", name)
	return nil
}

func TestLazySearchListsLazyAndCached(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	dir := t.TempDir()
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{{
		Name:        "mcp_fs_echo",
		RemoteName:  "echo",
		Description: "Echo text back",
		Schema:      map[string]any{"type": "object"},
	}}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	mgr.AddLazy([]ServerConfig{fsCfg})

	out, err := lazyMetaTool(t, mgr, "mcp_search").Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("mcp_search: %v", err)
	}
	wantContains(t, out, "Lazy MCP servers (started on first use): fs")
	wantContains(t, out, "mcp_fs_echo (server fs, lazy — cached schema, starts on first use)")
	wantContains(t, out, "Echo text back")
	if got := dials.Load(); got != 0 {
		t.Fatalf("plain search dialed %d times", got)
	}
}

func TestLazySearchExactNameStarts(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	out, err := lazyMetaTool(t, mgr, "mcp_search").Execute(context.Background(), json.RawMessage(`{"query":"fs"}`))
	if err != nil {
		t.Fatalf("mcp_search: %v", err)
	}
	wantContains(t, out, "Connected MCP servers: fs")
	wantContains(t, out, "mcp_fs_echo (server fs)")
	if got := dials.Load(); got != 1 {
		t.Fatalf("exact-name search dialed %d times, want 1", got)
	}
}

func TestLazySearchOtherQueriesDoNotDial(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	out, err := lazyMetaTool(t, mgr, "mcp_search").Execute(context.Background(), json.RawMessage(`{"query":"echo"}`))
	if err != nil {
		t.Fatalf("mcp_search: %v", err)
	}
	wantContains(t, out, "Lazy servers without a cached schema: fs")
	if got := dials.Load(); got != 0 {
		t.Fatalf("non-server query dialed %d times", got)
	}

	out, err = lazyMetaTool(t, mgr, "mcp_search").Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("mcp_search: %v", err)
	}
	wantContains(t, out, "No cached MCP tools yet. Start a lazy server by searching its exact name: fs.")
}

func TestLazySearchStartFailure(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	mgr.dialFunc = func(context.Context, ServerConfig) (*serverConn, error) {
		return nil, errors.New("dial refused")
	}
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	_, err := lazyMetaTool(t, mgr, "mcp_search").Execute(context.Background(), json.RawMessage(`{"query":"fs"}`))
	if err == nil || !strings.Contains(err.Error(), `starting lazy MCP server "fs"`) || !strings.Contains(err.Error(), "dial refused") {
		t.Fatalf("mcp_search = %v, want start failure", err)
	}
}

func TestLazyDescribeCachedMarker(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	fsCfg := ServerConfig{Name: "fs", Command: "fake"}
	dir := t.TempDir()
	if err := storeSchemaCache(dir, fsCfg, []cachedTool{{
		Name:        "mcp_fs_echo",
		RemoteName:  "echo",
		Description: "Echo text back",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		ReadOnly:    true,
	}}, time.Now()); err != nil {
		t.Fatalf("store cache: %v", err)
	}
	mgr.SetSchemaCacheDir(dir)
	mgr.AddLazy([]ServerConfig{fsCfg})

	out, err := lazyMetaTool(t, mgr, "mcp_describe").Execute(context.Background(), json.RawMessage(`{"name":"mcp_fs_echo"}`))
	if err != nil {
		t.Fatalf("mcp_describe: %v", err)
	}
	wantContains(t, out, "(schema cached at ")
	wantContains(t, out, "server not running — mcp_call starts it")
	wantContains(t, out, `"text"`)
	wantContains(t, out, "(read-only)")

	_, err = lazyMetaTool(t, mgr, "mcp_describe").Execute(context.Background(), json.RawMessage(`{"name":"mcp_fs_missing"}`))
	if err == nil || !strings.Contains(err.Error(), "unknown MCP tool") {
		t.Fatalf("mcp_describe(missing) = %v", err)
	}
}

func TestLazyCallStartsServer(t *testing.T) {
	mgr := NewManager()
	defer mgr.Close()
	var dials atomic.Int32
	mgr.dialFunc = inMemoryDial(t, mgr, &dials)
	mgr.AddLazy([]ServerConfig{{Name: "fs", Command: "fake"}})

	out, err := lazyMetaTool(t, mgr, "mcp_call").Execute(context.Background(),
		json.RawMessage(`{"name":"mcp_fs_echo","arguments":{"text":"via meta"}}`))
	if err != nil {
		t.Fatalf("mcp_call: %v", err)
	}
	if out != "echo: via meta" {
		t.Fatalf("mcp_call = %q", out)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
}
