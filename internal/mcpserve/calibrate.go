package mcpserve

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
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
	// expertCalibrateTimeout matches the caller's 55 s request budget; the
	// upstream call is bounded by the request context, so a hung provider can
	// never hold the handler past it.
	expertCalibrateTimeout = 55 * time.Second
	// expertCalibrateBodyLimit bounds the whole JSON request. The 20000-rune
	// article is at most 80 KB of UTF-8, so 256 KB leaves ample room for the
	// other fields.
	expertCalibrateBodyLimit = 256 << 10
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
// profile's LLM pipeline and returns the raw model text plus the model
// identifier that answered. The server owns prompt construction, JSON
// extraction and response shaping; the host owns the provider, credentials
// and model choice, so tests can substitute a stub. Nil disables the
// endpoint (503 after authentication).
type ExpertCalibrateFunc func(ctx context.Context, systemPrompt, userPrompt string) (content, model string, err error)

// expertCalibrateSystemPrompt steers the model toward concrete, quotable,
// zh-TW review notes and a strict JSON object. The parser tolerates noise
// around the object anyway, but the prompt asks for none.
const expertCalibrateSystemPrompt = `你是神魔之塔的資深攻略編輯，負責校準已認證達人撰寫的專欄文章。請逐項檢查：
1. 卡片、敵技與機制名稱是否有事實錯誤（依你的遊戲知識謹慎判斷；不確定就不要指稱錯誤）。
2. 機制解說是否正確、是否有會誤導玩家的說法。
3. 結構與可讀性（缺乏段落、重點被埋沒）。
4. 是否缺漏重要資訊（替換方案、注意事項）。
只提出具體、可改進的問題；quote 必須是原文的實際片段；每個問題都要附上 fix（建議改法）。
以繁體中文（zh-TW）輸出嚴格 JSON，格式為：
{"summary":"整體評語","suggestions":[{"severity":"high|medium|low","quote":"原文片段","issue":"問題","fix":"建議改法"}]}
severity 只能是 high、medium 或 low；沒有問題時 suggestions 可以是空陣列；summary 不超過 1200 字。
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

	start := s.now()
	ctx, cancel := context.WithTimeout(r.Context(), expertCalibrateTimeout)
	defer cancel()
	content, model, err := s.deps.Calibrate(ctx, expertCalibrateSystemPrompt, expertCalibrateUserPrompt(in))
	elapsed := s.now().Sub(start)
	if err != nil {
		// The article never enters the log: length, timing, model, outcome.
		s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s upstream error: %v", bodyRunes, elapsed.Round(time.Millisecond), model, err)
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_error", Message: "calibration failed upstream; retry later"})
		return
	}
	parsed, err := parseExpertCalibrateOutput(content)
	if err != nil {
		s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s unparseable output: %v", bodyRunes, elapsed.Round(time.Millisecond), model, err)
		writeJSONError(w, http.StatusBadGateway, errorPayload{Code: "upstream_error", Message: "calibration model returned an unusable reply; retry later"})
		return
	}
	out := ExpertCalibrateOutput{
		Summary:     clipRunes(strings.TrimSpace(parsed.Summary), expertCalibrateMaxSummaryRunes),
		Suggestions: shapeExpertSuggestions(parsed.Suggestions),
		Model:       model,
	}
	s.logger.Printf("expert-calibrate: body=%d chars elapsed=%s model=%s suggestions=%d", bodyRunes, elapsed.Round(time.Millisecond), model, len(out.Suggestions))
	writeJSON(w, out)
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
// an otherwise usable answer.
func parseExpertCalibrateOutput(content string) (parsedExpertCalibrate, error) {
	start := strings.IndexByte(content, '{')
	end := strings.LastIndexByte(content, '}')
	if start < 0 || end <= start {
		return parsedExpertCalibrate{}, errors.New("no JSON object in model output")
	}
	var parsed parsedExpertCalibrate
	if err := json.Unmarshal([]byte(content[start:end+1]), &parsed); err != nil {
		return parsedExpertCalibrate{}, err
	}
	return parsed, nil
}

// shapeExpertSuggestions normalizes severities, drops entries that carry
// neither an issue nor a fix, and caps the list at the contract's maximum.
func shapeExpertSuggestions(in []ExpertCalibrateSuggestion) []ExpertCalibrateSuggestion {
	out := make([]ExpertCalibrateSuggestion, 0, len(in))
	for _, s := range in {
		s.Severity = normalizeExpertSeverity(s.Severity)
		s.Quote = strings.TrimSpace(s.Quote)
		s.Issue = strings.TrimSpace(s.Issue)
		s.Fix = strings.TrimSpace(s.Fix)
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
