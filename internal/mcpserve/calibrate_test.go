package mcpserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/llm"
)

const calibrateTestToken = "internal-secret"

// calibrateStub records the prompt it received and answers with canned model
// text (or a canned error).
type calibrateStub struct {
	mu       sync.Mutex
	calls    int
	system   string
	user     string
	deadline time.Duration
	content  string
	err      error
}

func (c *calibrateStub) run(ctx context.Context, system, user string) (string, string, llm.Usage, error) {
	c.mu.Lock()
	c.calls++
	c.system, c.user = system, user
	if dl, ok := ctx.Deadline(); ok {
		c.deadline = time.Until(dl)
	}
	c.mu.Unlock()
	return c.content, "stub-model", llm.Usage{}, c.err
}

func (c *calibrateStub) snapshot() (calls int, system, user string, deadline time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls, c.system, c.user, c.deadline
}

func calibrateEnv(t *testing.T, token string, fn ExpertCalibrateFunc) *testEnv {
	t.Helper()
	return newTestEnv(t, func(d *Deps) {
		d.WebUI.InternalToken = token
		d.Calibrate = fn
	})
}

func postExpertCalibrate(t *testing.T, env *testEnv, token, contentType string, payload any) (*http.Response, []byte) {
	t.Helper()
	var raw []byte
	switch p := payload.(type) {
	case string:
		raw = []byte(p)
	default:
		var err error
		raw, err = json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
	}
	req, err := http.NewRequest(http.MethodPost, env.ts.URL+ExpertCalibratePath, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("X-Internal-Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post calibrate: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, body
}

func TestExpertCalibrateRequiresInternalToken(t *testing.T) {
	stub := &calibrateStub{content: `{"summary":"ok","suggestions":[]}`}
	env := calibrateEnv(t, calibrateTestToken, stub.run)
	article := ExpertCalibrateInput{Title: "攻略", Body: "正文內容"}

	for _, token := range []string{"", "wrong-token"} {
		resp, body := postExpertCalibrate(t, env, token, "application/json", article)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("token %q: status = %d, want 403 (body %q)", token, resp.StatusCode, body)
		}
		var p errorPayload
		if err := json.Unmarshal(body, &p); err != nil || p.Code != "forbidden" {
			t.Fatalf("token %q: error payload = %q (%v)", token, body, err)
		}
	}
	if calls, _, _, _ := stub.snapshot(); calls != 0 {
		t.Fatalf("stub called %d times despite auth failures", calls)
	}
}

func TestExpertCalibrateFailsClosedWithoutConfiguredToken(t *testing.T) {
	stub := &calibrateStub{content: `{"summary":"ok","suggestions":[]}`}
	env := calibrateEnv(t, "", stub.run)

	resp, body := postExpertCalibrate(t, env, "", "application/json", ExpertCalibrateInput{Body: "x"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 even for an empty header (body %q)", resp.StatusCode, body)
	}
	if calls, _, _, _ := stub.snapshot(); calls != 0 {
		t.Fatalf("stub called %d times without a configured token", calls)
	}
}

func TestExpertCalibrateUnavailableWithoutLLM(t *testing.T) {
	env := calibrateEnv(t, calibrateTestToken, nil)
	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{Body: "x"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body %q)", resp.StatusCode, body)
	}
}

func TestExpertCalibrateShapesModelOutput(t *testing.T) {
	// The model wraps its JSON in prose and a code fence, emits an empty
	// suggestion first (which must be dropped before the cap applies), uses
	// mixed-case and unknown severities, and overruns both the summary length
	// and the suggestion cap.
	var suggestions []string
	suggestions = append(suggestions, `{"severity":"high"}`) // no issue/fix: dropped
	severities := []string{"HIGH", "Medium", "low", "severe"}
	for i := 0; i < 12; i++ {
		suggestions = append(suggestions, fmt.Sprintf(
			`{"severity":%q,"quote":"片段%d","replace":"定稿%d","issue":"問題%d","fix":"理由%d"}`,
			severities[i%len(severities)], i, i, i, i))
	}
	modelReply := "以下是校準結果：\n\n```json\n" +
		`{"summary":"` + strings.Repeat("評", 1500) + `","suggestions":[` +
		strings.Join(suggestions, ",") + `]}` + "\n```\n希望有幫助。"

	stub := &calibrateStub{content: modelReply}
	env := calibrateEnv(t, calibrateTestToken, stub.run)
	article := ExpertCalibrateInput{
		Title:    "狂三攻略",
		Category: "攻略",
		Tags:     "隊伍,刻印",
		Body:     "十二之彈的增傷計算包含施放者本身。",
		Focus:    "數字正確性",
	}
	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", article)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var out ExpertCalibrateOutput
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode output: %v (%q)", err, body)
	}
	if out.Model != "stub-model" {
		t.Fatalf("model = %q, want stub-model", out.Model)
	}
	if n := utf8.RuneCountInString(out.Summary); n != expertCalibrateMaxSummaryRunes {
		t.Fatalf("summary has %d runes, want it clipped to %d", n, expertCalibrateMaxSummaryRunes)
	}
	if !strings.HasSuffix(out.Summary, "…") {
		t.Fatalf("clipped summary must end with an ellipsis: %q", out.Summary[len(out.Summary)-8:])
	}
	if len(out.Suggestions) != expertCalibrateMaxSuggestions {
		t.Fatalf("suggestions = %d, want capped at %d", len(out.Suggestions), expertCalibrateMaxSuggestions)
	}
	// The empty first entry was dropped, so the cap kept originals 0-9, and
	// the exact severity mapping is pinned (unknown values become medium).
	wantSeverities := []string{"high", "medium", "low", "medium"}
	for i, want := range wantSeverities {
		if out.Suggestions[i].Severity != want {
			t.Fatalf("suggestion %d severity = %q, want %q", i, out.Suggestions[i].Severity, want)
		}
	}
	if out.Suggestions[0].Quote != "片段0" || out.Suggestions[0].Replace != "定稿0" || out.Suggestions[0].Issue != "問題0" || out.Suggestions[0].Fix != "理由0" {
		t.Fatalf("suggestion 0 = %+v", out.Suggestions[0])
	}

	calls, system, user, deadline := stub.snapshot()
	if calls != 1 {
		t.Fatalf("stub calls = %d, want 1", calls)
	}
	for _, needle := range []string{
		"嚴格 JSON",
		"quote 必須是原文的實際片段",
		"replace 是直接取代 quote 的最終定稿文字",
		"佔位符",
		"summary 不超過 500 字",
		"suggestions 最多 6 筆",
		"quote 不超過 120 字",
		"replace 不超過 1200 字",
		"issue 不超過 200 字",
		"fix 不超過 300 字",
		"先用工具查證",
		"最多查證 3 輪",
		"總呼叫不超過 6 次",
	} {
		if !strings.Contains(system, needle) {
			t.Fatalf("system prompt missing %q: %q", needle, system)
		}
	}
	for _, needle := range []string{"狂三攻略", "攻略", "隊伍,刻印", "數字正確性", "十二之彈的增傷計算包含施放者本身。"} {
		if !strings.Contains(user, needle) {
			t.Fatalf("user prompt missing %q: %q", needle, user)
		}
	}
	// The upstream call must be bounded by the request context, inside the
	// endpoint's own timeout budget.
	if deadline <= 0 || deadline > expertCalibrateTimeout {
		t.Fatalf("stub deadline = %s, want (0, %s]", deadline, expertCalibrateTimeout)
	}
}

func TestExpertCalibrateEmptySuggestionsAreAnArray(t *testing.T) {
	stub := &calibrateStub{content: `{"summary":"沒有重大問題。","suggestions":[]}`}
	env := calibrateEnv(t, calibrateTestToken, stub.run)
	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{Body: "正文"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"suggestions":[]`) {
		t.Fatalf("empty suggestions must serialize as []: %q", body)
	}
}

func TestExpertCalibrateUpstreamError(t *testing.T) {
	stub := &calibrateStub{err: errors.New("provider exploded")}
	env := calibrateEnv(t, calibrateTestToken, stub.run)
	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{Body: "正文"})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %q)", resp.StatusCode, body)
	}
	var p errorPayload
	if err := json.Unmarshal(body, &p); err != nil || p.Code != "upstream_error" {
		t.Fatalf("error payload = %q (%v)", body, err)
	}
}

func TestExpertCalibrateUnparseableOutput(t *testing.T) {
	for name, content := range map[string]string{
		"no object":     "抱歉，我無法完成這個請求。",
		"broken object": `{"summary": }`,
	} {
		stub := &calibrateStub{content: content}
		env := calibrateEnv(t, calibrateTestToken, stub.run)
		resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{Body: "正文"})
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s: status = %d, want 502 (body %q)", name, resp.StatusCode, body)
		}
	}
}

func TestExpertCalibrateValidatesInput(t *testing.T) {
	stub := &calibrateStub{content: `{"summary":"ok","suggestions":[]}`}
	env := calibrateEnv(t, calibrateTestToken, stub.run)

	cases := []struct {
		name        string
		contentType string
		payload     any
		want        int
	}{
		{"empty body", "application/json", ExpertCalibrateInput{Title: "x"}, http.StatusBadRequest},
		{"oversized body", "application/json", ExpertCalibrateInput{Body: strings.Repeat("字", expertCalibrateMaxBodyRunes+1)}, http.StatusBadRequest},
		{"malformed json", "application/json", `{"body":`, http.StatusBadRequest},
		{"wrong content type", "text/plain", ExpertCalibrateInput{Body: "x"}, http.StatusUnsupportedMediaType},
		{"missing content type", "", ExpertCalibrateInput{Body: "x"}, http.StatusUnsupportedMediaType},
	}
	for _, tc := range cases {
		resp, body := postExpertCalibrate(t, env, calibrateTestToken, tc.contentType, tc.payload)
		if resp.StatusCode != tc.want {
			t.Fatalf("%s: status = %d, want %d (body %q)", tc.name, resp.StatusCode, tc.want, body)
		}
	}
	if calls, _, _, _ := stub.snapshot(); calls != 0 {
		t.Fatalf("stub called %d times despite invalid requests", calls)
	}

	// A body at the limit is accepted.
	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json; charset=utf-8",
		ExpertCalibrateInput{Body: strings.Repeat("字", expertCalibrateMaxBodyRunes)})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("limit-size body: status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
}

func TestExpertCalibrateMethodNotAllowed(t *testing.T) {
	env := calibrateEnv(t, calibrateTestToken, (&calibrateStub{content: `{"summary":"ok","suggestions":[]}`}).run)
	req, err := http.NewRequest(http.MethodGet, env.ts.URL+ExpertCalibratePath, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-Internal-Token", calibrateTestToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get calibrate: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
}

// TestExpertCalibrateConcurrencyGate pins that simultaneous calibrations are
// bounded: each one is a billable completion on the shared provider, so a
// third concurrent request must be refused instead of stacking.
func TestExpertCalibrateConcurrencyGate(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, expertCalibrateConcurrency)
	fn := func(ctx context.Context, system, user string) (string, string, llm.Usage, error) {
		started <- struct{}{}
		<-release
		return `{"summary":"ok","suggestions":[]}`, "stub-model", llm.Usage{}, nil
	}
	env := calibrateEnv(t, calibrateTestToken, fn)
	article := ExpertCalibrateInput{Body: "正文"}

	statuses := make(chan int, expertCalibrateConcurrency)
	for i := 0; i < expertCalibrateConcurrency; i++ {
		go func() {
			raw, _ := json.Marshal(article)
			req, err := http.NewRequest(http.MethodPost, env.ts.URL+ExpertCalibratePath, bytes.NewReader(raw))
			if err != nil {
				statuses <- -1
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Internal-Token", calibrateTestToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses <- -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}
	for i := 0; i < expertCalibrateConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("calibrations never started")
		}
	}

	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", article)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status while saturated = %d, want 429 (body %q)", resp.StatusCode, body)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 must carry a Retry-After hint")
	}

	close(release)
	for i := 0; i < expertCalibrateConcurrency; i++ {
		if code := <-statuses; code != http.StatusOK {
			t.Fatalf("concurrent request status = %d, want 200", code)
		}
	}

	// The slots free up again once the in-flight calls finish.
	resp, body = postExpertCalibrate(t, env, calibrateTestToken, "application/json", article)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status after release = %d, want 200 (body %q)", resp.StatusCode, body)
	}
}

// TestExpertCalibrateObservesBaseContext pins that SIGINT/SIGTERM cancels an
// in-flight calibration instead of letting graceful shutdown wait it out.
func TestExpertCalibrateObservesBaseContext(t *testing.T) {
	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	started := make(chan struct{})
	fn := func(ctx context.Context, system, user string) (string, string, llm.Usage, error) {
		close(started)
		<-ctx.Done()
		return "", "stub-model", llm.Usage{}, ctx.Err()
	}
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI.InternalToken = calibrateTestToken
		d.Calibrate = fn
		d.BaseContext = base
	})

	statuses := make(chan int, 1)
	go func() {
		raw, _ := json.Marshal(ExpertCalibrateInput{Body: "正文"})
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+ExpertCalibratePath, bytes.NewReader(raw))
		if err != nil {
			statuses <- -1
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Token", calibrateTestToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			statuses <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		statuses <- resp.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("calibration never started")
	}
	cancelBase()
	select {
	case code := <-statuses:
		if code != http.StatusBadGateway {
			t.Fatalf("status after BaseContext cancel = %d, want 502", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not finish after BaseContext was canceled")
	}
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLogBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLogBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestExpertCalibrateDoesNotLogArticleOrUpstreamText pins the log allow-list:
// the article body must never be logged, and neither may the upstream error
// text (provider error bodies can echo the prompt).
func TestExpertCalibrateDoesNotLogArticleOrUpstreamText(t *testing.T) {
	const article = "十二之彈的增傷計算包含施放者本身。"
	logs := &lockedLogBuffer{}
	stub := &calibrateStub{err: errors.New("PROMPT-ECHO " + article)}
	env := newTestEnv(t, func(d *Deps) {
		d.WebUI.InternalToken = calibrateTestToken
		d.Calibrate = stub.run
		d.Logger = log.New(logs, "", 0)
	})

	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{Body: article})
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %q)", resp.StatusCode, body)
	}
	logged := logs.String()
	for _, needle := range []string{"十二之彈", "PROMPT-ECHO"} {
		if strings.Contains(logged, needle) {
			t.Fatalf("log leaked %q: %q", needle, logged)
		}
	}
	if !strings.Contains(logged, "upstream error") || !strings.Contains(logged, "provider error") {
		t.Fatalf("log lacks the error classification: %q", logged)
	}
}

// TestExpertCalibrateOversizedBodyIs413 follows the package convention for
// MaxBytesReader failures instead of reporting them as malformed JSON.
func TestExpertCalibrateOversizedBodyIs413(t *testing.T) {
	stub := &calibrateStub{content: `{"summary":"ok","suggestions":[]}`}
	env := calibrateEnv(t, calibrateTestToken, stub.run)
	resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{
		Title: strings.Repeat("a", expertCalibrateBodyLimit+1),
		Body:  "x",
	})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body %q)", resp.StatusCode, body)
	}
	var p errorPayload
	if err := json.Unmarshal(body, &p); err != nil || p.Code != "body_too_large" {
		t.Fatalf("error payload = %q (%v)", body, err)
	}
	if calls, _, _, _ := stub.snapshot(); calls != 0 {
		t.Fatalf("stub called %d times for an oversized body", calls)
	}
}

// TestExpertCalibrateEmptyObjectIsUpstreamError pins that a JSON object
// without the expected fields is a failed calibration, not a clean result.
func TestExpertCalibrateEmptyObjectIsUpstreamError(t *testing.T) {
	for _, content := range []string{`{}`, `{"error":"content policy"}`, `{"summary":"   ","suggestions":[]}`} {
		stub := &calibrateStub{content: content}
		env := calibrateEnv(t, calibrateTestToken, stub.run)
		resp, body := postExpertCalibrate(t, env, calibrateTestToken, "application/json", ExpertCalibrateInput{Body: "正文"})
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("content %q: status = %d, want 502 (body %q)", content, resp.StatusCode, body)
		}
	}
}

// TestParseExpertCalibrateRepairsTruncatedOutput pins the salvage path for a
// model reply cut off by its completion budget: completed suggestions survive,
// the incomplete tail is dropped, and a cut before any usable field still
// fails.
func TestParseExpertCalibrateRepairsTruncatedOutput(t *testing.T) {
	complete := `{"summary":"好","suggestions":[` +
		`{"severity":"high","quote":"片段","issue":"問題","fix":"改法"}]}`

	parsed, err := parseExpertCalibrateOutput(complete)
	if err != nil || parsed.Summary != "好" || len(parsed.Suggestions) != 1 {
		t.Fatalf("complete reply: %+v, %v", parsed, err)
	}

	// Cut inside the second suggestion's string value.
	truncated := `{"summary":"好","suggestions":[` +
		`{"severity":"high","quote":"片段","issue":"問題","fix":"改法"},` +
		`{"severity":"medium","quote":"第二個片段被截`
	parsed, err = parseExpertCalibrateOutput(truncated)
	if err != nil {
		t.Fatalf("truncated reply must be repaired, got %v", err)
	}
	if parsed.Summary != "好" || len(parsed.Suggestions) != 1 || parsed.Suggestions[0].Issue != "問題" {
		t.Fatalf("repaired = %+v", parsed)
	}

	// Cut right after a complete suggestion with the array still open.
	truncated = `{"summary":"好","suggestions":[` +
		`{"severity":"high","quote":"片段","issue":"問題","fix":"改法"},`
	parsed, err = parseExpertCalibrateOutput(truncated)
	if err != nil || len(parsed.Suggestions) != 1 {
		t.Fatalf("trailing-comma cut: %+v, %v", parsed, err)
	}

	// Cut inside the summary, before anything usable.
	if _, err := parseExpertCalibrateOutput(`{"summary":"被截斷的評`); err == nil {
		t.Fatal("a reply cut inside the summary must not parse")
	}
}

// TestParseExpertCalibrateToleratesRawNewlinesInStrings pins the lenient retry
// for replies that embed multi-line replacement text as literal newlines (or
// tabs) inside JSON strings — strict JSON rejects those, and the model writes
// them routinely for long Chinese paragraphs.
func TestParseExpertCalibrateToleratesRawNewlinesInStrings(t *testing.T) {
	raw := "{\"summary\":\"好\",\"suggestions\":[{\"severity\":\"high\",\"quote\":\"片段\"," +
		"\"replace\":\"第一段\n第二段\t補述\r\n第三段\",\"issue\":\"問題\",\"fix\":\"改法\"}]}"
	parsed, err := parseExpertCalibrateOutput(raw)
	if err != nil {
		t.Fatalf("raw newline inside string must parse: %v", err)
	}
	if len(parsed.Suggestions) != 1 {
		t.Fatalf("suggestions = %d", len(parsed.Suggestions))
	}
	if want := "第一段\n第二段\t補述\r\n第三段"; parsed.Suggestions[0].Replace != want {
		t.Fatalf("replace = %q, want %q", parsed.Suggestions[0].Replace, want)
	}

	// A truncated reply whose completed suggestion already contains a raw
	// newline is still salvaged.
	truncated := "{\"summary\":\"好\",\"suggestions\":[{\"severity\":\"high\",\"quote\":\"片段\"," +
		"\"replace\":\"第一段\n第二段\",\"issue\":\"問題\",\"fix\":\"改法\"},{\"severity\":\"low\",\"quote\":\"被截"
	parsed, err = parseExpertCalibrateOutput(truncated)
	if err != nil || len(parsed.Suggestions) != 1 || parsed.Suggestions[0].Replace != "第一段\n第二段" {
		t.Fatalf("truncated with raw newline: %+v, %v", parsed, err)
	}

	// Valid JSON is returned untouched by the escaper, and escaped quotes or
	// backslashes inside strings are not mistaken for structural characters.
	if fixed, n := escapeJSONStringControls(`{"a":"x\"y\\z"}`); n != 0 || fixed != `{"a":"x\"y\\z"}` {
		t.Fatalf("valid JSON rewritten: %q (n=%d)", fixed, n)
	}
	fixed := "{\"a\":\"x\"\n\"y\"}"
	if out, n := escapeJSONStringControls(fixed); n != 0 || out != fixed {
		t.Fatalf("newline outside string must not be touched: %q (n=%d)", out, n)
	}
	fixed = "{\"a\":\"x\ny\"}"
	if out, n := escapeJSONStringControls(fixed); n != 1 || out != `{"a":"x\ny"}` {
		t.Fatalf("newline inside string must be escaped: %q (n=%d)", out, n)
	}

	// The unparseable diagnostic reports shape only, never content.
	shape := calibrateOutputShape("抱歉，我無法完成\n```json\n{\"summary\":\n\"x\"\n")
	for _, needle := range []string{"fences=1", "rawctl=0", "runes="} {
		if !strings.Contains(shape, needle) {
			t.Fatalf("shape %q lacks %q", shape, needle)
		}
	}
	if strings.Contains(shape, "抱歉") || strings.Contains(shape, "summary") {
		t.Fatalf("shape leaked reply text: %q", shape)
	}
	shape = calibrateOutputShape("{\"a\":\"x\ny\"}")
	if !strings.Contains(shape, "rawctl=1") {
		t.Fatalf("shape %q lacks rawctl=1", shape)
	}
}

// TestShapeExpertSuggestionsClipsFields pins the per-field prompt budgets:
// overshooting fields are clipped (with an ellipsis), not passed through.
func TestShapeExpertSuggestionsClipsFields(t *testing.T) {
	out := shapeExpertSuggestions([]ExpertCalibrateSuggestion{{
		Severity: "HIGH",
		Quote:    strings.Repeat("引", expertCalibrateMaxQuoteRunes+50),
		Replace:  strings.Repeat("替", expertCalibrateMaxReplaceRunes+50),
		Issue:    strings.Repeat("問", expertCalibrateMaxIssueRunes+50),
		Fix:      strings.Repeat("改", expertCalibrateMaxFixRunes+50),
	}})
	if len(out) != 1 {
		t.Fatalf("suggestions = %d", len(out))
	}
	for _, tc := range []struct {
		name string
		got  string
		max  int
	}{
		{"quote", out[0].Quote, expertCalibrateMaxQuoteRunes},
		{"replace", out[0].Replace, expertCalibrateMaxReplaceRunes},
		{"issue", out[0].Issue, expertCalibrateMaxIssueRunes},
		{"fix", out[0].Fix, expertCalibrateMaxFixRunes},
	} {
		if utf8.RuneCountInString(tc.got) != tc.max || !strings.HasSuffix(tc.got, "…") {
			t.Fatalf("%s = %d runes, want clipped to %d with ellipsis", tc.name, utf8.RuneCountInString(tc.got), tc.max)
		}
	}
	if out[0].Severity != "high" {
		t.Fatalf("severity = %q", out[0].Severity)
	}
}
