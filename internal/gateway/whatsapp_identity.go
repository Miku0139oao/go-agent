package gateway

import (
	"context"
	"strings"

	"go.mau.fi/whatsmeow/types"
)

// lidAliasStore is the subset of whatsmeow's LID mapping store the adapter
// consults. SenderAlt and RecipientAlt are stanza claims: a claim only becomes
// an authorization or routing candidate after the store confirms the mapping,
// so a forged alt can never widen the allowlist.
type lidAliasStore interface {
	GetPNForLID(ctx context.Context, lid types.JID) (types.JID, error)
	GetLIDForPN(ctx context.Context, pn types.JID) (types.JID, error)
}

// normalizeWhatsAppJID parses one JID-shaped input the way the allowlist and
// route tables treat it: surrounding whitespace trimmed, a leading '+'
// dropped, any ":<device>" suffix removed, the server lowercased. An input
// with no server is accepted only when it is a bare number and then gets the
// s.whatsapp.net server. ok is false when the input is not a usable JID.
func normalizeWhatsAppJID(raw string) (jid types.JID, ok bool) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "+")
	if raw == "" {
		return types.JID{}, false
	}
	at := strings.LastIndexByte(raw, '@')
	if at < 0 {
		if !numericUser(raw) {
			return types.JID{}, false
		}
		return types.NewJID(raw, types.DefaultUserServer), true
	}
	user, server := raw[:at], raw[at+1:]
	if i := strings.IndexByte(user, ':'); i >= 0 {
		user = user[:i]
	}
	user = strings.TrimPrefix(user, "+")
	server = strings.ToLower(strings.TrimSpace(server))
	if user == "" || server == "" {
		return types.JID{}, false
	}
	if strings.ContainsAny(user, " \t\r\n") || strings.ContainsAny(server, " \t\r\n") {
		return types.JID{}, false
	}
	return types.NewJID(user, server), true
}

// numericUser reports whether s is a non-empty bare number.
func numericUser(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// sameJID reports whether a and b address the same account: same user and
// server, ignoring device suffixes and server case.
func sameJID(a, b types.JID) bool {
	a, b = a.ToNonAD(), b.ToNonAD()
	if a.User == "" || b.User == "" {
		return false
	}
	return a.User == b.User && strings.EqualFold(a.Server, b.Server)
}

// isPhoneJID reports whether j is addressed in the phone-number (PN)
// namespace. LID numbers live in their own namespace and must never be
// compared with phone numbers.
func isPhoneJID(j types.JID) bool {
	return j.User != "" && j.Server == types.DefaultUserServer
}

// isBlockedServer reports whether server belongs to a namespace the adapter
// never reacts to: status broadcasts and newsletters.
func isBlockedServer(server string) bool {
	return server == types.BroadcastServer || server == types.NewsletterServer
}

// verifiedAlt returns alt normalized when the LID store records it as sender's
// alternative address, and the zero JID otherwise. Only a LID↔PN pair can be
// confirmed; an alt in the same namespace as the sender or an unverifiable
// claim is ignored.
//
// Trust model: this lookup is NOT an independent oracle. whatsmeow persists a
// stanza's own sender_pn/participant_pn claim into the same LID store before
// dispatching the message (message.go StoreLIDPNMapping runs before
// decryptMessages), so at handler time a well-formed claim reads back as its
// own "confirmation". Treating the alt as trusted therefore rests on WhatsApp
// setting those stanza attributes server-side, not on this check; the check
// only discards alts that contradict the current store state or are malformed.
func (a *WhatsAppAdapter) verifiedAlt(ctx context.Context, sender, alt types.JID) types.JID {
	sender, alt = sender.ToNonAD(), alt.ToNonAD()
	if alt.User == "" || sameJID(sender, alt) {
		return types.JID{}
	}
	store := a.lidStoreNow()
	if store == nil {
		return types.JID{}
	}
	switch {
	case sender.Server == types.HiddenUserServer && alt.Server == types.DefaultUserServer:
		if pn, err := store.GetPNForLID(ctx, sender); err == nil && sameJID(pn, alt) {
			return alt
		}
	case sender.Server == types.DefaultUserServer && alt.Server == types.HiddenUserServer:
		if lid, err := store.GetLIDForPN(ctx, sender); err == nil && sameJID(lid, alt) {
			return alt
		}
	}
	return types.JID{}
}

// lidStoreNow returns the LID mapping store, or nil before Start.
func (a *WhatsAppAdapter) lidStoreNow() lidAliasStore {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lidAliases != nil {
		return a.lidAliases
	}
	if a.client == nil || a.client.Store == nil {
		return nil
	}
	return a.client.Store.LIDs
}

// routeCandidates builds the routing candidate list for one chat or sender:
// the actual JID first, then aliases only when the LID store (or a verified
// alt) proves them. Group, broadcast and newsletter JIDs are never expanded.
func (a *WhatsAppAdapter) routeCandidates(ctx context.Context, base, verifiedAlias types.JID) []string {
	base = base.ToNonAD()
	if base.User == "" {
		return nil
	}
	out := []string{base.String()}
	if base.Server == types.DefaultUserServer || base.Server == types.HiddenUserServer {
		if store := a.lidStoreNow(); store != nil {
			switch base.Server {
			case types.DefaultUserServer:
				if lid, err := store.GetLIDForPN(ctx, base); err == nil && lid.User != "" {
					out = appendUniqueJID(out, lid)
				}
			case types.HiddenUserServer:
				if pn, err := store.GetPNForLID(ctx, base); err == nil && pn.User != "" {
					out = appendUniqueJID(out, pn)
				}
			}
		}
	}
	if verifiedAlias.User != "" {
		out = appendUniqueJID(out, verifiedAlias)
	}
	return out
}

// appendUniqueJID appends jid's canonical string when it is not listed yet.
func appendUniqueJID(list []string, jid types.JID) []string {
	s := jid.ToNonAD().String()
	for _, existing := range list {
		if existing == s {
			return list
		}
	}
	return append(list, s)
}
