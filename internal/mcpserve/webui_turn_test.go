package mcpserve

// Tests for server-held turns: numbered SSE events, resumption after a client
// disconnect, owner-only resume/cancel, error mapping on cancel, and the log's
// snapshot folding.

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/go-agent/internal/agent"
)

// newTurnEnv is newTestEnv with the web UI enabled and a scripted turn.
func newTurnEnv(t *testing.T, fn func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error)) *testEnv {
	t.Helper()
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI = WebUISettings{Enabled: true, AllowAnonymous: true, AnonymousPerDay: 100, AnonymousPerIPPerDay: 1000}
		d.WebTools = staticWebTools()
	})
	env.turn.mu.Lock()
	env.turn.fn = fn
	env.turn.mu.Unlock()
	return env
}

// liveFrame is one SSE frame read while the stream is still open.
type liveFrame struct {
	id    int64
	event string
	data  string
}

// liveStream reads SSE frames as they arrive.
type liveStream struct {
	t  *testing.T
	br *bufio.Reader
}

func newLiveStream(t *testing.T, r io.Reader) *liveStream {
	return &liveStream{t: t, br: bufio.NewReader(r)}
}

func (ls *liveStream) read() (liveFrame, error) {
	var f liveFrame
	for {
		line, err := ls.br.ReadString('\n')
		if err != nil {
			return liveFrame{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if f.event != "" {
				return f, nil
			}
		case strings.HasPrefix(line, "id: "):
			if n, perr := strconv.ParseInt(strings.TrimPrefix(line, "id: "), 10, 64); perr == nil {
				f.id = n
			}
		case strings.HasPrefix(line, "event: "):
			f.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			f.data = strings.TrimPrefix(line, "data: ")
		}
	}
}

// next returns the following non-comment frame, failing the test on timeout.
func (ls *liveStream) next(d time.Duration) (liveFrame, error) {
	type result struct {
		f   liveFrame
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := ls.read()
		ch <- result{f, err}
	}()
	select {
	case r := <-ch:
		return r.f, r.err
	case <-time.After(d):
		ls.t.Fatalf("timed out after %s waiting for an SSE frame", d)
		return liveFrame{}, nil
	}
}

func (ls *liveStream) mustNext(d time.Duration, want string) liveFrame {
	ls.t.Helper()
	f, err := ls.next(d)
	if err != nil {
		ls.t.Fatalf("read %q frame: %v", want, err)
	}
	if f.event != want {
		ls.t.Fatalf("frame = %+v, want event %q", f, want)
	}
	return f
}

// openAsk starts a streaming /api/ask with the given client and request
// context; canceling the context simulates the browser tab going away.
func openAsk(t *testing.T, c *http.Client, ctx context.Context, url, msg string) (*http.Response, *liveStream) {
	t.Helper()
	body := `{"message":` + strconv.Quote(msg) + `}`
	req, err := http.NewRequestWithContext(ctx, "POST", url+"/api/ask", strings.NewReader(body))
	if err != nil {
		t.Fatalf("ask request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("ask = %d %s", resp.StatusCode, data)
	}
	return resp, newLiveStream(t, resp.Body)
}

// sseIDLines returns the `id:` values in event order.
func sseIDLines(t *testing.T, raw string) []int64 {
	t.Helper()
	var ids []int64
	for _, line := range strings.Split(raw, "\n") {
		v, ok := strings.CutPrefix(line, "id: ")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatalf("bad event id line %q: %v", line, err)
		}
		ids = append(ids, n)
	}
	return ids
}

func TestWebAskTurnNumberedResume(t *testing.T) {
	env := newTurnEnv(t, func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		if req.Sink != nil {
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "AB"})
		}
		return &agent.TurnResult{FinalText: "AB"}, nil
	})
	c := newJarClient(t)
	resp, ls := openAsk(t, c, context.Background(), env.ts.URL, "hi")
	t.Cleanup(func() { _ = resp.Body.Close() })
	turnID := resp.Header.Get("X-Turn-Id")
	if !strings.HasPrefix(turnID, "turn_") || len(turnID) != len("turn_")+32 {
		t.Fatalf("X-Turn-Id = %q, want turn_ + 32 hex", turnID)
	}
	if f := ls.mustNext(2*time.Second, "status"); f.id != 1 {
		t.Fatalf("status id = %d, want 1", f.id)
	}
	f := ls.mustNext(2*time.Second, "delta")
	if f.id != 2 || f.data != `{"t":"AB"}` {
		t.Fatalf("delta frame = %+v", f)
	}
	f = ls.mustNext(2*time.Second, "done")
	if f.id != 3 {
		t.Fatalf("done id = %d, want 3", f.id)
	}
	done := decodeWebBody(t, []byte(f.data))
	if done["reply"] != "AB" || done["turn_id"] != turnID || done["conversation_id"] == "" {
		t.Fatalf("done = %v", done)
	}
	if _, err := ls.next(2 * time.Second); err == nil {
		t.Fatalf("stream did not close after done")
	}

	// A finished turn replays its whole log, ids included.
	resp2, body2 := webDo(t, c, "GET", env.ts.URL+"/api/ask/"+turnID+"/stream", nil, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("resume = %d %s", resp2.StatusCode, body2)
	}
	frames := parseSSE(t, string(body2))
	if len(frames) != 3 || frames[0].event != "status" || frames[1].event != "delta" || frames[2].event != "done" {
		t.Fatalf("replay frames = %+v", frames)
	}
	if ids := sseIDLines(t, string(body2)); len(ids) != 3 || ids[0] != 1 || ids[1] != 2 || ids[2] != 3 {
		t.Fatalf("replay ids = %v, want [1 2 3]", ids)
	}

	// Last-Event-ID resumes strictly after the given id.
	resp3, body3 := webDo(t, c, "GET", env.ts.URL+"/api/ask/"+turnID+"/stream", nil,
		withHeader("Last-Event-ID", "1"))
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("resume = %d %s", resp3.StatusCode, body3)
	}
	frames3 := parseSSE(t, string(body3))
	if len(frames3) != 2 || frames3[0].event != "delta" || frames3[1].event != "done" {
		t.Fatalf("resume from 1 = %+v", frames3)
	}

	// Resuming at the terminal event yields no event at all.
	resp4, body4 := webDo(t, c, "GET", env.ts.URL+"/api/ask/"+turnID+"/stream?after=3", nil, nil)
	if resp4.StatusCode != http.StatusOK || len(parseSSE(t, string(body4))) != 0 {
		t.Fatalf("resume after terminal = %d %q", resp4.StatusCode, body4)
	}
}

func TestWebAskTurnSurvivesClientDisconnect(t *testing.T) {
	gate := make(chan struct{})
	env := newTurnEnv(t, func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		if req.Sink != nil {
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "Hel"})
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if req.Sink != nil {
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "lo"})
		}
		return &agent.TurnResult{FinalText: "Hello"}, nil
	})
	c := newJarClient(t)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	resp1, ls1 := openAsk(t, c, ctx1, env.ts.URL, "hi")
	turnID := resp1.Header.Get("X-Turn-Id")
	ls1.mustNext(2*time.Second, "status")
	fHel := ls1.mustNext(2*time.Second, "delta")
	if fHel.id != 2 || fHel.data != `{"t":"Hel"}` {
		t.Fatalf("first delta = %+v", fHel)
	}

	// The browser tab goes away mid-generation; the turn must keep running.
	cancel1()
	_ = resp1.Body.Close()

	req, err := http.NewRequest("GET", env.ts.URL+"/api/ask/"+turnID+"/stream?after=2", nil)
	if err != nil {
		t.Fatalf("resume request: %v", err)
	}
	resp2, err := c.Do(req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	t.Cleanup(func() { _ = resp2.Body.Close() })
	if resp2.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp2.Body)
		t.Fatalf("resume = %d %s", resp2.StatusCode, data)
	}
	ls2 := newLiveStream(t, resp2.Body)

	// Let the detached turn finish; the resumed stream receives the rest.
	close(gate)
	lo := ls2.mustNext(5*time.Second, "delta")
	if lo.id != 3 || lo.data != `{"t":"lo"}` {
		t.Fatalf("resumed delta = %+v", lo)
	}
	done := ls2.mustNext(5*time.Second, "done")
	if done.id != 4 {
		t.Fatalf("done id = %d, want 4", done.id)
	}
	payload := decodeWebBody(t, []byte(done.data))
	if payload["reply"] != "Hello" || payload["turn_id"] != turnID {
		t.Fatalf("done = %v", payload)
	}
}

func TestWebAskTurnResumeIsOwnerOnly(t *testing.T) {
	gate := make(chan struct{})
	env := newTurnEnv(t, func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		if req.Sink != nil {
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "Hel"})
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agent.TurnResult{FinalText: "Hello"}, nil
	})
	c := newJarClient(t)
	resp1, ls1 := openAsk(t, c, context.Background(), env.ts.URL, "hi")
	t.Cleanup(func() { _ = resp1.Body.Close() })
	turnID := resp1.Header.Get("X-Turn-Id")
	ls1.mustNext(2*time.Second, "status")
	ls1.mustNext(2*time.Second, "delta")

	foreign := newJarClient(t)
	if resp, _ := webDo(t, foreign, "GET", env.ts.URL+"/api/ask/"+turnID+"/stream", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign resume = %d, want 404", resp.StatusCode)
	}
	if resp, _ := webDo(t, foreign, "POST", env.ts.URL+"/api/ask/"+turnID+"/cancel", map[string]any{}, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign cancel = %d, want 404", resp.StatusCode)
	}
	if resp, _ := webDo(t, c, "GET", env.ts.URL+"/api/ask/turn_deadbeef/stream", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown turn resume = %d, want 404", resp.StatusCode)
	}

	close(gate)
	ls1.mustNext(5*time.Second, "done")
}

func TestWebAskTurnCancel(t *testing.T) {
	gate := make(chan struct{}) // never closed: only the cancel ends the turn
	env := newTurnEnv(t, func(ctx context.Context, resumeID, ext string, req TurnRequest) (*agent.TurnResult, error) {
		if req.Sink != nil {
			req.Sink(agent.Event{Type: agent.EventTextDelta, Text: "Hel"})
		}
		select {
		case <-gate:
			return &agent.TurnResult{FinalText: "unreachable"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	c := newJarClient(t)
	resp1, ls1 := openAsk(t, c, context.Background(), env.ts.URL, "hi")
	t.Cleanup(func() { _ = resp1.Body.Close() })
	turnID := resp1.Header.Get("X-Turn-Id")
	ls1.mustNext(2*time.Second, "status")
	ls1.mustNext(2*time.Second, "delta")

	respC, body := webDo(t, c, "POST", env.ts.URL+"/api/ask/"+turnID+"/cancel", map[string]any{}, nil)
	if respC.StatusCode != http.StatusOK || decodeWebBody(t, body)["ok"] != true {
		t.Fatalf("cancel = %d %s", respC.StatusCode, body)
	}
	f := ls1.mustNext(5*time.Second, "error")
	payload := decodeWebBody(t, []byte(f.data))
	if payload["code"] != "canceled" {
		t.Fatalf("cancel error = %v, want code canceled", payload)
	}
	// Cancel is idempotent for a finished turn.
	if respC2, _ := webDo(t, c, "POST", env.ts.URL+"/api/ask/"+turnID+"/cancel", map[string]any{}, nil); respC2.StatusCode != http.StatusOK {
		t.Fatalf("second cancel = %d, want 200", respC2.StatusCode)
	}
}

func TestWebTurnLogFolding(t *testing.T) {
	oldCap := webTurnLogBytes
	webTurnLogBytes = 48
	t.Cleanup(func() { webTurnLogBytes = oldCap })

	tr := &webTurn{id: "turn_unit", finished: make(chan struct{})}
	tr.emit("status", map[string]string{"t": "s"})
	tr.emit("delta", map[string]string{"t": strings.Repeat("a", 16)})
	tr.emit("delta", map[string]string{"t": strings.Repeat("b", 16)})
	if tr.baseSeq == 0 {
		t.Fatalf("log did not fold past %d bytes", webTurnLogBytes)
	}

	rec := httptest.NewRecorder()
	sw := newSSEWriter(rec)
	if _, live := tr.attach(sw, 0); !live {
		t.Fatalf("attach on a running turn must be live")
	}
	tr.emit("delta", map[string]string{"t": "c"})
	tr.finish("done", map[string]string{"reply": "abc"})

	frames := parseSSE(t, rec.Body.String())
	if len(frames) != 3 || frames[0].event != "snapshot" {
		t.Fatalf("live frames = %+v, want snapshot,delta,done", frames)
	}
	snap := decodeWebBody(t, []byte(frames[0].data))
	if snap["t"] != strings.Repeat("a", 16)+strings.Repeat("b", 16) {
		t.Fatalf("snapshot text = %q", snap["t"])
	}
	if frames[1].event != "delta" || frames[1].data != `{"t":"c"}` || frames[2].event != "done" {
		t.Fatalf("post-fold frames = %+v", frames)
	}
	ids := sseIDLines(t, rec.Body.String())
	if len(ids) != 3 || !(ids[0] < ids[1] && ids[1] < ids[2]) {
		t.Fatalf("ids = %v, want strictly increasing", ids)
	}

	// Resuming at the snapshot point replays only newer events.
	rec2 := httptest.NewRecorder()
	sw2 := newSSEWriter(rec2)
	if _, live := tr.attach(sw2, ids[0]); live {
		t.Fatalf("a finished turn must not stay live")
	}
	raw2 := rec2.Body.String()
	if strings.Contains(raw2, "snapshot") {
		t.Fatalf("resume at the fold point replayed the snapshot:\n%s", raw2)
	}
	frames2 := parseSSE(t, raw2)
	if len(frames2) != 2 || frames2[0].data != `{"t":"c"}` || frames2[1].event != "done" {
		t.Fatalf("resume frames = %+v", frames2)
	}
}

func TestWebTurnRegistryExpiryAndCap(t *testing.T) {
	oldMax := webTurnMax
	webTurnMax = 1
	t.Cleanup(func() { webTurnMax = oldMax })

	now := time.Unix(1_700_000_000, 0)
	reg := newWebTurnRegistry(func() time.Time { return now })

	first, ok := reg.begin("a_owner", nil)
	if !ok {
		t.Fatalf("begin refused below the cap")
	}
	if _, ok := reg.begin("a_owner", nil); ok {
		t.Fatalf("begin accepted past the cap with only a running turn")
	}
	first.finish("done", map[string]string{})
	reg.retire(first, 10*time.Minute)

	second, ok := reg.begin("a_owner", nil)
	if !ok {
		t.Fatalf("begin did not evict the oldest finished turn at the cap")
	}
	if reg.get(first.id) != nil {
		t.Fatalf("evicted turn still resolvable")
	}

	second.finish("done", map[string]string{})
	reg.retire(second, time.Minute)
	if reg.get(second.id) == nil {
		t.Fatalf("fresh finished turn already expired")
	}
	now = now.Add(2 * time.Minute)
	if reg.get(second.id) != nil {
		t.Fatalf("expired turn still resolvable")
	}
}

func TestParseWebTurnResumePoint(t *testing.T) {
	cases := []struct {
		target, header string
		want           int64
	}{
		{"/api/ask/turn_x/stream", "", 0},
		{"/api/ask/turn_x/stream?after=5", "", 5},
		{"/api/ask/turn_x/stream?after=-3", "", 0},
		{"/api/ask/turn_x/stream?after=junk", "", 0},
		{"/api/ask/turn_x/stream", "7", 7},
		{"/api/ask/turn_x/stream?after=9", "7", 9},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", tc.target, nil)
		if tc.header != "" {
			r.Header.Set("Last-Event-ID", tc.header)
		}
		if got := parseWebTurnResumePoint(r); got != tc.want {
			t.Errorf("parseWebTurnResumePoint(%q, Last-Event-ID %q) = %d, want %d", tc.target, tc.header, got, tc.want)
		}
	}
}

// blockingResponseWriter stalls every body write until release, simulating a
// client that keeps the socket open but stops reading.
type blockingResponseWriter struct {
	header  http.Header
	started chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	body    bytes.Buffer
}

func (b *blockingResponseWriter) Header() http.Header { return b.header }
func (b *blockingResponseWriter) WriteHeader(int)     {}
func (b *blockingResponseWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.body.Write(p)
}
func (b *blockingResponseWriter) Flush() {}

// TestWebTurnSlowWriterHoldsNoLocks pins the response to the "socket write
// under the turn lock" review finding: a stalled stream write must neither
// block the turn's own emit nor the registry (which every ask/resume/cancel
// goes through).
func TestWebTurnSlowWriterHoldsNoLocks(t *testing.T) {
	bw := &blockingResponseWriter{header: http.Header{}, started: make(chan struct{}), release: make(chan struct{})}
	sw := newSSEWriter(bw)
	tr := &webTurn{id: "turn_slow", finished: make(chan struct{})}

	attachDone := make(chan struct{})
	var live bool
	go func() {
		_, live = tr.attach(sw, 0)
		close(attachDone)
	}()
	select {
	case <-bw.started: // attach is parked inside a socket write
	case <-time.After(2 * time.Second):
		t.Fatal("attach never reached the stalled write")
	}

	emitDone := make(chan struct{})
	go func() { tr.emit("delta", map[string]string{"t": "x"}); close(emitDone) }()
	select {
	case <-emitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("emit blocked behind a stalled stream write")
	}
	reg := newWebTurnRegistry(nil)
	reg.turns[tr.id] = tr
	beginDone := make(chan struct{})
	go func() { reg.begin("a_owner", nil); close(beginDone) }()
	select {
	case <-beginDone:
	case <-time.After(2 * time.Second):
		t.Fatal("registry begin blocked behind a stalled stream write")
	}
	if reg.get(tr.id) != tr {
		t.Fatal("registered turn not resolvable")
	}

	close(bw.release)
	select {
	case <-attachDone:
	case <-time.After(2 * time.Second):
		t.Fatal("attach did not finish after the writer drained")
	}
	if !live {
		t.Fatal("attach on a running turn must be live")
	}
	tr.emit("delta", map[string]string{"t": "y"})
	tr.finish("done", map[string]string{"reply": "xy"})
	bw.mu.Lock()
	raw := bw.body.String()
	bw.mu.Unlock()
	frames := parseSSE(t, raw)
	if len(frames) != 3 || frames[0].data != `{"t":"x"}` || frames[1].data != `{"t":"y"}` || frames[2].event != "done" {
		t.Fatalf("frames = %+v, want delta x, delta y, done", frames)
	}
	ids := sseIDLines(t, raw)
	if len(ids) != 3 || !(ids[0] < ids[1] && ids[1] < ids[2]) {
		t.Fatalf("ids = %v, want strictly increasing", ids)
	}
}

// armableBlockingWriter lets the stream open, then stalls every further body
// write until release.
type armableBlockingWriter struct {
	header  http.Header
	armed   chan struct{}
	blocked chan struct{}
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	body    bytes.Buffer
}

func (w *armableBlockingWriter) Header() http.Header { return w.header }
func (w *armableBlockingWriter) WriteHeader(int)     {}
func (w *armableBlockingWriter) Write(p []byte) (int, error) {
	select {
	case <-w.armed:
		w.once.Do(func() { close(w.blocked) })
		<-w.release
	default:
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}
func (w *armableBlockingWriter) Flush() {}

// TestWebTurnFinishedWaitsForTerminalWrite is the regression test for the
// disconnect/resume flake: finish() must write the terminal event before it
// closes the finished signal. The signal wakes a resumed stream's handler,
// which returns and lets net/http close the response — closing it first races
// that teardown, and the client can read EOF where the "done" event belongs.
func TestWebTurnFinishedWaitsForTerminalWrite(t *testing.T) {
	bw := &armableBlockingWriter{
		header:  http.Header{},
		armed:   make(chan struct{}),
		blocked: make(chan struct{}),
		release: make(chan struct{}),
	}
	sw := newSSEWriter(bw)
	tr := &webTurn{id: "turn_terminal", finished: make(chan struct{})}
	if _, live := tr.attach(sw, 0); !live {
		t.Fatal("attach on a running turn must be live")
	}
	close(bw.armed)

	finishDone := make(chan struct{})
	go func() {
		defer close(finishDone)
		tr.finish("done", map[string]string{"reply": "x"})
	}()

	select {
	case <-bw.blocked: // finish is parked inside the terminal write
	case <-time.After(2 * time.Second):
		t.Fatal("finish never reached the terminal write")
	}
	select {
	case <-tr.finished:
		t.Fatal("finished closed before the terminal frame was written")
	default:
	}

	// The terminal write must stay outside t.mu (the package's "no network
	// write under the lock" rule): while it is parked, another turn operation
	// must still take the lock promptly. The event itself is dropped (done is
	// already set); only the lock wait is under test.
	emitDone := make(chan struct{})
	go func() {
		defer close(emitDone)
		tr.emit("delta", map[string]string{"t": "late"})
	}()
	select {
	case <-emitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("emit blocked while finish held the lock during the terminal write")
	}

	close(bw.release)
	select {
	case <-finishDone:
	case <-time.After(2 * time.Second):
		t.Fatal("finish did not return after the terminal write drained")
	}
	select {
	case <-tr.finished:
	default:
		t.Fatal("finished did not close after the terminal write")
	}

	bw.mu.Lock()
	raw := bw.body.String()
	bw.mu.Unlock()
	if !strings.Contains(raw, "event: done") || !strings.Contains(raw, `{"reply":"x"}`) {
		t.Fatalf("terminal frame missing from the stream: %q", raw)
	}
	sw.close()
}
