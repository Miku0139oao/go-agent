package gateway

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"

	"github.com/Miku0139oao/go-agent/internal/config"
)

func TestBuildDiscordMediaMessage(t *testing.T) {
	data := []byte("file-bytes")
	msg := buildDiscordMediaMessage(OutboundMedia{
		Filename: "chart.png",
		MIMEType: "image/png",
		Caption:  strings.Repeat("c", 2500),
		Data:     data,
		Kind:     MediaKindImage,
	})
	if len(msg.Files) != 1 {
		t.Fatalf("files = %d, want 1", len(msg.Files))
	}
	if msg.Files[0].Name != "chart.png" {
		t.Fatalf("file name = %q", msg.Files[0].Name)
	}
	got, err := io.ReadAll(msg.Files[0].Reader)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("file content = %q", got)
	}
	if runes := []rune(msg.Content); len(runes) != 1901 || runes[len(runes)-1] != '…' {
		t.Fatalf("caption clipped to %d runes, want 1901 ending in an ellipsis", len(runes))
	}

	empty := buildDiscordMediaMessage(OutboundMedia{Filename: "a.txt", MIMEType: "text/plain"})
	if empty.Content != "" {
		t.Fatalf("empty caption produced content %q", empty.Content)
	}
	if len(empty.Files) != 1 || empty.Files[0].Name != "a.txt" {
		t.Fatalf("empty-caption files = %+v", empty.Files)
	}
}

func TestDiscordSendMediaNotStarted(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "")
	err := a.SendMedia(context.Background(), Target{ChatID: "123"}, OutboundMedia{
		Filename: "chart.png", MIMEType: "image/png", Data: []byte("x"), Kind: MediaKindImage,
	})
	if err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("err = %v, want not started", err)
	}
}

func TestDiscordMaxMediaBytes(t *testing.T) {
	a := NewDiscordAdapter(config.DiscordConfig{}, "")
	if got := a.MaxMediaBytes(MediaKindImage); got != discordMaxMediaBytes {
		t.Fatalf("image limit = %d", got)
	}
	if got := a.MaxMediaBytes(MediaKindFile); got != discordMaxMediaBytes {
		t.Fatalf("file limit = %d", got)
	}
}

func TestBuildWhatsAppMediaMessageImage(t *testing.T) {
	up := whatsmeow.UploadResponse{
		URL:           "https://mmg.whatsapp.net/files/x",
		DirectPath:    "/v/t62.7118-24/x",
		MediaKey:      []byte{1, 2, 3},
		FileSHA256:    []byte{4, 5},
		FileEncSHA256: []byte{6, 7},
		FileLength:    42,
	}
	img := buildWhatsAppMediaMessage(OutboundMedia{
		Filename: "chart.png", MIMEType: "image/png", Caption: "daily", Kind: MediaKindImage,
	}, up).GetImageMessage()
	if img == nil {
		t.Fatal("no image message")
	}
	if img.GetURL() != up.URL || img.GetDirectPath() != up.DirectPath || img.GetMimetype() != "image/png" {
		t.Fatalf("image = %+v", img)
	}
	if img.GetFileLength() != 42 || img.GetCaption() != "daily" {
		t.Fatalf("image length/caption = %d/%q", img.GetFileLength(), img.GetCaption())
	}
	if !bytes.Equal(img.GetMediaKey(), up.MediaKey) ||
		!bytes.Equal(img.GetFileSHA256(), up.FileSHA256) ||
		!bytes.Equal(img.GetFileEncSHA256(), up.FileEncSHA256) {
		t.Fatal("image media fields do not match the upload response")
	}

	noCaption := buildWhatsAppMediaMessage(OutboundMedia{Kind: MediaKindImage, MIMEType: "image/png"}, up).GetImageMessage()
	if noCaption == nil || noCaption.Caption != nil {
		t.Fatalf("empty caption = %v, want a nil pointer", noCaption.GetCaption())
	}
}

func TestBuildWhatsAppMediaMessageDocument(t *testing.T) {
	up := whatsmeow.UploadResponse{
		URL:           "https://mmg.whatsapp.net/files/y",
		DirectPath:    "/v/t62.7118-24/y",
		MediaKey:      []byte{8},
		FileSHA256:    []byte{9},
		FileEncSHA256: []byte{10},
		FileLength:    7,
	}
	doc := buildWhatsAppMediaMessage(OutboundMedia{
		Filename: "report.csv", MIMEType: "text/csv", Caption: "numbers", Kind: MediaKindFile,
	}, up).GetDocumentMessage()
	if doc == nil {
		t.Fatal("no document message")
	}
	if doc.GetFileName() != "report.csv" || doc.GetTitle() != "report.csv" ||
		doc.GetMimetype() != "text/csv" || doc.GetCaption() != "numbers" {
		t.Fatalf("document = %+v", doc)
	}
	if doc.GetURL() != up.URL || doc.GetDirectPath() != up.DirectPath || doc.GetFileLength() != 7 {
		t.Fatalf("document upload fields mismatch: %+v", doc)
	}

	noCaption := buildWhatsAppMediaMessage(OutboundMedia{Kind: MediaKindFile, Filename: "a.bin"}, up).GetDocumentMessage()
	if noCaption == nil || noCaption.Caption != nil {
		t.Fatalf("empty caption = %v, want a nil pointer", noCaption.GetCaption())
	}
}

func TestWhatsAppSendMediaNotStarted(t *testing.T) {
	a := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	err := a.SendMedia(context.Background(), Target{ChatID: "123@s.whatsapp.net"}, OutboundMedia{
		Kind: MediaKindFile, Filename: "a.txt", MIMEType: "text/plain", Data: []byte("hi"),
	})
	if err == nil || !strings.Contains(err.Error(), "not started") {
		t.Fatalf("err = %v, want not started", err)
	}
}

func TestWhatsAppMaxMediaBytes(t *testing.T) {
	a := NewWhatsAppAdapter(config.WhatsAppConfig{}, "")
	if got := a.MaxMediaBytes(MediaKindImage); got != maxWhatsAppImageBytes {
		t.Fatalf("image limit = %d, want %d", got, maxWhatsAppImageBytes)
	}
	if got := a.MaxMediaBytes(MediaKindFile); got != maxWhatsAppFileBytes {
		t.Fatalf("file limit = %d, want %d", got, maxWhatsAppFileBytes)
	}
}
