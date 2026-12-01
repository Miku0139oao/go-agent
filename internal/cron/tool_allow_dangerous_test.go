package cron

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestManageToolAllowDangerousFailClosed pins that a model-facing ManageTool
// does not offer allow_dangerous by default and refuses a client that injects
// the field anyway: scheduling an unattended YOLO job must be a human
// decision (`cron add --allow-dangerous` or config).
func TestManageToolAllowDangerousFailClosed(t *testing.T) {
	st := newTestStore(t)
	tool := NewManageTool(st)
	tool.NowFunc = func() time.Time { return time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC) }

	schema := tool.ParametersSchema()
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["allow_dangerous"]; ok {
		t.Fatal("allow_dangerous is exposed to the model by default")
	}

	raw, err := json.Marshal(map[string]any{
		"action":          "create",
		"name":            "yolo",
		"schedule_expr":   "0 9 * * *",
		"prompt":          "do things",
		"allow_dangerous": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = tool.Execute(context.Background(), raw)
	if err == nil {
		t.Fatal("create with an injected allow_dangerous succeeded")
	}
	if !strings.Contains(err.Error(), "allow_dangerous") {
		t.Fatalf("error does not mention allow_dangerous: %v", err)
	}

	// No job may have been created by the refused call.
	jobs, lerr := st.ListCronJobs(context.Background(), false)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(jobs) != 0 {
		t.Fatalf("refused create left %d job(s)", len(jobs))
	}

	// The operator-enabled path exposes the field and accepts it.
	tool.AllowDangerousParam = true
	schema = tool.ParametersSchema()
	props, _ = schema["properties"].(map[string]any)
	if _, ok := props["allow_dangerous"]; !ok {
		t.Fatal("allow_dangerous missing after AllowDangerousParam")
	}
	if _, err := tool.Execute(context.Background(), raw); err != nil {
		t.Fatalf("operator-enabled create failed: %v", err)
	}

	// A deny-dangerous profile still refuses even when the field is offered.
	tool.DenyDangerous = true
	if _, err := tool.Execute(context.Background(), raw); err == nil {
		t.Fatal("deny-dangerous profile accepted allow_dangerous")
	}
}
