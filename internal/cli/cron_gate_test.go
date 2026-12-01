package cli

import (
	"context"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// TestCronCommandGatePolicy pins the scheduler gate to the same policy
// MakeCronJobExecutor applies to an agent job's tool calls: dangerous shell is
// refused unless the job opted in with allow_dangerous and the profile is not
// locked to deny-dangerous.
func TestCronCommandGatePolicy(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ApprovalMode = config.ApprovalDenyDangerous
	rt := &Runtime{Cfg: cfg, WorkDir: t.TempDir()}
	gate := rt.CronCommandGate()

	if err := gate(context.Background(), &store.CronJob{AllowDangerous: true}, "rm -rf /"); err == nil {
		t.Fatal("deny-dangerous profile must refuse a dangerous script even with allow_dangerous")
	}
	if err := gate(context.Background(), &store.CronJob{}, "echo ok"); err != nil {
		t.Fatalf("safe command refused: %v", err)
	}

	// A permissive profile lets an opted-in job run a dangerous command, but
	// a job without allow_dangerous is still refused.
	cfg.ApprovalMode = config.ApprovalYOLO
	gate = rt.CronCommandGate()
	if err := gate(context.Background(), &store.CronJob{AllowDangerous: true}, "rm -rf /tmp/x"); err != nil {
		t.Fatalf("allow_dangerous job refused in a permissive profile: %v", err)
	}
	if err := gate(context.Background(), &store.CronJob{}, "rm -rf /tmp/x"); err == nil {
		t.Fatal("dangerous command without allow_dangerous should be refused")
	}
}
