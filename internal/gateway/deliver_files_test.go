package gateway

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestRouterDeliverFiles pins the cron attachment path end to end: validated
// files are sent through the adapter's SendMedia bare (no caption — the job
// text already went out as its own message), denied/oversized/outside paths
// are skipped without failing the others, and per-run budgets hold.
func TestRouterDeliverFiles(t *testing.T) {
	media := newMediaMockAdapter("discord")
	f := newRouterFixture(t)
	r := f.makeRouterWith(media, 0)

	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("x"), 512)...)
	write := func(name string, data []byte) string {
		p := filepath.Join(f.workingDir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}
	pngPath := write("chart.png", png)
	envPath := write(".env", []byte("SECRET=1"))
	bigPath := write("big.png", append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("x"), 8*1024)...))

	ctx := context.Background()
	err := r.DeliverFiles(ctx, "discord", "chan-cron", []string{
		pngPath,
		envPath,                   // sensitive name
		bigPath,                   // over the adapter's image limit
		"/definitely/missing.png", // missing file
	})
	if err != nil {
		t.Fatalf("DeliverFiles: %v", err)
	}
	calls := media.mediaCalls()
	if len(calls) != 1 {
		t.Fatalf("sent %d attachments, want 1: %+v", len(calls), calls)
	}
	got := calls[0]
	if got.target.ChatID != "chan-cron" || got.target.Platform != "discord" {
		t.Fatalf("target = %+v", got.target)
	}
	if got.media.Kind != MediaKindImage || got.media.MIMEType != "image/png" {
		t.Fatalf("media = %s/%s", got.media.Kind, got.media.MIMEType)
	}
	if got.media.Caption != "" {
		t.Fatalf("caption = %q, want empty (cron attachments go out bare)", got.media.Caption)
	}
	if !bytes.Equal(got.media.Data, png) {
		t.Fatal("delivered bytes differ from the file")
	}

	// Unknown platform and adapters without MediaAdapter fail loudly.
	if err := r.DeliverFiles(ctx, "nope", "chan", []string{pngPath}); err == nil {
		t.Fatal("unknown platform accepted")
	}
	textOnly := newMockAdapter("whatsapp")
	r2 := f.makeRouterWith(textOnly, 0)
	if err := r2.DeliverFiles(ctx, "whatsapp", "chat", []string{pngPath}); err == nil {
		t.Fatal("adapter without MediaAdapter accepted")
	}
}

// TestRouterDeliverFilesPerRunBudget pins the 4-file / 32 MiB cap: extra
// files are skipped, delivered text never fails because of them.
func TestRouterDeliverFilesPerRunBudget(t *testing.T) {
	media := newMediaMockAdapter("discord")
	f := newRouterFixture(t)
	r := f.makeRouterWith(media, 0)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("y"), 128)...)
	var files []string
	for i := 0; i < maxCronDeliverFiles+2; i++ {
		p := filepath.Join(f.workingDir, "f"+string(rune('0'+i))+".png")
		if err := os.WriteFile(p, png, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		files = append(files, p)
	}
	if err := r.DeliverFiles(context.Background(), "discord", "chan", files); err != nil {
		t.Fatalf("DeliverFiles: %v", err)
	}
	if got := len(media.mediaCalls()); got != maxCronDeliverFiles {
		t.Fatalf("sent %d attachments, want the %d-file cap", got, maxCronDeliverFiles)
	}
}

// TestRouterDeliverFilesValidation pins target validation: an empty target is
// refused before anything is read.
func TestRouterDeliverFilesValidation(t *testing.T) {
	media := newMediaMockAdapter("discord")
	f := newRouterFixture(t)
	r := f.makeRouterWith(media, 0)
	p := filepath.Join(f.workingDir, "a.png")
	if err := os.WriteFile(p, append([]byte("\x89PNG\r\n\x1a\n"), []byte("body")...), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := r.DeliverFiles(context.Background(), "discord", "", []string{p}); err == nil {
		t.Fatal("empty target accepted")
	}
}

// flakyMediaAdapter fails a fixed number of leading SendMedia calls so tests
// can pin that one failed upload is reported without stopping the batch.
type flakyMediaAdapter struct {
	*mediaMockAdapter

	mu     sync.Mutex
	failAt int
}

func (a *flakyMediaAdapter) SendMedia(ctx context.Context, target Target, media OutboundMedia) error {
	a.mu.Lock()
	fail := a.failAt > 0
	if fail {
		a.failAt--
	}
	a.mu.Unlock()
	if fail {
		return errors.New("upload refused")
	}
	return a.mediaMockAdapter.SendMedia(ctx, target, media)
}

// deliverFilesFixture writes PNG files into a fresh router's working dir.
func deliverFilesFixture(t *testing.T, adapter Adapter) (*Router, string) {
	t.Helper()
	f := newRouterFixture(t)
	return f.makeRouterWith(adapter, 0), f.workingDir
}

func writeDeliverable(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

// TestRouterDeliverFilesGoOutBare pins the cron attachment policy: files carry
// no caption. The scheduler delivers the job's text as its own message first,
// so a caption would show the same text twice (a one-PDF push arrived as the
// text message plus the identical caption on the document).
func TestRouterDeliverFilesGoOutBare(t *testing.T) {
	media := newMediaMockAdapter("whatsapp")
	r, dir := deliverFilesFixture(t, media)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("c"), 256)...)
	first := writeDeliverable(t, dir, "chart.png", png)
	second := writeDeliverable(t, dir, "table.png", png)

	if err := r.DeliverFiles(context.Background(), "whatsapp", "chat-caption", []string{first, second}); err != nil {
		t.Fatalf("DeliverFiles: %v", err)
	}
	calls := media.mediaCalls()
	if len(calls) != 2 {
		t.Fatalf("sent %d attachments, want 2", len(calls))
	}
	for i, call := range calls {
		if call.media.Caption != "" {
			t.Fatalf("attachment %d caption = %q, want empty (the text is its own message)", i, call.media.Caption)
		}
	}
}

// TestRouterDeliverFilesFailedSendDoesNotStopBatch pins that one failed upload
// is reported while later files still go out, all bare.
func TestRouterDeliverFilesFailedSendDoesNotStopBatch(t *testing.T) {
	base := newMediaMockAdapter("whatsapp")
	adapter := &flakyMediaAdapter{mediaMockAdapter: base, failAt: 1}
	r, dir := deliverFilesFixture(t, adapter)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("f"), 256)...)
	first := writeDeliverable(t, dir, "a.png", png)
	second := writeDeliverable(t, dir, "b.png", png)

	err := r.DeliverFiles(context.Background(), "whatsapp", "chat", []string{first, second})
	if err == nil || !strings.Contains(err.Error(), "upload refused") {
		t.Fatalf("error = %v, want the failed upload reported", err)
	}
	calls := base.mediaCalls()
	if len(calls) != 1 {
		t.Fatalf("delivered %d attachments, want the one that succeeded", len(calls))
	}
	if calls[0].media.Caption != "" {
		t.Fatalf("caption = %q, want empty", calls[0].media.Caption)
	}
}
