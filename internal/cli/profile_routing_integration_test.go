package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/gateway"
	"github.com/Miku0139oao/go-agent/internal/store"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// integrationAdapter is a minimal gateway.Adapter recording replies.
type integrationAdapter struct {
	name string

	mu   sync.Mutex
	sent []string
}

func (a *integrationAdapter) Name() string { return a.name }

func (a *integrationAdapter) Start(context.Context, func(context.Context, gateway.IncomingMessage)) error {
	return nil
}

func (a *integrationAdapter) SendText(_ context.Context, _ gateway.Target, text string) error {
	a.mu.Lock()
	a.sent = append(a.sent, text)
	a.mu.Unlock()
	return nil
}

func (a *integrationAdapter) SendTyping(context.Context, gateway.Target) error { return nil }

func (a *integrationAdapter) RequestApproval(context.Context, gateway.Target, tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	return tools.DecisionDeny, nil
}

func (a *integrationAdapter) Stop(context.Context) error { return nil }

func (a *integrationAdapter) sentTexts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.sent...)
}

// profilePrimaryResources mirrors what gateway start hands the router.
func profilePrimaryResources(rt *Runtime) gateway.Resources {
	return gateway.Resources{
		Config:          rt.Cfg,
		Paths:           rt.Paths,
		Store:           rt.Store,
		Memory:          rt.Memory,
		ReviewMemory:    rt.ReviewMemoryWriter(),
		SkillsLoader:    rt.SkillsLoader,
		SkillsManager:   rt.SkillsManager,
		ReviewSkills:    rt.ReviewSkillsManager(),
		WorkingDir:      rt.WorkDir,
		ExtraTools:      rt.ExtraTools(false),
		Hooks:           rt.Hooks,
		SessionSearcher: rt.SessionSearcher(),
		ProviderFactory: rt.ProviderFor,
		Backend:         rt.ExecBackend,
		Env:             rt.Env,
		BTWProvider:     rt.BTWProvider,
		BTWModel:        rt.BTWModel,
		MCP:             rt.MCP,
	}
}

// TestProfileRoutingIntegrationTwoHomes is the §14.3 integration test: one
// gateway process, a primary home and a routed guest home. A routed message
// must run on the guest runtime (guest provider, guest state.db), the primary
// store must stay untouched, unmatched chats are dropped, a route to a
// missing profile fails closed with a notice, and /status reports the
// profile.
func TestProfileRoutingIntegrationTwoHomes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	base := t.TempDir()
	guestHome := filepath.Join(base, config.ProfilesDirName, "guest")
	if err := os.MkdirAll(guestHome, 0o755); err != nil {
		t.Fatalf("create guest home: %v", err)
	}
	baseBodies := setupCapturingLLM(t, base)
	guestBodies := setupCapturingLLM(t, guestHome)

	primaryRT, err := LoadRuntime(ctx, RuntimeOptions{HomeDir: base})
	if err != nil {
		t.Fatalf("LoadRuntime(primary): %v", err)
	}
	defer func() { _ = primaryRT.Close() }()

	// The route table and policy come from the base home's gateway block; a
	// guest preset runs with the local backend, which the operator opts into.
	primaryRT.Cfg.Gateway.ProfileRouting.OnUnmatched = config.OnUnmatchedDeny
	primaryRT.Cfg.Gateway.ProfileRouting.AllowLocalUnsandboxedProfiles = true
	primaryRT.Cfg.Gateway.ProfileRoutes = []config.ProfileRoute{
		{Name: "guest-route", Platform: "discord", Profile: "guest", ChatID: "chan-guest"},
		{Name: "ghost-route", Platform: "discord", Profile: "ghost", ChatID: "chan-ghost"},
	}

	primary := profilePrimaryResources(primaryRT)
	cache := NewProfileCache(ProfileCacheOptions{
		BaseHome: base,
		Gateway:  primaryRT.Cfg.Gateway,
		Primary:  &primary,
	})
	defer cache.CloseAll(ctx)

	router := gateway.NewRouter(gateway.RouterConfig{
		Resources:     primary,
		DeliveryStore: primaryRT.Store,
		Profiles:      cache,
	})
	cache.SetEvictHook(router.RetireProfileChats)
	adapter := &integrationAdapter{name: "discord"}
	router.RegisterAdapter(adapter)

	// A plain routed message runs a real turn end to end.
	router.HandleMessage(ctx, adapter, gateway.IncomingMessage{
		Target:       gateway.Target{Platform: "discord", ChatID: "chan-guest", UserID: "u1"},
		Text:         "hello",
		RouteChatIDs: []string{"chan-guest"},
	})
	texts := adapter.sentTexts()
	if len(texts) == 0 || !strings.Contains(strings.Join(texts, "\n"), "canned response") {
		t.Fatalf("routed turn replies = %q", texts)
	}
	// The turn used the guest home's provider, not the primary's.
	nextBody(t, guestBodies)
	select {
	case body := <-baseBodies:
		t.Fatalf("routed turn called the primary provider: %v", body)
	default:
	}

	// The session lives in the guest store only.
	var guestStore *store.Store
	cache.mu.Lock()
	for _, entry := range cache.entries {
		if entry.name == "guest" && entry.rt != nil {
			guestStore = entry.rt.Store
		}
	}
	cache.mu.Unlock()
	if guestStore == nil {
		t.Fatal("guest profile is not resident after its turn")
	}
	sess, err := guestStore.FindLatestSessionByExternalChat(ctx, "discord", "chan-guest")
	if err != nil || sess == nil {
		t.Fatalf("guest store session = %v, %v", sess, err)
	}
	if _, err := primaryRT.Store.FindLatestSessionByExternalChat(ctx, "discord", "chan-guest"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("primary store holds a routed session (err = %v)", err)
	}

	// /status reports the chat's profile.
	router.HandleMessage(ctx, adapter, gateway.IncomingMessage{
		Target:       gateway.Target{Platform: "discord", ChatID: "chan-guest", UserID: "u1"},
		Text:         "/status",
		RouteChatIDs: []string{"chan-guest"},
	})
	if joined := strings.Join(adapter.sentTexts(), "\n"); !strings.Contains(joined, "Profile: guest") {
		t.Fatalf("/status is missing the profile line: %q", joined)
	}

	// An unmatched chat is dropped silently: no reply, no session anywhere.
	before := len(adapter.sentTexts())
	router.HandleMessage(ctx, adapter, gateway.IncomingMessage{
		Target: gateway.Target{Platform: "discord", ChatID: "chan-other", UserID: "u2"},
		Text:   "hi",
	})
	if got := len(adapter.sentTexts()); got != before {
		t.Fatalf("unmatched chat got a reply: %q", adapter.sentTexts()[before:])
	}
	if _, err := guestStore.FindLatestSessionByExternalChat(ctx, "discord", "chan-other"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unmatched chat created a session (err = %v)", err)
	}
	if _, err := primaryRT.Store.FindLatestSessionByExternalChat(ctx, "discord", "chan-other"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unmatched chat created a primary session (err = %v)", err)
	}

	// A route to a missing profile home fails closed with one short notice.
	router.HandleMessage(ctx, adapter, gateway.IncomingMessage{
		Target:       gateway.Target{Platform: "discord", ChatID: "chan-ghost", UserID: "u3"},
		Text:         "hello?",
		RouteChatIDs: []string{"chan-ghost"},
	})
	ghostReplies := adapter.sentTexts()[len(adapter.sentTexts())-1]
	if !strings.Contains(ghostReplies, "temporarily unavailable") {
		t.Fatalf("missing-profile reply = %q", ghostReplies)
	}
	if _, err := primaryRT.Store.FindLatestSessionByExternalChat(ctx, "discord", "chan-ghost"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing-profile route fell back to primary (err = %v)", err)
	}
}
