package tui

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/curator"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
)

func newREPLIdleFixture(t *testing.T) (*curator.Curator, *store.Store, string) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	dir := t.TempDir()
	loader := skills.NewLoader(dir, nil, nil)
	cur := curator.New(curator.Options{Store: st, Loader: loader, SkillsDir: dir})
	t.Cleanup(func() {
		_ = cur.Close(context.Background())
		_ = st.Close()
	})
	return cur, st, dir
}

func TestREPLIdleCuratorStopsWithContext(t *testing.T) {
	cur, st, dir := newREPLIdleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	startREPLIdleCurator(ctx, cur, 20*time.Millisecond)
	cancel()
	time.Sleep(80 * time.Millisecond)
	entries, err := st.ListSkillAudit(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("pass ran after ctx cancel: %+v", entries)
	}
	if _, err := os.Stat(filepath.Join(dir, ".curate.lock")); !os.IsNotExist(err) {
		t.Fatalf("sentinel left behind: %v", err)
	}
}

func TestREPLIdleCuratorSkipsWhileBusy(t *testing.T) {
	cur, st, _ := newREPLIdleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := startREPLIdleCurator(ctx, cur, 15*time.Millisecond)
	idle.setBusy(true)
	time.Sleep(80 * time.Millisecond)
	entries, err := st.ListSkillAudit(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListSkillAudit: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("pass ran while a turn was in flight: %+v", entries)
	}

	idle.setBusy(false)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		entries, err = st.ListSkillAudit(context.Background(), 10)
		if err == nil && len(entries) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(entries) == 0 {
		t.Fatal("idle pass did not run after the turn finished")
	}
	if entries[0].Action != store.SkillAuditCuratorRun {
		t.Fatalf("audit action = %q", entries[0].Action)
	}
}
