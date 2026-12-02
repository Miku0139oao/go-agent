package gateway

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRouterDeliverFiles pins the cron attachment path end to end: validated
// files are sent through the adapter's SendMedia with the message as caption,
// denied/oversized/outside paths are skipped without failing the others, and
// per-run budgets hold.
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
	bigPath := write("big.png", append(append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("x"), 8*1024)...)))

	ctx := context.Background()
	err := r.DeliverFiles(ctx, "discord", "chan-cron", "Scheduled job finished", []string{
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
	if got.media.Caption != "Scheduled job finished" {
		t.Fatalf("caption = %q", got.media.Caption)
	}
	if !bytes.Equal(got.media.Data, png) {
		t.Fatal("delivered bytes differ from the file")
	}

	// Unknown platform and adapters without MediaAdapter fail loudly.
	if err := r.DeliverFiles(ctx, "nope", "chan", "m", []string{pngPath}); err == nil {
		t.Fatal("unknown platform accepted")
	}
	textOnly := newMockAdapter("whatsapp")
	r2 := f.makeRouterWith(textOnly, 0)
	if err := r2.DeliverFiles(ctx, "whatsapp", "chat", "m", []string{pngPath}); err == nil {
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
	if err := r.DeliverFiles(context.Background(), "discord", "chan", "m", files); err != nil {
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
	if err := r.DeliverFiles(context.Background(), "discord", "", "m", []string{p}); err == nil {
		t.Fatal("empty target accepted")
	}
}
