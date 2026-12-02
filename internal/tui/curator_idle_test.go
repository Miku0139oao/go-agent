package tui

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

func newIdleCuratorModel(t *testing.T, idleMinutes int) (*Model, *curator.Curator, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	dir := t.TempDir()
	loader := skills.NewLoader(dir, nil, nil)
	cur := curator.New(curator.Options{Store: st, Loader: loader, SkillsDir: dir})
	cfg := config.DefaultConfig()
	cfg.Skills.Curate.IdleMinutes = idleMinutes
	m := NewModel(context.Background(), Options{Config: cfg, Curator: cur})
	t.Cleanup(func() {
		_ = cur.Close(context.Background())
		_ = st.Close()
	})
	return m, cur, st
}

func TestIdleCuratorTriggersOncePerWindow(t *testing.T) {
	m, _, _ := newIdleCuratorModel(t, 1)
	if m.curatorIdle != time.Minute {
		t.Fatalf("curatorIdle = %v", m.curatorIdle)
	}
	now := time.Now()
	// Recent activity: the tick re-arms but does not run a pass.
	m.lastActivity = now
	m.lastCuratorAt = now
	before := m.lastCuratorAt
	updated, cmd := m.Update(curatorTickMsg{})
	if cmd == nil {
		t.Fatal("tick did not re-arm")
	}
	if !updated.(*Model).lastCuratorAt.Equal(before) {
		t.Fatal("pass started while the user was active")
	}

	// Idle for longer than the window: the tick claims the window.
	m.lastActivity = now.Add(-2 * time.Minute)
	m.lastCuratorAt = now.Add(-2 * time.Minute)
	updated, cmd = m.Update(curatorTickMsg{})
	mm := updated.(*Model)
	if cmd == nil {
		t.Fatal("tick did not return commands")
	}
	if time.Since(mm.lastCuratorAt) > time.Second {
		t.Fatal("idle trigger did not update lastCuratorAt")
	}

	// While busy, even an idle window does not start a pass.
	m.busy = true
	mm.lastActivity = time.Now().Add(-2 * time.Minute)
	mm.lastCuratorAt = time.Now().Add(-2 * time.Minute)
	stamp := mm.lastCuratorAt
	updated, _ = mm.Update(curatorTickMsg{})
	if !updated.(*Model).lastCuratorAt.Equal(stamp) {
		t.Fatal("pass started while a turn was running")
	}
}

func TestIdleCuratorDisabledWithoutTrigger(t *testing.T) {
	m, _, _ := newIdleCuratorModel(t, 0)
	if cmd := m.Init(); cmd == nil {
		t.Fatal("Init returned no commands")
	}
	updated, cmd := m.Update(curatorTickMsg{})
	if cmd != nil {
		t.Fatalf("disabled curator re-armed a tick: %v", cmd)
	}
	if updated.(*Model).curatorIdle != 0 {
		t.Fatal("curatorIdle set with idle_minutes 0")
	}
}

func TestIdleCuratorRunAndNotice(t *testing.T) {
	m, cur, _ := newIdleCuratorModel(t, 1)
	msg, ok := m.runCurator()().(curatorDoneMsg)
	if !ok {
		t.Fatalf("runCurator returned %T", msg)
	}
	if msg.err != nil || msg.result.Trigger != curator.TriggerIdle {
		t.Fatalf("curator run = %+v, %v", msg.result, msg.err)
	}
	_ = cur

	// A change result produces one faint notice; no change stays silent.
	changed := curatorDoneMsg{result: curator.Result{Trigger: curator.TriggerIdle, Archived: 2, MarkedStale: 1}}
	m.Update(changed)
	if len(m.items) == 0 {
		t.Fatal("notice block not appended")
	}
	last := m.items[len(m.items)-1]
	if !strings.Contains(last.text, "⊕ curator: archived 2, marked stale 1") {
		t.Fatalf("notice = %q", last.text)
	}
	quiet := curatorDoneMsg{result: curator.Result{Trigger: curator.TriggerIdle}}
	before := len(m.items)
	m.Update(quiet)
	if len(m.items) != before {
		t.Fatal("no-change pass appended a notice")
	}
}
