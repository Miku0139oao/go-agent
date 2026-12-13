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
	expertCalibrateMaxQuoteRunes = 120
	expertCalibrateMaxIssueRunes = 200
	expertCalibrateMaxFixRunes   = 300
	// expertCalibrateTimeout bounds the upstream completion. Measured
	// deepseek-v4.1-flash calibrations finish in 30–42 s, but provider
	// latency has been observed to blow past 55 s, so the budget is 120 s —
	// comfortably inside the caller's 150 s request timeout, which must stay
	// strictly larger so the caller hears this endpoint's classified error
	// (502 upstream_error → quota refund) rather than its own timeout. The
	// upstream call is bounded by the request context, so a hung provider can
	// never hold the handler past it.
	expertCalibrateTimeout = 120 * time.Second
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
type ExpertCalibrateSuggestion struct {
	Severity string `json:"severity"`
	Quote    string `json:"quote"`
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

// expertCalibrateSystemPrompt steers the model toward compact, concrete,
// quotable zh-TW review notes and a strict JSON object. The parser tolerates
// noise around the object anyway, but the prompt asks for none.
const expertCalibrateSystemPrompt = `你是神魔之塔的資深攻略編輯，負責校準已認證達人撰寫的專欄文章。請逐項檢查：
1. 卡片、敵技與機制名稱是否有事實錯誤（依你的遊戲知識謹慎判斷；不確定就不要指稱錯誤）。
2. 機制解說是否正確、是否有會誤導玩家的說法。
3. 結構與可讀性（缺乏段落、重點被埋沒）。
4. 是否缺漏重要資訊（替換方案、注意事項）。
只提出具體、可改進的問題；quote 必須是原文的實際片段；每個問題都要附上 fix（建議改法）。
輸出務求精簡：summary 不超過 500 字；suggestions 最多 6 筆；quote 不超過 120 字、issue 不超過 200 字、fix 不超過 300 字。
先在心中整理重點，但只輸出嚴格 JSON，格式為：
{"summary":"整體評語","suggestions":[{"severity":"high|medium|low","quote":"原文片段","issue":"問題","fix":"建議改法"}]}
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
		s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s tokens=%d/%d unparseable model output", bodyRunes, elapsed.Round(time.Millisecond), model, usage.InputTokens, usage.OutputTokens)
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
// an otherwise usable answer. A reply cut off mid-structure — the model hit
// its completion budget — is salvaged by closing the last completed
// suggestion, because a truncation should cost the tail, not the review.
func parseExpertCalibrateOutput(content string) (parsedExpertCalibrate, error) {
	start := strings.IndexByte(content, '{')
	if start >= 0 {
		if end := strings.LastIndexByte(content, '}'); end > start {
			var parsed parsedExpertCalibrate
			if err := json.Unmarshal([]byte(content[start:end+1]), &parsed); err == nil {
				return parsed, nil
			}
		}
		if parsed, ok := repairTruncatedCalibrateOutput(content[start:]); ok {
			return parsed, nil
		}
	}
	return parsedExpertCalibrate{}, errors.New("no usable JSON object in model output")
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
		var parsed parsedExpertCalibrate
		// The cut may have landed inside the suggestions array (close it), or
		// right after a complete object with the outer structure intact.
		if err := json.Unmarshal([]byte(raw[:i+1]+"]}"), &parsed); err == nil {
			return parsed, true
		}
		if err := json.Unmarshal([]byte(raw[:i+1]), &parsed); err == nil {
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
		s.Issue = clipRunes(strings.TrimSpace(s.Issue), expertCalibrateMaxIssueRunes)
		s.Fix = clipRunes(strings.TrimSpace(s.Fix), expertCalibrateMaxFixRunes)
		if s.Issue == "" && s.Fix == "" {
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
