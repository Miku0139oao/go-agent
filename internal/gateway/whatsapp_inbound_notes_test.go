package gateway

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// TestWhatsAppKindContentNonTextKinds pins the inbound rendering of message
// kinds that used to be dropped: video, document, location, contact, poll,
// video note and event become readable notes (a video's thumbnail would ride
// as an image, but there is no client in this test to download it).
func TestWhatsAppKindContentNonTextKinds(t *testing.T) {
	a := &WhatsAppAdapter{}
	ctx := context.Background()

	text, images := a.whatsAppKindContent(ctx, &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
		Caption:    proto.String("看這個"),
		Mimetype:   proto.String("video/mp4"),
		Seconds:    proto.Uint32(12),
		FileLength: proto.Uint64(2048),
	}})
	if !strings.Contains(text, "看這個") || !strings.Contains(text, "[video: video/mp4, 12s") || !strings.Contains(text, "not downloaded") {
		t.Fatalf("video note = %q", text)
	}
	if len(images) != 0 {
		t.Fatalf("video images without an inline thumbnail = %d", len(images))
	}
	// WhatsApp embeds a small JPEG preview in the message itself; that is the
	// thumbnail (whatsmeow's DownloadThumbnail only supports link previews).
	text, images = a.whatsAppKindContent(ctx, &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
		Mimetype:      proto.String("video/mp4"),
		JPEGThumbnail: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10},
	}})
	if len(images) != 1 || images[0].MIMEType != "image/jpeg" {
		t.Fatalf("video inline thumbnail = %+v", images)
	}

	text, _ = a.whatsAppKindContent(ctx, &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		Caption:    proto.String("月度報表"),
		FileName:   proto.String("report.csv"),
		Mimetype:   proto.String("text/csv"),
		FileLength: proto.Uint64(5),
	}})
	if !strings.Contains(text, "月度報表") || !strings.Contains(text, "[document: report.csv (text/csv, 5 B)]") {
		t.Fatalf("document note = %q", text)
	}

	text, _ = a.whatsAppKindContent(ctx, &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
		DegreesLatitude: proto.Float64(25.033), DegreesLongitude: proto.Float64(121.5654),
		Name: proto.String("台北車站"), Address: proto.String("100台北市中正區"),
	}})
	if !strings.Contains(text, "[location: 25.033000, 121.565400, 台北車站 — 100台北市中正區]") {
		t.Fatalf("location note = %q", text)
	}

	text, _ = a.whatsAppKindContent(ctx, &waE2E.Message{ContactMessage: &waE2E.ContactMessage{
		DisplayName: proto.String("SandyHo"),
		Vcard:       proto.String("BEGIN:VCARD\r\nFN:SandyHo\r\nTEL;type=CELL:+85253191668\r\nEND:VCARD"),
	}})
	if !strings.Contains(text, "[contact: SandyHo, +85253191668]") {
		t.Fatalf("contact note = %q", text)
	}

	// vCard 3.0 may group the phone property ("item1.TEL;type=CELL"); the
	// phone must still be extracted.
	text, _ = a.whatsAppKindContent(ctx, &waE2E.Message{ContactMessage: &waE2E.ContactMessage{
		DisplayName: proto.String("Grouped"),
		Vcard:       proto.String("BEGIN:VCARD\r\nFN:Grouped\r\nitem1.TEL;type=CELL:+85212345678\r\nEND:VCARD"),
	}})
	if !strings.Contains(text, "[contact: Grouped, +85212345678]") {
		t.Fatalf("grouped contact note = %q", text)
	}

	text, _ = a.whatsAppKindContent(ctx, &waE2E.Message{PollCreationMessage: &waE2E.PollCreationMessage{
		Name: proto.String("午餐吃什麼"),
		Options: []*waE2E.PollCreationMessage_Option{
			{OptionName: proto.String("麵")},
			{OptionName: proto.String("飯")},
		},
	}})
	if !strings.Contains(text, "[poll: 午餐吃什麼 — options: 麵 | 飯]") {
		t.Fatalf("poll note = %q", text)
	}
	// The later poll encodings (V4 wraps the poll in a future-proof envelope)
	// must render the same note.
	for name, msg := range map[string]*waE2E.Message{
		"v5": {PollCreationMessageV5: &waE2E.PollCreationMessage{
			Name:    proto.String("V5"),
			Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("a")}},
		}},
		"v6": {PollCreationMessageV6: &waE2E.PollCreationMessage{
			Name:    proto.String("V6"),
			Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("b")}},
		}},
		"v4": {PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			PollCreationMessageV3: &waE2E.PollCreationMessage{
				Name:    proto.String("V4"),
				Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("c")}},
			},
		}}},
	} {
		text, _ = a.whatsAppKindContent(ctx, msg)
		if !strings.HasPrefix(text, "[poll: "+strings.ToUpper(name)) {
			t.Fatalf("%s poll note = %q", name, text)
		}
	}

	// The V4 envelope has no ContextInfo accessor of its own; a reply whose
	// poll rides inside one must still surface its quoted context.
	v4 := &waE2E.Message{PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{
		PollCreationMessageV3: &waE2E.PollCreationMessage{
			Name:        proto.String("V4"),
			ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("Q1")},
		},
	}}}
	if info := whatsAppContextInfo(v4); info == nil || info.GetStanzaID() != "Q1" {
		t.Fatalf("V4 poll context = %+v, want the quoted stanza", info)
	}

	text, _ = a.whatsAppKindContent(ctx, &waE2E.Message{PtvMessage: &waE2E.VideoMessage{Caption: proto.String("嗨")}})
	if !strings.Contains(text, "嗨") || !strings.Contains(text, "[video note]") {
		t.Fatalf("ptv note = %q", text)
	}

	// Plain text kinds produce nothing here; they ride extractWhatsAppText.
	if text, images := a.whatsAppKindContent(ctx, &waE2E.Message{Conversation: proto.String("hi")}); text != "" || len(images) != 0 {
		t.Fatalf("plain text produced kind content %q / %d images", text, len(images))
	}
}

// TestWhatsAppTextDocument pins the text-document detection.
func TestWhatsAppTextDocument(t *testing.T) {
	cases := []struct {
		mime, name string
		want       bool
	}{
		{"text/plain", "a", true},
		{"application/json", "a", true},
		{"", "notes.md", true},
		{"application/octet-stream", "x.csv", true},
		{"application/pdf", "x.pdf", false},
		{"image/png", "x.png", false},
	}
	for _, tc := range cases {
		if got := whatsAppTextDocument(tc.mime, tc.name); got != tc.want {
			t.Fatalf("whatsAppTextDocument(%q, %q) = %v, want %v", tc.mime, tc.name, got, tc.want)
		}
	}
}

// TestWhatsAppInviteCode pins the invite-link parsing.
func TestWhatsAppInviteCode(t *testing.T) {
	good := map[string]string{
		"https://chat.whatsapp.com/AbCdEf123":      "AbCdEf123",
		"http://chat.whatsapp.com/AbCdEf123?foo=1": "AbCdEf123",
		"chat.whatsapp.com/AbCdEf123":              "AbCdEf123",
		"AbCdEf123":                                "AbCdEf123",
		// Schemes are case-insensitive, and a fragment is not part of the code.
		"HTTPS://chat.whatsapp.com/AbCdEf123":      "AbCdEf123",
		"https://chat.whatsapp.com/AbCdEf123#frag": "AbCdEf123",
	}
	for in, want := range good {
		got, err := whatsAppInviteCode(in)
		if err != nil || got != want {
			t.Fatalf("whatsAppInviteCode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"",
		"https://",
		"https://example.com/abc",
		"https://www.whatsapp.com/abc",
		// A bare host with no path carries no code; it must not be taken as one.
		"https://chat.whatsapp.com",
		"chat.whatsapp.com",
	} {
		if _, err := whatsAppInviteCode(bad); err == nil {
			t.Fatalf("whatsAppInviteCode(%q) succeeded, want an error", bad)
		}
	}
}

// fakeDocumentDownloader writes a canned payload into the file
// DownloadToFile is given.
type fakeDocumentDownloader struct {
	payload []byte
	err     error
	calls   int
}

func (f *fakeDocumentDownloader) DownloadToFile(ctx context.Context, msg whatsmeow.DownloadableMessage, file whatsmeow.File) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	_, err := file.Write(f.payload)
	return err
}

// TestWhatsAppDocumentTextBounds pins the document text reader's bounds: the
// sender-declared length is only a hint, the transfer is cut off mid-write
// once the payload outgrows the bound, the finished file's size is checked
// again, and the extracted text is rune-capped.
func TestWhatsAppDocumentTextBounds(t *testing.T) {
	ctx := context.Background()
	doc := func(length uint64) *waE2E.DocumentMessage {
		return &waE2E.DocumentMessage{
			FileName:   proto.String("notes.txt"),
			Mimetype:   proto.String("text/plain"),
			FileLength: proto.Uint64(length),
		}
	}

	// A small text document is downloaded through the temp file and carried.
	d := &fakeDocumentDownloader{payload: []byte("hello 文件")}
	a := &WhatsAppAdapter{documentDownload: d}
	if got := a.whatsAppDocumentText(ctx, doc(uint64(len(d.payload)))); !strings.Contains(got, "hello 文件") {
		t.Fatalf("document text = %q", got)
	}
	if d.calls != 1 {
		t.Fatalf("download calls = %d", d.calls)
	}

	// A sender-declared length over the bound is rejected before downloading.
	d = &fakeDocumentDownloader{payload: []byte("x")}
	a = &WhatsAppAdapter{documentDownload: d}
	if got := a.whatsAppDocumentText(ctx, doc(maxInboundDocumentTextBytes+1)); got != "" || d.calls != 0 {
		t.Fatalf("oversized declared length: text=%q calls=%d", got, d.calls)
	}

	// A payload that outgrows the bound despite a tiny declared length is cut
	// off by the bounded writer, not downloaded to completion.
	d = &fakeDocumentDownloader{payload: bytes.Repeat([]byte("a"), maxInboundDocumentTextBytes+2048)}
	a = &WhatsAppAdapter{documentDownload: d}
	if got := a.whatsAppDocumentText(ctx, doc(1)); got != "" {
		t.Fatalf("over-bound payload text = %q", got)
	}
	if d.calls != 1 {
		t.Fatalf("over-bound payload download calls = %d", d.calls)
	}

	// A payload just over the plaintext bound still fits the encrypted
	// envelope slack, so the finished-file size check is what rejects it.
	d = &fakeDocumentDownloader{payload: bytes.Repeat([]byte("b"), maxInboundDocumentTextBytes+1)}
	a = &WhatsAppAdapter{documentDownload: d}
	if got := a.whatsAppDocumentText(ctx, doc(1)); got != "" {
		t.Fatalf("slightly oversized payload text = %q", got)
	}

	// A document within the byte bound but over the rune cap is truncated.
	d = &fakeDocumentDownloader{payload: []byte(strings.Repeat("字", maxInboundDocumentTextRunes+10))}
	a = &WhatsAppAdapter{documentDownload: d}
	if got := a.whatsAppDocumentText(ctx, doc(1)); !strings.Contains(got, "truncated") || !strings.Contains(got, "--- end of document text ---") {
		t.Fatalf("truncated document text = %q", got)
	}

	// A download error yields no text (the metadata note still stands).
	d = &fakeDocumentDownloader{err: errors.New("network down")}
	a = &WhatsAppAdapter{documentDownload: d}
	if got := a.whatsAppDocumentText(ctx, doc(10)); got != "" {
		t.Fatalf("failed download text = %q", got)
	}
}
