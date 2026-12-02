package gateway

import (
	"testing"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// routeTableFixture builds a table exercising every namespace rule.
func routeTableFixture(onUnmatched string) *ProfileRouteTable {
	enabled := true
	disabled := false
	return NewProfileRouteTable([]config.ProfileRoute{
		{Name: "owner-user", Platform: "whatsapp", Profile: "owner", UserID: "886912345678@s.whatsapp.net"},
		{Name: "owner-chat", Platform: "whatsapp", Profile: "owner-chat", ChatID: "886900000000"},
		{Name: "lid-chat", Platform: "whatsapp", Profile: "guest", ChatID: "19048263893154@lid"},
		{Name: "group", Platform: "whatsapp", Profile: "group-profile", ChatID: "120363000000000000@g.us"},
		{Name: "status", Platform: "whatsapp", Profile: "status-profile", ChatID: "status@broadcast"},
		{Name: "news", Platform: "whatsapp", Profile: "news-profile", ChatID: "123@newsletter"},
		{Name: "discord-channel", Platform: "discord", Profile: "guest", ChatID: "858610110002888724"},
		{Name: "discord-user", Platform: "discord", Profile: "guest-user", UserID: "42"},
		{Name: "disabled", Platform: "discord", Profile: "off", ChatID: "1", Enabled: &disabled},
		{Name: "enabled-flag", Platform: "discord", Profile: "on", ChatID: "7", Enabled: &enabled},
	}, onUnmatched)
}

// TestProfileRouteTableWhatsAppNamespaces pins §3.2/§3.4 on the matcher:
// PN routes match phone candidates only, @lid routes LID candidates only,
// group/broadcast/newsletter routes match exactly, any candidate may match,
// and a user route outranks a chat route.
func TestProfileRouteTableWhatsAppNamespaces(t *testing.T) {
	table := routeTableFixture("")
	cases := []struct {
		name        string
		id          RouteIdentity
		want        string
		wantOK      bool
		wantOkFalse bool
	}{
		{
			name: "user route wins over chat route",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"886912345678@s.whatsapp.net"}, UserIDs: []string{"886912345678@s.whatsapp.net"}},
			want: "owner", wantOK: true,
		},
		{
			name: "bare digits match the phone route",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"886900000000@s.whatsapp.net"}, UserIDs: []string{"111222333444@s.whatsapp.net"}},
			want: "owner-chat", wantOK: true,
		},
		{
			name: "bare digits never match LID digits",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"886900000000@lid"}, UserIDs: []string{"886912345678@lid"}},
			wantOkFalse: true,
		},
		{
			name: "lid route matches the lid candidate",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"191111111111@lid", "19048263893154@lid"}, UserIDs: []string{"191111111111@lid"}},
			want: "guest", wantOK: true,
		},
		{
			name: "group JID matches exactly",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"120363000000000000@g.us"}, UserIDs: []string{"111222333444@s.whatsapp.net"}},
			want: "group-profile", wantOK: true,
		},
		{
			name: "routed sender outranks the group route",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"120363000000000000@g.us"}, UserIDs: []string{"886912345678@s.whatsapp.net"}},
			want: "owner", wantOK: true,
		},
		{
			name: "broadcast chat matches only its exact route",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"status@broadcast"}, UserIDs: []string{"886900000000@s.whatsapp.net"}},
			want: "status-profile", wantOK: true,
		},
		{
			name: "newsletter matches exactly",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"123@newsletter"}, UserIDs: []string{"886900000000@s.whatsapp.net"}},
			want: "news-profile", wantOK: true,
		},
		{
			name: "other LID is unmatched",
			id: RouteIdentity{Platform: "whatsapp",
				ChatIDs: []string{"191111111111@lid"}, UserIDs: []string{"191111111111@lid"}},
			wantOkFalse: true,
		},
		{
			name: "platform is case-insensitive",
			id: RouteIdentity{Platform: "WhatsApp",
				ChatIDs: []string{"886900000000@s.whatsapp.net"}},
			want: "owner-chat", wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := table.Match(tc.id)
			if tc.wantOkFalse {
				if ok {
					t.Fatalf("matched %q, want no match", got)
				}
				return
			}
			if !ok || got != tc.want {
				t.Fatalf("Match = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

// TestProfileRouteTableDiscord pins exact-ID matching and the enabled flag.
func TestProfileRouteTableDiscord(t *testing.T) {
	table := routeTableFixture("")
	if got, ok := table.Match(RouteIdentity{Platform: "discord", ChatIDs: []string{"858610110002888724"}}); !ok || got != "guest" {
		t.Fatalf("channel match = %q, %v", got, ok)
	}
	if got, ok := table.Match(RouteIdentity{Platform: "discord", UserIDs: []string{"42"}}); !ok || got != "guest-user" {
		t.Fatalf("user match = %q, %v", got, ok)
	}
	if got, ok := table.Match(RouteIdentity{Platform: "discord", ChatIDs: []string{"1"}}); ok {
		t.Fatalf("disabled route matched %q", got)
	}
	if got, ok := table.Match(RouteIdentity{Platform: "discord", ChatIDs: []string{"7"}}); !ok || got != "on" {
		t.Fatalf("explicitly enabled route = %q, %v", got, ok)
	}
	if _, ok := table.Match(RouteIdentity{Platform: "discord", ChatIDs: []string{"007"}}); ok {
		t.Fatal("Discord IDs must match exactly")
	}
}

// TestProfileRouteTableOrderAndPolicy pins declaration-order tie-breaking and
// the unmatched policy defaults.
func TestProfileRouteTableOrderAndPolicy(t *testing.T) {
	first := NewProfileRouteTable([]config.ProfileRoute{
		{Name: "first", Platform: "discord", Profile: "one", UserID: "42"},
		{Name: "second", Platform: "discord", Profile: "two", UserID: "42"},
	}, "")
	if got, ok := first.Match(RouteIdentity{Platform: "discord", UserIDs: []string{"42"}}); !ok || got != "one" {
		t.Fatalf("tie-break = %q, %v; want the first declared route", got, ok)
	}
	if got := first.OnUnmatched(); got != config.OnUnmatchedDeny {
		t.Fatalf("default on_unmatched = %q", got)
	}
	if got := routeTableFixture("primary").OnUnmatched(); got != config.OnUnmatchedPrimary {
		t.Fatalf("on_unmatched = %q", got)
	}
	if !first.HasEnabled() {
		t.Fatal("HasEnabled = false with enabled routes")
	}
	empty := NewProfileRouteTable(nil, "")
	if empty.HasEnabled() {
		t.Fatal("empty table reports enabled routes")
	}
	if _, ok := empty.Match(RouteIdentity{Platform: "discord", ChatIDs: []string{"1"}}); ok {
		t.Fatal("empty table matched")
	}
	var nilTable *ProfileRouteTable
	if _, ok := nilTable.Match(RouteIdentity{Platform: "discord"}); ok {
		t.Fatal("nil table matched")
	}
}

// TestRouteIdentityFromMessage pins the fallback rules: adapter candidates win,
// Target fills an empty list, and empty entries are dropped.
func TestRouteIdentityFromMessage(t *testing.T) {
	msg := IncomingMessage{
		Target:       Target{Platform: "discord", ChatID: "chan-1", UserID: "user-1"},
		RouteChatIDs: []string{" chan-1 ", "", "chan-2"},
	}
	id := RouteIdentityFromMessage("discord", msg)
	if id.Platform != "discord" {
		t.Fatalf("platform = %q", id.Platform)
	}
	if len(id.ChatIDs) != 2 || id.ChatIDs[0] != "chan-1" || id.ChatIDs[1] != "chan-2" {
		t.Fatalf("chat candidates = %v", id.ChatIDs)
	}
	if len(id.UserIDs) != 1 || id.UserIDs[0] != "user-1" {
		t.Fatalf("user fallback = %v", id.UserIDs)
	}

	fallback := RouteIdentityFromMessage("", IncomingMessage{
		Target: Target{Platform: "whatsapp", ChatID: "886912345678@s.whatsapp.net", UserID: "886912345678@s.whatsapp.net"},
	})
	if fallback.Platform != "whatsapp" {
		t.Fatalf("platform fallback = %q", fallback.Platform)
	}
	if len(fallback.ChatIDs) != 1 || fallback.ChatIDs[0] != "886912345678@s.whatsapp.net" {
		t.Fatalf("chat fallback = %v", fallback.ChatIDs)
	}
	if len(fallback.UserIDs) != 1 || fallback.UserIDs[0] != "886912345678@s.whatsapp.net" {
		t.Fatalf("user fallback = %v", fallback.UserIDs)
	}
}
