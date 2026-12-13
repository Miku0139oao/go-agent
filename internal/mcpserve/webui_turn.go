package mcpserve

// Server-held turns for the browser chat (resumable SSE). A /api/ask turn
// normally lives and dies with its HTTP request; on a flaky network the
// client drops, r.Context() is canceled, and the generation is lost. The SSE
// ask path therefore detaches the turn from the request context and keeps it
// in a small registry: every event is numbered and logged, a disconnected
// client resumes with GET /api/ask/{turnId}/stream?after=<seq> (or the
// Last-Event-ID header), and a running turn can be canceled explicitly with
// POST /api/ask/{turnId}/cancel. Non-SSE callers keep the old synchronous
// behavior, and clients that never resume simply receive the stream as before
// (the added `id:` lines are ignored by ordinary SSE parsers).
//
// Locking: t.mu guards the log (seq/events/text) and the live-writer handoff,
// but never a network write — a stalled client's socket can block a write for
// up to webSSEWriteTimeout, and the registry must stay responsive for other
// visitors meanwhile. done/expiresAt are atomics so registry scans never take
// a turn's mutex at all.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Tunables; vars so tests can shrink them.
var (
	// webTurnLogBytes bounds one turn's replay log. Past it the accumulated
	// reply text is folded into a single snapshot event so a long answer
	// cannot make the log grow without bound.
	webTurnLogBytes = 256 << 10
	// webTurnTTL keeps a finished turn resumable this long before it can be
	// swept.
	webTurnTTL = 10 * time.Minute
	// webTurnMax bounds the registry. Running turns are already bounded by
	// the concurrency limits; finished ones accumulate until their TTL sweep.
	webTurnMax = 4096
)

// webTurnEvent is one numbered SSE event in a turn's replay log.
type webTurnEvent struct {
	seq  int64
	name string
	data []byte
}

// webTurn is one server-held chat turn. The attached writer receives each
// event in seq order; a resumed stream replays the log and then takes over.
type webTurn struct {
	id     string
	owner  string
	cancel context.CancelFunc
	// canceled records an explicit cancel from POST /api/ask/{id}/cancel, so
	// the turn's terminal error can say "canceled" instead of the generic
	// request-canceled message.
	canceled atomic.Bool
	// finished closes once the terminal event has been written to the attached
	// stream (see finish). Handlers waiting on a live stream return on it and
	// let net/http close the connection, so it must never fire before the
	// terminal frame is on the wire.
	finished chan struct{}
	// done and expiresAt (unix nanos, 0 = not retired yet) are atomics so
	// registry sweeps can read them without locking every turn's mutex.
	done      atomic.Bool
	expiresAt atomic.Int64

	mu      sync.Mutex
	seq     int64
	events  []webTurnEvent
	baseSeq int64
	text    strings.Builder
	// sinceFold counts event bytes appended since the log was last folded; it
	// is what bounds the log, so a snapshot larger than the cap cannot make
	// every later delta fold again.
	sinceFold int
	attached  *sseWriter
	kick      chan struct{}
}

// newWebTurnID mints an unguessable turn id ("turn_" + 128 random bits). The
// id doubles as the resume capability, so it must not be predictable.
func newWebTurnID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand cannot fail on supported platforms; fall back to a
		// time-derived id rather than failing the request.
		return "turn_" + hex.EncodeToString([]byte(time.Now().UTC().Format("20060102150405.000000000")))
	}
	return "turn_" + hex.EncodeToString(b[:])
}

// webTurnEmitter adapts a turn to the webEventEmitter interface used by the
// tool-image forwarding helper, so images are numbered and logged like every
// other event.
type webTurnEmitter struct{ t *webTurn }

func (e *webTurnEmitter) event(name string, payload any) { e.t.emit(name, payload) }

// emit logs one event and forwards it to the attached stream, if any. The
// socket write happens after the lock is released, so one stalled stream
// cannot block the turn's own log or the registry. Events after the terminal
// one are dropped.
func (t *webTurn) emit(name string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	t.mu.Lock()
	if t.done.Load() {
		t.mu.Unlock()
		return
	}
	t.seq++
	ev := webTurnEvent{seq: t.seq, name: name, data: data}
	t.events = append(t.events, ev)
	t.sinceFold += len(data)
	if name == "delta" {
		if m, ok := payload.(map[string]string); ok {
			t.text.WriteString(m["t"])
		}
	}
	t.foldLocked()
	w := t.attached
	t.mu.Unlock()
	if w != nil {
		w.writeEvent(ev.seq, ev.name, ev.data)
	}
}

// foldLocked collapses the log into one snapshot event carrying the reply
// text so far once more than webTurnLogBytes arrived since the previous fold.
// Seq stays monotonic and baseSeq records the snapshot's seq, so a client
// resuming from before the fold receives the snapshot first and then
// continues with later events. Status and image events from before the fold
// are dropped — they are transient by nature; the reply text is what the
// client must reconstruct. Folding by appended bytes (not total size) keeps
// the work amortized O(1) per byte even when one snapshot alone exceeds the
// cap. Caller holds t.mu.
func (t *webTurn) foldLocked() {
	if t.sinceFold <= webTurnLogBytes {
		return
	}
	data, err := json.Marshal(map[string]string{"t": t.text.String()})
	if err != nil {
		return
	}
	t.seq++
	t.events = []webTurnEvent{{seq: t.seq, name: "snapshot", data: data}}
	t.baseSeq = t.seq
	t.sinceFold = 0
}

// finish records the terminal event ("done" or "error"), clears the live
// writer, wakes any waiting stream, and lets the registry expire the turn
// after its TTL. A second call is a no-op.
func (t *webTurn) finish(name string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	t.mu.Lock()
	if t.done.Load() {
		t.mu.Unlock()
		return
	}
	t.seq++
	ev := webTurnEvent{seq: t.seq, name: name, data: data}
	t.events = append(t.events, ev)
	w := t.attached
	// The writer is only used for the terminal write below; holding on to it
	// past the turn would pin the whole response/request graph for the TTL.
	t.attached = nil
	t.kick = nil
	t.done.Store(true)
	t.mu.Unlock()
	// Deliver the terminal frame before releasing streams that wait on
	// finished: a waiting handler returns on that signal and net/http closes
	// the response, so closing first races the teardown and the client can see
	// EOF where the "done" event belongs. attach never publishes a writer once
	// done is set, so w is the only stream that needs the frame.
	if w != nil {
		w.writeEvent(ev.seq, ev.name, ev.data)
	}
	close(t.finished)
}

// attach opens w as a stream, replays everything newer than after, and — when
// the turn is still running — makes w the live writer. Writes happen outside
// t.mu: the loop snapshots batches from the log, writes them, and only
// publishes w under the same lock that proves nothing is left to replay, so
// replay and live delivery stay ordered without a stuck socket holding the
// lock. A previously attached stream's kick is closed at takeover; once the
// turn has finished the whole log (terminal event included) was replayed and
// live is false — the caller just closes the stream.
func (t *webTurn) attach(w *sseWriter, after int64) (kick <-chan struct{}, live bool) {
	// Bounce any previous live stream before replaying so this attachment is
	// the only receiver.
	t.mu.Lock()
	t.attached = nil
	if t.kick != nil {
		close(t.kick)
		t.kick = nil
	}
	t.mu.Unlock()
	w.open()
	kickCh := make(chan struct{})
	written := after
	for {
		t.mu.Lock()
		batch, next := t.eventsAfterLocked(written)
		if len(batch) == 0 {
			if t.done.Load() {
				t.mu.Unlock()
				return nil, false
			}
			// Nothing left to replay: any event emitted from here on takes
			// the lock after us, sees attached == w, and writes live.
			if t.kick != nil {
				close(t.kick)
			}
			t.attached = w
			t.kick = kickCh
			t.mu.Unlock()
			return kickCh, true
		}
		t.mu.Unlock()
		for _, ev := range batch {
			w.writeEvent(ev.seq, ev.name, ev.data)
		}
		written = next
	}
}

// eventsAfterLocked returns the events newer than written, prefixed with the
// snapshot when written predates the current fold point (the snapshot's reply
// text replaces the client's buffer, so replaying it after some deltas is
// still consistent). It also returns the seq to resume from. Caller holds
// t.mu.
func (t *webTurn) eventsAfterLocked(written int64) ([]webTurnEvent, int64) {
	start := 0
	out := make([]webTurnEvent, 0, len(t.events)+1)
	if t.baseSeq > 0 && written < t.baseSeq && len(t.events) > 0 && t.events[0].name == "snapshot" {
		out = append(out, t.events[0])
		start = 1
	}
	for _, ev := range t.events[start:] {
		if ev.seq > written {
			out = append(out, ev)
		}
	}
	if len(out) == 0 {
		return nil, written
	}
	return out, out[len(out)-1].seq
}

// detach clears w as the live writer if it still is.
func (t *webTurn) detach(w *sseWriter) {
	t.mu.Lock()
	if t.attached == w {
		t.attached = nil
		t.kick = nil
	}
	t.mu.Unlock()
}

// requestCancel cancels the turn's context; the turn's runner turns that into
// a terminal "canceled" error event.
func (t *webTurn) requestCancel() {
	t.canceled.Store(true)
	if t.cancel != nil {
		t.cancel()
	}
}

// expired reports whether the turn finished long enough ago to be swept.
// Reads atomics only, so registry scans never wait on a busy turn.
func (t *webTurn) expired(now time.Time) bool {
	if !t.done.Load() {
		return false
	}
	at := t.expiresAt.Load()
	return at != 0 && now.UnixNano() > at
}

// webTurnRegistry holds the live and recently finished turns.
type webTurnRegistry struct {
	now   func() time.Time
	mu    sync.Mutex
	turns map[string]*webTurn
}

func newWebTurnRegistry(now func() time.Time) *webTurnRegistry {
	if now == nil {
		now = time.Now
	}
	return &webTurnRegistry{now: now, turns: make(map[string]*webTurn)}
}

// begin registers a new running turn for owner. Expired turns are swept and,
// at the cap, the oldest finished turn is evicted; only when every slot is a
// running turn does it fail closed. The scans read atomics only, so this
// never blocks behind another visitor's stream.
func (r *webTurnRegistry) begin(owner string, cancel context.CancelFunc) (*webTurn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for id, t := range r.turns {
		if t.expired(now) {
			delete(r.turns, id)
		}
	}
	if len(r.turns) >= webTurnMax {
		oldestID := ""
		var oldest int64
		for id, t := range r.turns {
			if !t.done.Load() {
				continue
			}
			at := t.expiresAt.Load()
			if at == 0 {
				// Finished but not retired yet: treat as fresh, not oldest.
				at = now.UnixNano()
			}
			if oldestID == "" || at < oldest {
				oldestID, oldest = id, at
			}
		}
		if oldestID == "" {
			return nil, false
		}
		delete(r.turns, oldestID)
	}
	t := &webTurn{id: newWebTurnID(), owner: owner, cancel: cancel, finished: make(chan struct{})}
	r.turns[t.id] = t
	return t, true
}

// get resolves a turn id, lazily expiring it when its TTL has passed.
func (r *webTurnRegistry) get(id string) *webTurn {
	r.mu.Lock()
	t := r.turns[id]
	r.mu.Unlock()
	if t == nil {
		return nil
	}
	if t.expired(r.now()) {
		r.remove(id)
		return nil
	}
	return t
}

// retire marks when the turn stops being resumable. Removal itself is lazy —
// the next begin's sweep or get drops the entry — so no per-turn timer keeps
// an evicted or finished turn (and its log) alive.
func (r *webTurnRegistry) retire(t *webTurn, ttl time.Duration) {
	if t == nil || ttl <= 0 {
		return
	}
	t.expiresAt.Store(r.now().Add(ttl).UnixNano())
}

func (r *webTurnRegistry) remove(id string) {
	r.mu.Lock()
	delete(r.turns, id)
	r.mu.Unlock()
}

// handleWebAskStream resumes a server-held turn. The resume point comes from
// ?after=<seq> or the Last-Event-ID header; a client that asks for a point
// before the log's fold point first receives a "snapshot" event carrying the
// reply text so far (its buffer should be replaced, not appended to), then
// every later event. Unknown, expired or foreign turns are 404 — the id is a
// capability, and ownership is re-checked against the visitor identity.
func (s *Server) handleWebAskStream(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	sw := newSSEWriter(w)
	defer sw.close()
	defer func() {
		if p := recover(); p != nil {
			s.logger.Printf("webui panic: %v\n%s", p, debug.Stack())
			if !sw.started() {
				writeJSONError(w, http.StatusInternalServerError, errorPayload{Code: "internal", Message: "the stream failed; retry later"})
			}
		}
	}()
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	turn := s.webTurns.get(r.PathValue("id"))
	if turn == nil || turn.owner != sess.Guest {
		writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such turn"})
		return
	}
	kick, live := turn.attach(sw, parseWebTurnResumePoint(r))
	if !live {
		return
	}
	// Hold the connection open until the turn finishes, another stream takes
	// over, or the visitor disconnects again.
	select {
	case <-turn.finished:
	case <-kick:
	case <-r.Context().Done():
	}
	turn.detach(sw)
}

// parseWebTurnResumePoint reads the resume offset from ?after= or the SSE
// Last-Event-ID header. A missing or invalid value means "from the start"
// (which still begins with the snapshot when the log was folded).
func parseWebTurnResumePoint(r *http.Request) int64 {
	raw := strings.TrimSpace(r.URL.Query().Get("after"))
	if raw == "" {
		raw = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// handleWebAskCancel cancels a running turn on the visitor's explicit request
// (the page's stop button). Idempotent for finished turns: they answer
// {"ok":true} without changing state.
func (s *Server) handleWebAskCancel(w http.ResponseWriter, r *http.Request) {
	setWebHeaders(w)
	if !webPostAllowed(w, r) {
		return
	}
	sess, ok := s.resolveWebSession(w, r)
	if !ok {
		return
	}
	turn := s.webTurns.get(r.PathValue("id"))
	if turn == nil || turn.owner != sess.Guest {
		writeJSONError(w, http.StatusNotFound, errorPayload{Code: "not_found", Message: "no such turn"})
		return
	}
	turn.requestCancel()
	writeJSON(w, map[string]any{"ok": true})
}
