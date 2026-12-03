package gateway

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

// TestConsumeWhatsAppQRPaired pins the success path: codes print, "success"
// waits for events.Connected, and the round ends as paired (no retry).
func TestConsumeWhatsAppQRPaired(t *testing.T) {
	ch := make(chan whatsmeow.QRChannelItem, 2)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "first-code", Timeout: 60 * time.Second}
	ch <- whatsmeow.QRChannelItem{Event: "success"}
	connected := make(chan struct{}, 1)
	connected <- struct{}{}
	var out bytes.Buffer

	result, err := consumeWhatsAppQR(context.Background(), ch, nil, connected, &out)
	if err != nil {
		t.Fatalf("consumeWhatsAppQR: %v", err)
	}
	if result != qrRoundPaired {
		t.Fatalf("result = %v, want paired", result)
	}
	if !strings.Contains(out.String(), "Code expires in 1m0s") {
		t.Fatalf("missing expiry line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "come online") {
		t.Fatalf("missing the come-online wait notice:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "pairing complete") {
		t.Fatalf("missing completion notice:\n%s", out.String())
	}
}

// TestConsumeWhatsAppQRConnectedTimeout pins the guarded wait: a pairing that
// never comes online ends with a terminal error instead of a half-linked
// device that the server logs out later.
func TestConsumeWhatsAppQRConnectedTimeout(t *testing.T) {
	saved := whatsappConnectedWait
	whatsappConnectedWait = 20 * time.Millisecond
	defer func() { whatsappConnectedWait = saved }()

	ch := make(chan whatsmeow.QRChannelItem, 1)
	ch <- whatsmeow.QRChannelItem{Event: "success"}
	result, err := consumeWhatsAppQR(context.Background(), ch, nil, make(chan struct{}), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "did not come online") {
		t.Fatalf("result=%v err=%v, want the come-online timeout error", result, err)
	}
}

// TestConsumeWhatsAppQRRetries pins the UX fix: an expired batch (closed
// channel or a timeout event) asks for a fresh round instead of ending the
// login with an error.
func TestConsumeWhatsAppQRRetries(t *testing.T) {
	t.Run("channel closed", func(t *testing.T) {
		ch := make(chan whatsmeow.QRChannelItem, 1)
		ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: "only-code", Timeout: 20 * time.Second}
		close(ch)
		var out bytes.Buffer
		result, err := consumeWhatsAppQR(context.Background(), ch, nil, nil, &out)
		if err != nil || result != qrRoundRetry {
			t.Fatalf("result=%v err=%v, want retry with no error", result, err)
		}
	})
	t.Run("timeout event", func(t *testing.T) {
		ch := make(chan whatsmeow.QRChannelItem, 1)
		ch <- whatsmeow.QRChannelTimeout
		close(ch)
		result, err := consumeWhatsAppQR(context.Background(), ch, nil, nil, &bytes.Buffer{})
		if err != nil || result != qrRoundRetry {
			t.Fatalf("result=%v err=%v, want retry with no error", result, err)
		}
	})
	t.Run("unexpected state retries for the paired check", func(t *testing.T) {
		ch := make(chan whatsmeow.QRChannelItem, 1)
		ch <- whatsmeow.QRChannelErrUnexpectedEvent
		close(ch)
		result, err := consumeWhatsAppQR(context.Background(), ch, nil, nil, &bytes.Buffer{})
		if err != nil || result != qrRoundRetry {
			t.Fatalf("result=%v err=%v, want retry with no error", result, err)
		}
	})
	t.Run("passkey events keep waiting", func(t *testing.T) {
		ch := make(chan whatsmeow.QRChannelItem, 2)
		ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventPasskeyRequest}
		ch <- whatsmeow.QRChannelItem{Event: "success"}
		connected := make(chan struct{}, 1)
		connected <- struct{}{}
		result, err := consumeWhatsAppQR(context.Background(), ch, nil, connected, &bytes.Buffer{})
		if err != nil || result != qrRoundPaired {
			t.Fatalf("result=%v err=%v, want paired", result, err)
		}
	})
}

// TestConsumeWhatsAppQRTerminalErrors pins the cases that must stop the login:
// outdated client, pairing errors, a phone without multi-device, and
// cancellation.
func TestConsumeWhatsAppQRTerminalErrors(t *testing.T) {
	cases := []struct {
		name  string
		items []whatsmeow.QRChannelItem
		want  string
	}{
		{"client outdated item", []whatsmeow.QRChannelItem{whatsmeow.QRChannelClientOutdated}, "405"},
		{"pairing error", []whatsmeow.QRChannelItem{{Event: whatsmeow.QRChannelEventError, Error: errors.New("boom")}}, "boom"},
		{"scanned without multidevice", []whatsmeow.QRChannelItem{whatsmeow.QRChannelScannedWithoutMultidevice}, "linked devices"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan whatsmeow.QRChannelItem, len(tc.items))
			for _, item := range tc.items {
				ch <- item
			}
			close(ch)
			_, err := consumeWhatsAppQR(context.Background(), ch, nil, nil, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	t.Run("outdated event channel", func(t *testing.T) {
		outdated := make(chan struct{}, 1)
		outdated <- struct{}{}
		_, err := consumeWhatsAppQR(context.Background(), make(chan whatsmeow.QRChannelItem), outdated, nil, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "405") {
			t.Fatalf("err = %v, want the 405 hint", err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := consumeWhatsAppQR(ctx, make(chan whatsmeow.QRChannelItem), nil, nil, &bytes.Buffer{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}
