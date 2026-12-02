package gateway

import (
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// TestNormalizeWhatsAppJID pins §3.2's normalization rules.
func TestNormalizeWhatsAppJID(t *testing.T) {
	cases := []struct {
		in     string
		user   string
		server string
		ok     bool
	}{
		{"123@s.whatsapp.net", "123", "s.whatsapp.net", true},
		{" +123@s.whatsapp.net ", "123", "s.whatsapp.net", true},
		{"123:7@s.whatsapp.net", "123", "s.whatsapp.net", true},
		{"123@S.WHATSAPP.NET", "123", "s.whatsapp.net", true},
		{"229123456789012@lid", "229123456789012", "lid", true},
		{"120363000000000000@g.us", "120363000000000000", "g.us", true},
		{"status@broadcast", "status", "broadcast", true},
		{"123", "123", "s.whatsapp.net", true},
		{"+123", "123", "s.whatsapp.net", true},
		{"", "", "", false},
		{"not-a-jid", "", "", false},
		{"@s.whatsapp.net", "", "", false},
		{"123@", "", "", false},
	}
	for _, tc := range cases {
		jid, ok := normalizeWhatsAppJID(tc.in)
		if ok != tc.ok {
			t.Fatalf("normalizeWhatsAppJID(%q) ok = %v, want %v", tc.in, ok, tc.ok)
		}
		if !ok {
			continue
		}
		if jid.User != tc.user || jid.Server != tc.server {
			t.Fatalf("normalizeWhatsAppJID(%q) = %s, want %s@%s", tc.in, jid, tc.user, tc.server)
		}
	}
}

func TestSameJIDIgnoresDeviceAndCase(t *testing.T) {
	a := types.NewJID("123", types.DefaultUserServer)
	withDevice, err := types.ParseJID("123:7@s.whatsapp.net")
	if err != nil {
		t.Fatalf("ParseJID: %v", err)
	}
	if !sameJID(a, withDevice) {
		t.Fatal("device suffix should not affect sameJID")
	}
	if sameJID(a, types.NewJID("123", types.HiddenUserServer)) {
		t.Fatal("same digits in another namespace must not be the same JID")
	}
	if sameJID(a, types.JID{}) {
		t.Fatal("zero JID must not equal a real one")
	}
}

func TestVerifiedAltRequiresStoreConfirmation(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{})
	a.lidAliases = lidStoreForPair()
	ctx := t.Context()

	if got := a.verifiedAlt(ctx, lidPair.lid, lidPair.pn); got != lidPair.pn {
		t.Fatalf("verifiedAlt(LID, PN) = %s, want %s", got, lidPair.pn)
	}
	if got := a.verifiedAlt(ctx, lidPair.pn, lidPair.lid); got != lidPair.lid {
		t.Fatalf("verifiedAlt(PN, LID) = %s, want %s", got, lidPair.lid)
	}
	impostor := types.NewJID("15550001111", types.DefaultUserServer)
	if got := a.verifiedAlt(ctx, lidPair.lid, impostor); got.User != "" {
		t.Fatalf("verifiedAlt accepted a forged alt: %s", got)
	}
	// Same-namespace alts are never "verified" aliases.
	if got := a.verifiedAlt(ctx, lidPair.pn, lidPair.pn); got.User != "" {
		t.Fatalf("verifiedAlt returned the same JID: %s", got)
	}
	// No store, no verification.
	bare, _ := whatsAppFixture(config.WhatsAppConfig{})
	if got := bare.verifiedAlt(ctx, lidPair.lid, lidPair.pn); got.User != "" {
		t.Fatalf("verifiedAlt without a store accepted a claim: %s", got)
	}
}

func TestRouteCandidatesExpandOnlyPNAndLID(t *testing.T) {
	a, _ := whatsAppFixture(config.WhatsAppConfig{})
	a.lidAliases = lidStoreForPair()
	ctx := t.Context()

	chats := a.routeCandidates(ctx, lidPair.lid, types.JID{})
	if len(chats) != 2 || chats[0] != lidPair.lid.String() || chats[1] != lidPair.pn.String() {
		t.Fatalf("LID candidates = %v, want [%s %s]", chats, lidPair.lid, lidPair.pn)
	}
	users := a.routeCandidates(ctx, lidPair.pn, types.JID{})
	if len(users) != 2 || users[0] != lidPair.pn.String() || users[1] != lidPair.lid.String() {
		t.Fatalf("PN candidates = %v, want [%s %s]", users, lidPair.pn, lidPair.lid)
	}
	group := types.NewJID("120363000000000000", types.GroupServer)
	if got := a.routeCandidates(ctx, group, types.JID{}); len(got) != 1 || got[0] != group.String() {
		t.Fatalf("group candidates = %v, want just the group JID", got)
	}
	if got := a.routeCandidates(ctx, types.JID{}, types.JID{}); got != nil {
		t.Fatalf("zero JID candidates = %v, want nil", got)
	}
}
