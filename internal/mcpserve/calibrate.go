package mcpserve

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/agent"
	"github.com/Miku0139oao/go-agent/internal/llm"
)

const (
	// ExpertCalibratePath is the internal endpoint the co-located site backend
	// (tos-mcpd) calls to run one AI calibration of an expert-written article.
	// It shares the machine token with the site's internal endpoints and is
	// reachable only from wherever the listener itself is reachable.
	ExpertCalibratePath = "/internal/expert-calibrate"

	// expertCalibrateMaxBodyRunes bounds the article body, mirroring the
	// caller's contract.
	expertCalibrateMaxBodyRunes = 20000
	// expertCalibrateMaxSuggestions caps the suggestions returned to the
	// caller, whatever the model produced.
	expertCalibrateMaxSuggestions = 10
	// expertCalibrateMaxSummaryRunes keeps the summary within the contract.
	expertCalibrateMaxSummaryRunes = 1200
	// Prompt-budget limits for one suggestion (the prompt asks for these; the
	// shaper enforces them so an overshooting model cannot bloat the reply).
	expertCalibrateMaxQuoteRunes   = 120
	expertCalibrateMaxIssueRunes   = 200
	expertCalibrateMaxFixRunes     = 300
	expertCalibrateMaxReplaceRunes = 1200
	// expertCalibrateTimeout bounds the upstream calibration: the model may
	// call read-only TOS lookup tools (a few rounds) before answering. A large
	// article spends most of its time writing the final JSON (a 734-char
	// article producing five suggestions took ~93 s end to end), so the budget
	// sits below — but close to — the caller's 180 s request timeout, which
	// must stay strictly larger so the caller hears this endpoint's classified
	// error (502 upstream_error → quota refund) rather than its own timeout.
	// The upstream call is bounded by the request context, so a hung provider
	// can never hold the handler past it.
	expertCalibrateTimeout = 165 * time.Second
	// expertCalibrateBodyLimit bounds the whole JSON request. The 20000-rune
	// article is at most 80 KB of UTF-8, so 256 KB leaves ample room for the
	// other fields.
	expertCalibrateBodyLimit = 256 << 10
	// expertCalibrateConcurrency bounds simultaneous calibrations. Each is a
	// billable 55 s completion on the provider the guest turns share, so a
	// token holder — or the caller retrying its own 502s — must not be able to
	// stack them past the provider's rate budget.
	expertCalibrateConcurrency = 2
	// expertCalibrateBusyRetrySeconds is the Retry-After hint sent with 429.
	expertCalibrateBusyRetrySeconds = 5
)

// ExpertCalibrateInput is the request body of POST /internal/expert-calibrate.
type ExpertCalibrateInput struct {
	Title    string `json:"title"`
	Category string `json:"category"`
	Tags     string `json:"tags"`
	Body     string `json:"body"`
	Focus    string `json:"focus"`
}

// ExpertCalibrateSuggestion is one concrete improvement found in the article.
// Quote and Replace form a direct edit: Replace is the finished text that
// takes the place of Quote in the article body, so the editor can apply the
// suggestion in one click. Issue states the problem, Fix explains why the
// replacement is better.
type ExpertCalibrateSuggestion struct {
	Severity string `json:"severity"`
	Quote    string `json:"quote"`
	Replace  string `json:"replace"`
	Issue    string `json:"issue"`
	Fix      string `json:"fix"`
}

// ExpertCalibrateOutput is the 200 response of the calibration endpoint.
type ExpertCalibrateOutput struct {
	Summary     string                      `json:"summary"`
	Suggestions []ExpertCalibrateSuggestion `json:"suggestions"`
	Model       string                      `json:"model"`
}

// ExpertCalibrateFunc runs one one-shot calibration completion against the
// profile's LLM pipeline and returns the raw model text, the model
// identifier that answered, and the completion's token usage (for the log
// and, in the host adapter, the usage ledger). The server owns prompt
// construction, JSON extraction and response shaping; the host owns the
// provider, credentials and model choice, so tests can substitute a stub.
// Nil disables the endpoint (503 after authentication).
type ExpertCalibrateFunc func(ctx context.Context, systemPrompt, userPrompt string) (content, model string, usage llm.Usage, err error)

// expertCalibrateSystemPrompt steers the model toward grounded, directly
// applicable zh-TW review notes and a strict JSON object. The host may give
// the model read-only TOS lookup tools (cards, skills, stages, enemy skills,
// terms); the prompt tells it to verify facts with them first instead of
// guessing, and forbids placeholder text in Replace: a suggestion the editor
// cannot apply verbatim is worse than no suggestion. The parser tolerates
// noise around the object anyway, but the prompt asks for none.
const expertCalibrateSystemPrompt = `你是神魔之塔的資深攻略編輯，負責校準已認證達人撰寫的專欄文章。
如果提供了神魔之塔資料庫查詢工具（mcp_ 開頭的 tos_ 工具），核對卡片、技能、敵技、關卡或機制前先用工具查證，不要憑記憶斷定；查不到或工具結果不確定時，不要寫成斷言，寧可略過該點。
工具只用來核對文章裡實際提到的具體事實：最多查證 3 輪、總呼叫不超過 6 次（同一輪可並行查詢多個項目）；資料夠了就停止呼叫工具、直接輸出 JSON，不要把工具結果整段抄回覆。

請逐項檢查：
1. 事實錯誤：卡片、敵技與機制名稱、效果、數值是否與查到的資料一致。
2. 機制解說是否正確、是否有會誤導玩家的說法。
3. 結構與可讀性（缺乏段落、重點被埋沒、語意不清）。
4. 是否缺漏重要資訊（替換方案、注意事項、機制說明）。

只提出具體、可改進的問題；每筆建議都必須能一鍵套用：
- quote 必須是原文的實際片段，逐字照抄（不可改寫、不可加刪節號），且能在正文中明確定位。
- replace 是直接取代 quote 的最終定稿文字，會原樣寫回文章（沿用原文的 Markdown 格式與語氣）。必須是可發布的完整內容：禁止「……」「…」「（略）」「XX」「（自行補充）」等任何佔位符，也不要把建議寫成「補上…」「改為…」的指令句，直接寫出改好的文字。
- issue 是問題是什麼（一句話）；fix 是為什麼這樣改（一句話說明理由，不是重複 replace）。
若無法寫出可直接取代的定稿文字，就不要列這一筆。
輸出務求精簡：summary 不超過 500 字；suggestions 最多 6 筆；quote 不超過 120 字、replace 不超過 1200 字、issue 不超過 200 字、fix 不超過 300 字。
需要時先呼叫工具查證，最後只輸出嚴格 JSON，格式為：
{"summary":"整體評語","suggestions":[{"severity":"high|medium|low","quote":"原文片段","replace":"取代後的定稿文字","issue":"問題","fix":"修改理由"}]}
severity 只能是 high、medium 或 low；沒有問題時 suggestions 可以是空陣列。
不要輸出 JSON 以外的任何文字，不要使用 markdown code fence。`

// withInternalToken authorizes an /internal/* handler with the machine token
// shared with the co-located site backend, presented as X-Internal-Token. An
// unconfigured token fails closed: without one, any local process could run
// billable calibrations.
func (s *Server) withInternalToken(next http.HandlerFunc) http.HandlerFunc {
	want := s.deps.WebUI.InternalToken
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Internal-Token")
		if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			httpError(w, http.StatusForbidden, "forbidden", "invalid internal token")
			return
		}
		next(w, r)
	}
}

// handleExpertCalibrate runs one expert-article calibration and returns the
// shaped JSON. Failures are non-200 so the caller can refund the visitor's
// quota; a 200 always carries a real result.
func (s *Server) handleExpertCalibrate(w http.ResponseWriter, r *http.Request) {
	if s.deps.Calibrate == nil {
		writeJSONError(w, http.StatusServiceUnavailable, errorPayload{Code: "unavailable", Message: "expert calibration is not configured on this server"})
		return
	}
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, errorPayload{Code: "unsupported_media_type", Message: "Content-Type must be application/json"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, expertCalibrateBodyLimit)
	var in ExpertCalibrateInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, errorPayload{
				Code:    "body_too_large",
				Message: fmt.Sprintf("request body exceeds %d bytes", expertCalibrateBodyLimit),
			})
			return
		}
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "request body must be a JSON calibration object"})
		return
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		writeJSONError(w, http.StatusBadRequest, errorPayload{Code: "bad_request", Message: "body is required"})
		return
	}
	bodyRunes := utf8.RuneCountInString(body)
	if bodyRunes > expertCalibrateMaxBodyRunes {
		writeJSONError(w, http.StatusBadRequest, errorPayload{
			Code:    "bad_request",
			Message: fmt.Sprintf("body is %d characters; the limit is %d", bodyRunes, expertCalibrateMaxBodyRunes),
		})
		return
	}
	in.Body = body

	// One calibration per slot: these are billable 55 s completions on the
	// same provider the guest turns use, so unbounded parallelism from a
	// token holder would surface as provider rate limits on real traffic.
	select {
	case s.calibrateSlots <- struct{}{}:
		defer func() { <-s.calibrateSlots }()
	default:
		writeJSONError(w, http.StatusTooManyRequests, errorPayload{
			Code:       "rate_limited",
			Message:    "another calibration is already running; retry shortly",
			RetryAfter: expertCalibrateBusyRetrySeconds,
		})
		return
	}

	start := s.now()
	ctx, cancel := context.WithTimeout(r.Context(), expertCalibrateTimeout)
	defer cancel()
	// SIGINT/SIGTERM must end an in-flight calibration too, or a graceful
	// shutdown waits out the handler while the completion keeps billing.
	if s.deps.BaseContext != nil {
		stop := context.AfterFunc(s.deps.BaseContext, cancel)
		defer stop()
	}
	content, model, usage, err := s.deps.Calibrate(ctx, expertCalibrateSystemPrompt, expertCalibrateUserPrompt(in))
	elapsed := s.now().Sub(start)
	if err != nil {
		// The article never enters the log, and neither does the provider's
		// error text: an error body can echo the request (see
		// llm.HTTPStatusError), which would mean the article.
		s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s upstream error (%s)", bodyRunes, elapsed.Round(time.Millisecond), model, calibrateErrorKind(err))
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_error", Message: "calibration failed upstream; retry later"})
		return
	}
	parsed, err := parseExpertCalibrateOutput(content)
	if err != nil {
		s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s tokens=%d/%d unparseable model output (%s)", bodyRunes, elapsed.Round(time.Millisecond), model, usage.InputTokens, usage.OutputTokens, calibrateOutputShape(content))
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_error", Message: "calibration model returned an unusable reply; retry later"})
		return
	}
	out := ExpertCalibrateOutput{
		Summary:     clipRunes(strings.TrimSpace(parsed.Summary), expertCalibrateMaxSummaryRunes),
		Suggestions: shapeExpertSuggestions(parsed.Suggestions),
		Model:       model,
	}
	// A syntactically valid object with none of the expected fields ("{}" or
	// an error object) is a failed calibration, not a clean bill of health:
	// answer non-200 so the caller refunds the visitor's quota.
	if out.Summary == "" && len(out.Suggestions) == 0 {
		s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s tokens=%d/%d unusable empty result", bodyRunes, elapsed.Round(time.Millisecond), model, usage.InputTokens, usage.OutputTokens)
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_error", Message: "calibration model returned an empty review; retry later"})
		return
	}
	s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s tokens=%d/%d suggestions=%d", bodyRunes, elapsed.Round(time.Millisecond), model, usage.InputTokens, usage.OutputTokens, len(out.Suggestions))
	writeJSON(w, out)
}

// calibrateErrorKind classifies an upstream failure for the log without
// copying its message: provider error bodies can echo the prompt.
func calibrateErrorKind(err error) string {
	var status *llm.HTTPStatusError
	switch {
	case errors.As(err, &status):
		return "http " + strconv.Itoa(status.StatusCode)
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, agent.ErrBudgetExceeded):
		return "budget paused"
	default:
		return "provider error"
	}
}

// expertCalibrateUserPrompt renders the article as the one user message. The
// model sees the same metadata the workbench shows the editor.
func expertCalibrateUserPrompt(in ExpertCalibrateInput) string {
	var b strings.Builder
	b.WriteString("文章標題：")
	b.WriteString(strings.TrimSpace(in.Title))
	b.WriteString("\n分類：")
	b.WriteString(strings.TrimSpace(in.Category))
	b.WriteString("\n標籤：")
	b.WriteString(strings.TrimSpace(in.Tags))
	focus := strings.TrimSpace(in.Focus)
	if focus == "" {
		focus = "（使用者未指定，請涵蓋全部面向）"
	}
	b.WriteString("\n校準重點：")
	b.WriteString(focus)
	b.WriteString("\n\n正文：\n")
	b.WriteString(in.Body)
	return b.String()
}

// parsedExpertCalibrate is the JSON object extracted from the model reply.
type parsedExpertCalibrate struct {
	Summary     string                      `json:"summary"`
	Suggestions []ExpertCalibrateSuggestion `json:"suggestions"`
}

// parseExpertCalibrateOutput extracts the first { through the last } of the
// reply and parses it, so prose or code fences around the object do not fail
// an otherwise usable answer. Raw control characters inside string literals
// (models routinely write multi-line replace text with literal newlines, which
// strict JSON rejects) are escaped and the parse retried. A reply cut off
// mid-structure — the model hit its completion budget — is salvaged by closing
// the last completed suggestion, because a truncation should cost the tail,
// not the review.
func parseExpertCalibrateOutput(content string) (parsedExpertCalibrate, error) {
	start := strings.IndexByte(content, '{')
	if start >= 0 {
		tail := content[start:]
		if end := strings.LastIndexByte(tail, '}'); end > 0 {
			if parsed, ok := unmarshalCalibrateObject(tail[:end+1]); ok {
				return parsed, nil
			}
		}
		if parsed, ok := repairTruncatedCalibrateOutput(tail); ok {
			return parsed, nil
		}
	}
	return parsedExpertCalibrate{}, errors.New("no usable JSON object in model output")
}

// unmarshalCalibrateObject parses one whole JSON object strictly, then retries
// once with raw control characters inside string literals escaped.
func unmarshalCalibrateObject(candidate string) (parsedExpertCalibrate, bool) {
	var parsed parsedExpertCalibrate
	if err := json.Unmarshal([]byte(candidate), &parsed); err == nil {
		return parsed, true
	}
	fixed, escaped := escapeJSONStringControls(candidate)
	if escaped == 0 {
		return parsedExpertCalibrate{}, false
	}
	if err := json.Unmarshal([]byte(fixed), &parsed); err != nil {
		return parsedExpertCalibrate{}, false
	}
	return parsed, true
}

// escapeJSONStringControls rewrites raw control characters inside JSON string
// literals (newline, carriage return, tab and any other byte below 0x20) into
// their \n, \r, \t or \u00XX escapes, returning the rewritten text and how
// many characters were escaped. Whitespace between tokens and everything
// outside strings is left untouched, so valid JSON stays valid and the input
// is returned unchanged when nothing needed escaping.
func escapeJSONStringControls(s string) (string, int) {
	var b strings.Builder
	escaped := 0
	inString, backslash := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			b.WriteByte(c)
			continue
		}
		if backslash {
			backslash = false
			b.WriteByte(c)
			continue
		}
		switch c {
		case '\\':
			backslash = true
			b.WriteByte(c)
		case '"':
			inString = false
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
			escaped++
		case '\r':
			b.WriteString(`\r`)
			escaped++
		case '\t':
			b.WriteString(`\t`)
			escaped++
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
				escaped++
				continue
			}
			b.WriteByte(c)
		}
	}
	if escaped == 0 {
		return s, 0
	}
	return b.String(), escaped
}

// calibrateOutputShape summarizes an unparseable reply for the log without
// copying any of its text: length, brace balance, fence markers and how many
// raw control characters sit inside string literals are enough to tell a
// truncation from prose wrapping or a malformed string.
func calibrateOutputShape(content string) string {
	_, rawControls := escapeJSONStringControls(content)
	fences := strings.Count(content, "```")
	return fmt.Sprintf("runes=%d open=%d close=%d fences=%d rawctl=%d",
		utf8.RuneCountInString(content),
		strings.Count(content, "{"),
		strings.Count(content, "}"),
		fences,
		rawControls)
}

// repairTruncatedCalibrateOutput walks back from the end of a truncated reply
// to the last structurally complete object and closes the enclosing array and
// object around it, keeping the suggestions that did finish. Complete JSON is
// never touched (the caller parses strictly first), and the candidate scan is
// bounded so a pathological reply cannot spin.
func repairTruncatedCalibrateOutput(raw string) (parsedExpertCalibrate, bool) {
	const maxCandidates = 64
	tried := 0
	for i := len(raw) - 1; i > 0 && tried < maxCandidates; i-- {
		if raw[i] != '}' {
			continue
		}
		tried++
		// The cut may have landed inside the suggestions array (close it), or
		// right after a complete object with the outer structure intact.
		if parsed, ok := unmarshalCalibrateObject(raw[:i+1] + "]}"); ok {
			return parsed, true
		}
		if parsed, ok := unmarshalCalibrateObject(raw[:i+1]); ok {
			return parsed, true
		}
	}
	return parsedExpertCalibrate{}, false
}

// shapeExpertSuggestions normalizes severities, drops entries that carry
// neither an issue nor a fix, and caps the list at the contract's maximum.
func shapeExpertSuggestions(in []ExpertCalibrateSuggestion) []ExpertCalibrateSuggestion {
	out := make([]ExpertCalibrateSuggestion, 0, len(in))
	for _, s := range in {
		s.Severity = normalizeExpertSeverity(s.Severity)
		s.Quote = clipRunes(strings.TrimSpace(s.Quote), expertCalibrateMaxQuoteRunes)
		s.Replace = clipRunes(strings.TrimSpace(s.Replace), expertCalibrateMaxReplaceRunes)
		s.Issue = clipRunes(strings.TrimSpace(s.Issue), expertCalibrateMaxIssueRunes)
		s.Fix = clipRunes(strings.TrimSpace(s.Fix), expertCalibrateMaxFixRunes)
		if s.Issue == "" && s.Fix == "" && s.Replace == "" {
			continue
		}
		out = append(out, s)
		if len(out) == expertCalibrateMaxSuggestions {
			break
		}
	}
	return out
}

func normalizeExpertSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "high", "medium", "low":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "medium"
	}
}

// clipRunes truncates s to at most n runes, marking the cut with an ellipsis.
func clipRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
