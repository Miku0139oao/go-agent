package mcpserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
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

func (c *calibrateStub) run(ctx context.Context, system, user string) (string, string, error) {
	c.mu.Lock()
	c.calls++
	c.system, c.user = system, user
	if dl, ok := ctx.Deadline(); ok {
		c.deadline = time.Until(dl)
	}
	c.mu.Unlock()
	return c.content, "stub-model", c.err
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
	// The model wraps its JSON in prose and a code fence, uses mixed-case and
	// unknown severities, emits one empty suggestion, and overruns both the
	// summary length and the suggestion cap.
	var suggestions []string
	severities := []string{"HIGH", "Medium", "low", "severe"}
	for i := 0; i < 12; i++ {
		suggestions = append(suggestions, fmt.Sprintf(
			`{"severity":%q,"quote":"片段%d","issue":"問題%d","fix":"改法%d"}`,
			severities[i%len(severities)], i, i, i))
	}
	suggestions = append(suggestions, `{"severity":"high"}`)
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
	for i, s := range out.Suggestions {
		switch s.Severity {
		case "high", "medium", "low":
		default:
			t.Fatalf("suggestion %d severity = %q, want high|medium|low", i, s.Severity)
		}
	}
	if out.Suggestions[0].Quote != "片段0" || out.Suggestions[0].Issue != "問題0" || out.Suggestions[0].Fix != "改法0" {
		t.Fatalf("suggestion 0 = %+v", out.Suggestions[0])
	}

	calls, system, user, deadline := stub.snapshot()
	if calls != 1 {
		t.Fatalf("stub calls = %d, want 1", calls)
	}
	if !strings.Contains(system, "嚴格 JSON") || !strings.Contains(system, "quote 必須是原文的實際片段") {
		t.Fatalf("system prompt lost its calibration instructions: %q", system)
	}
	for _, needle := range []string{"狂三攻略", "攻略", "隊伍,刻印", "數字正確性", "十二之彈的增傷計算包含施放者本身。"} {
		if !strings.Contains(user, needle) {
			t.Fatalf("user prompt missing %q: %q", needle, user)
		}
	}
	// The upstream call must be bounded by the request context, within the
	// caller's 55 s budget.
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
