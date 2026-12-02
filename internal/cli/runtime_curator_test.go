package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/curator"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func TestRuntimeStartCuratorGatedByOnStartup(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dir := t.TempDir()
	loader := skills.NewLoader(dir, nil, nil)
	cur := curator.New(curator.Options{Store: st, Loader: loader, SkillsDir: dir})
	t.Cleanup(func() { _ = cur.Close(context.Background()) })

	cfg := config.DefaultConfig()
	cfg.Skills.Curate.OnStartup = false
	rt := &Runtime{Cfg: cfg, Curator: cur, Store: st}
	rt.StartCurator(context.Background())
	time.Sleep(30 * time.Millisecond)
	entries, err := st.ListSkillAudit(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("startup pass ran while on_startup=false: %+v", entries)
	}

	cfg.Skills.Curate.OnStartup = true
	rt.StartCurator(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		entries, err = st.ListSkillAudit(context.Background(), 10)
		if err == nil && len(entries) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(entries) == 0 || entries[0].Action != store.SkillAuditCuratorRun {
		t.Fatalf("startup audit row missing: %+v", entries)
	}
	if got := entries[0].Detail; !strings.Contains(got, "trigger=startup") {
		t.Fatalf("startup detail = %q", got)
	}
}
