package mcpserve

import (
	"crypto/rand"
	"encoding/hex"
	"math"
	"regexp"
	"sync"
	"time"
)

// guestIDPattern bounds the header-supplied visitor id and the
// server-minted conversation id. Restricting the charset keeps the
// external_chat_id composite key ("<client>|<guest>|<conversation>")
// unambiguous and logs safe.
var guestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// clientNamePattern bounds the config client names, which appear in the
// session key and the quota table.
var clientNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidGuestID reports whether an X-Guest-Id header value is acceptable.
func ValidGuestID(id string) bool { return guestIDPattern.MatchString(id) }

func validConversationID(id string) bool { return guestIDPattern.MatchString(id) }

// newConversationID mints an opaque conversation id.
func newConversationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand cannot fail on supported platforms; fall back to a
		// time-derived id rather than failing the request.
		return "conv_" + hex.EncodeToString([]byte(time.Now().UTC().Format("20060102150405.000000000")))
	}
	return "conv_" + hex.EncodeToString(b[:])
}

// defaultMaxRateEntries is the most identities the in-memory burst guard
// tracks. Reaching it means the visitor ids are being spoofed in bulk; the
// guard then fails closed until the next minute instead of growing without
// bound.
const defaultMaxRateEntries = 65536

// rateLimiter is a per-guest fixed-window minute counter. It is in memory
// only: a restart forgets windows, which is acceptable for a burst guard
// because the authoritative day quota is persisted.
type rateLimiter struct {
	mu     sync.Mutex
	window map[Identity]*minuteWindow
	// maxEntries caps the map size; 0 means defaultMaxRateEntries. Tests set
	// it directly.
	maxEntries int
	// lastSweep is the minute of the last stale-window sweep; sweeping runs
	// at most once per minute.
	lastSweep time.Time
}

type minuteWindow struct {
	start time.Time // truncated to the minute
	count int
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{window: make(map[Identity]*minuteWindow)}
}

// allow records one request for id and reports whether it is within
// perMinute. perMinute < 0 disables the limit. The second return value is the
// number of seconds until the window resets (0 when allowed).
func (r *rateLimiter) allow(id Identity, now time.Time, perMinute int) (bool, int) {
	if perMinute < 0 {
		return true, 0
	}
	start := now.Truncate(time.Minute)
	retry := func() int {
		s := int(math.Ceil(start.Add(time.Minute).Sub(now).Seconds()))
		if s < 1 {
			s = 1
		}
		return s
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.window[id]
	if w == nil {
		if !r.makeRoomLocked(start) {
			return false, retry()
		}
		w = &minuteWindow{start: start}
		r.window[id] = w
	} else if !w.start.Equal(start) {
		*w = minuteWindow{start: start}
	}
	if w.count >= perMinute {
		return false, retry()
	}
	w.count++
	return true, 0
}

// makeRoomLocked reports whether one more identity fits, sweeping windows
// from earlier minutes at most once per minute and failing closed at the hard
// cap. Caller holds r.mu.
func (r *rateLimiter) makeRoomLocked(current time.Time) bool {
	max := r.maxEntries
	if max <= 0 {
		max = defaultMaxRateEntries
	}
	if len(r.window) < max {
		return true
	}
	if r.lastSweep.Equal(current) {
		return false
	}
	r.sweepLocked(current)
	r.lastSweep = current
	return len(r.window) < max
}

// sweepLocked drops windows from earlier minutes so spoofed guest ids cannot
// grow the map without bound. Caller holds r.mu.
func (r *rateLimiter) sweepLocked(current time.Time) {
	for id, w := range r.window {
		if !w.start.Equal(current) {
			delete(r.window, id)
		}
	}
}

// concurrencyLimiter caps in-flight turns per guest and globally, and fails
// fast instead of queueing: a busy guest is told to retry rather than
// occupying a connection for an unbounded time.
type concurrencyLimiter struct {
	mu        sync.Mutex
	perGuest  int
	globalCap int
	guest     map[Identity]int
	global    int
}

func newConcurrencyLimiter(perGuest, global int) *concurrencyLimiter {
	return &concurrencyLimiter{perGuest: perGuest, globalCap: global, guest: make(map[Identity]int)}
}

// acquire reserves a slot for id using the limiter's default per-visitor cap.
func (c *concurrencyLimiter) acquire(id Identity) bool {
	return c.acquireLimit(id, c.perGuest)
}

// acquireLimit reserves a slot for id using an explicit per-visitor cap
// (e.g. the larger Pro cap). A non-positive cap is treated as unlimited
// (SettingsFrom maps zero to the default before this is constructed).
func (c *concurrencyLimiter) acquireLimit(id Identity, perGuest int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if perGuest > 0 && c.guest[id] >= perGuest {
		return false
	}
	if c.globalCap > 0 && c.global >= c.globalCap {
		return false
	}
	c.guest[id]++
	c.global++
	return true
}

func (c *concurrencyLimiter) release(id Identity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.guest[id] > 1 {
		c.guest[id]--
	} else {
		delete(c.guest, id)
	}
	if c.global > 0 {
		c.global--
	}
}

// conversationGate serializes turns that act on the same conversation. With a
// per-visitor concurrency cap above 1 (Pro members) two turns on one
// conversation would otherwise interleave their rows in the shared session
// history, and a failed turn's rollback (cleanupFailedTurn) could delete a
// sibling turn's messages or session. Keys are opaque strings ("<client>|
// <guest>|<conversation>", plus the "<client>|<guest>|" prefix used while a
// member's default-conversation lookup runs). Acquisition never blocks: a
// contender fails fast with busy, matching the concurrency limiter.
type conversationGate struct {
	mu     sync.Mutex
	active map[string]struct{}
}

func newConversationGate() *conversationGate {
	return &conversationGate{active: make(map[string]struct{})}
}

// tryAcquire reserves every key atomically: it reports false without
// reserving anything when any key is already held.
func (g *conversationGate) tryAcquire(keys ...string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		if _, busy := g.active[k]; busy {
			return false
		}
	}
	for _, k := range keys {
		g.active[k] = struct{}{}
	}
	return true
}

// release frees every key reserved by a successful tryAcquire.
func (g *conversationGate) release(keys ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		delete(g.active, k)
	}
}
