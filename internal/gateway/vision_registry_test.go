package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// firstImageRequest returns the first chat request that carried an image.
func firstImageRequest(f *routerFixture) *llm.ChatRequest {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	for i := len(f.provider.requests) - 1; i >= 0; i-- {
		for _, msg := range f.provider.requests[i].Messages {
			if len(msg.Images) > 0 {
				req := f.provider.requests[i]
				return &req
			}
		}
	}
	return nil
}

// TestGatewayVisionAnalyzeRegistered pins §12.3: a primary chat's registry
// carries vision_analyze, bound to the chat's provider/model, and it can read
// an image saved under the home's MCP media directory.
func TestGatewayVisionAnalyzeRegistered(t *testing.T) {
	f := newRouterFixture(t)
	f.provider.setFn(textReply("a blue chart"))

	png := append([]byte("\x89PNG\r\n\x1a\n"), []byte("vision-body")...)
	mediaDir := filepath.Join(f.paths.TmpDir, "mcp_media")
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		t.Fatalf("mkdir media: %v", err)
	}
	imagePath := filepath.Join(mediaDir, "mcp_0123456789abcdef.png")
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatalf("write image: %v", err)
	}

	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chan-vision"})
	provider, err := f.factory("mock", "test-model")
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	registry, _, _, err := f.router.buildRegistry(ch, f.router.resourcesFor(ch), provider, "test-model", func() string { return "" })
	if err != nil {
		t.Fatalf("buildRegistry: %v", err)
	}
	vision, ok := registry.Get("vision_analyze")
	if !ok {
		t.Fatalf("vision_analyze missing from the gateway registry; tools: %v", registry.Names())
	}
	args, _ := json.Marshal(map[string]string{"image": imagePath, "prompt": "what is this?"})
	out, err := vision.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("vision_analyze: %v", err)
	}
	if out != "a blue chart" {
		t.Fatalf("vision answer = %q", out)
	}
	req := firstImageRequest(f)
	if req == nil {
		t.Fatal("no chat request carried the image")
	}
	if req.Model != "test-model" || len(req.Messages[0].Images) != 1 {
		t.Fatalf("vision request = model %q, %d image(s)", req.Model, len(req.Messages[0].Images))
	}
	if req.SystemPrompt != llm.VisionToolSystemPrompt {
		t.Fatalf("vision system prompt = %q", req.SystemPrompt)
	}
}

// TestGatewayVisionRespectsRemoteBackendGate pins the file-surface gate: a
// backend that cannot see the host workspace keeps vision_analyze out unless
// the operator opted in to unconfined local tools.
func TestGatewayVisionRespectsRemoteBackendGate(t *testing.T) {
	f := newRouterFixture(t)
	f.router.primary.Backend = noHostWorkspaceBackend{}
	ch := f.router.chatFor(Target{Platform: "discord", ChatID: "chan-gate"})
	provider, _ := f.factory("mock", "test-model")
	registry, _, _, err := f.router.buildRegistry(ch, f.router.resourcesFor(ch), provider, "test-model", func() string { return "" })
	if err != nil {
		t.Fatalf("buildRegistry: %v", err)
	}
	if _, ok := registry.Get("vision_analyze"); ok {
		t.Fatal("vision_analyze registered for a backend that cannot see the host workspace")
	}

	f.cfg.Sandbox.SSH.AllowUnconfinedFileTools = true
	registry, _, _, err = f.router.buildRegistry(ch, f.router.resourcesFor(ch), provider, "test-model", func() string { return "" })
	if err != nil {
		t.Fatalf("buildRegistry with opt-in: %v", err)
	}
	vision, ok := registry.Get("vision_analyze")
	if !ok {
		t.Fatal("vision_analyze missing despite the local-tools opt-in")
	}
	_ = vision
}

// noHostWorkspaceBackend is an ExecBackend without a host workspace view.
type noHostWorkspaceBackend struct{}

func (noHostWorkspaceBackend) Name() string { return "fake-remote" }
func (noHostWorkspaceBackend) Execute(context.Context, tools.ExecRequest) (tools.ExecResult, error) {
	return tools.ExecResult{}, nil
}
func (noHostWorkspaceBackend) HostsWorkspace() bool { return false }
