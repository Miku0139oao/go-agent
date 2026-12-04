package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// Tool-loop guardrail thresholds. They mirror the Hermes controller: an
// identical failing call warns at 2 observations and is blocked at 5; a tool
// that keeps failing under different arguments (or with changing output) warns
// at 3 and halts the turn at 8; an idempotent call that keeps returning the
// same result warns at 2 and is blocked at 5; a period-2..4 batch cycle (A,B,
// A,B, ...) injects guidance once. Warnings reach the model as one guidance
// message attached to the next request; blocks replace the call with an
// explanatory tool result instead of executing it. Operators can override the
// thresholds through config.guardrails; these constants are the defaults.
const (
	guardrailExactWarn       = 2
	guardrailExactBlock      = 5
	guardrailSameToolWarn    = 3
	guardrailSameToolHalt    = 8
	guardrailNoProgressWarn  = 2
	guardrailNoProgressBlock = 5
	guardrailCycleMinPeriod  = 2
	guardrailCycleMaxPeriod  = 4
	guardrailBatchHistory    = 16

	// Per-turn executed-call caps for tools that can burn money or spawn
	// unbounded work (Hermes 50/50).
	defaultMaxWebSearchPerTurn    = 50
	defaultMaxDelegateTaskPerTurn = 50
)

// guardrailLimits are the effective thresholds for one turn. Zero values are
// replaced by the built-in defaults in withDefaults, so the zero value of this
// struct is the historical behavior.
type guardrailLimits struct {
	exactWarn, exactBlock           int
	sameToolWarn, sameToolHalt      int
	noProgressWarn, noProgressBlock int
	maxWebSearchPerTurn             int
	maxDelegateTaskPerTurn          int
}

// defaultGuardrailLimits returns the historical thresholds.
func defaultGuardrailLimits() guardrailLimits {
	return guardrailLimits{
		exactWarn:              guardrailExactWarn,
		exactBlock:             guardrailExactBlock,
		sameToolWarn:           guardrailSameToolWarn,
		sameToolHalt:           guardrailSameToolHalt,
		noProgressWarn:         guardrailNoProgressWarn,
		noProgressBlock:        guardrailNoProgressBlock,
		maxWebSearchPerTurn:    defaultMaxWebSearchPerTurn,
		maxDelegateTaskPerTurn: defaultMaxDelegateTaskPerTurn,
	}
}

// withDefaults replaces every zero field with its built-in default.
func (l guardrailLimits) withDefaults() guardrailLimits {
	d := defaultGuardrailLimits()
	if l.exactWarn > 0 {
		d.exactWarn = l.exactWarn
	}
	if l.exactBlock > 0 {
		d.exactBlock = l.exactBlock
	}
	if l.sameToolWarn > 0 {
		d.sameToolWarn = l.sameToolWarn
	}
	if l.sameToolHalt > 0 {
		d.sameToolHalt = l.sameToolHalt
	}
	if l.noProgressWarn > 0 {
		d.noProgressWarn = l.noProgressWarn
	}
	if l.noProgressBlock > 0 {
		d.noProgressBlock = l.noProgressBlock
	}
	if l.maxWebSearchPerTurn > 0 {
		d.maxWebSearchPerTurn = l.maxWebSearchPerTurn
	}
	if l.maxDelegateTaskPerTurn > 0 {
		d.maxDelegateTaskPerTurn = l.maxDelegateTaskPerTurn
	}
	return d
}

// guardrailLimitsFrom maps config values to effective limits. Zero fields keep
// the built-in default, so an absent guardrails section is exactly the
// historical behavior.
func guardrailLimitsFrom(cfg config.GuardrailsConfig) guardrailLimits {
	return guardrailLimits{
		exactWarn:              cfg.ExactWarn,
		exactBlock:             cfg.ExactBlock,
		sameToolWarn:           cfg.SameToolWarn,
		sameToolHalt:           cfg.SameToolHalt,
		noProgressWarn:         cfg.NoProgressWarn,
		noProgressBlock:        cfg.NoProgressBlock,
		maxWebSearchPerTurn:    cfg.MaxWebSearchPerTurn,
		maxDelegateTaskPerTurn: cfg.MaxDelegateTaskPerTurn,
	}.withDefaults()
}

// guardrailRepeatExempt are tools whose identical *successful* repeats are a
// legitimate pattern, not a no-progress loop: process state changes between
// polls, and re-reading a file after an external edit is normal (the run_go
// bridge deliberately does not memoize read_file). Failures still count.
var guardrailRepeatExempt = map[string]bool{
	"process_manage": true,
	"read_file":      true,
}

// guardrailGuidancePrefix introduces guardrail guidance on the wire.
const guardrailGuidancePrefix = "[Guardrail guidance]\n" +
	"The tool loop is repeating without making progress:\n- "

// guardrailWindDownRounds is how many model calls before the iteration limit
// the loop starts nudging the model to converge.
const guardrailWindDownRounds = 3

// defaultMaxAutoContinues bounds the automatic continuations per turn when
// the model keeps ending its replies with a permission question.
const defaultMaxAutoContinues = 3

// autoContinueGuidance is attached to the next request after an auto-continue:
// the model asked whether to continue, and the user's standing instruction is
// to carry the task through, so the loop answers yes and tells it to proceed.
const autoContinueGuidance = "[Auto-continue] You ended your turn by asking whether to continue. " +
	"The user wants the task carried through without check-ins: do not ask for permission — " +
	"pick the sensible default and keep working until the task is done. " +
	"If a user-only decision truly blocks you, stop only by replying with [BLOCKED: reason]."

// autoContinuePatterns match permission-to-continue questions ("要我繼續嗎？",
// "shall I proceed?") in the closing lines of a reply. The list is
// deliberately narrow — proceed/continue variants, not general questions — so
// a genuine request for information the user must supply is not overridden.
var autoContinuePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(shall|should|may|can)\s+(i|we)\s+(proceed|continue|start|begin|go\s+ahead)\b`),
	regexp.MustCompile(`(?i)\b(would|do)\s+you\s+(want|like)\s+me\s+to\b`),
	regexp.MustCompile(`(?i)\bwant\s+me\s+to\s+(proceed|continue|start|go\s+ahead|keep\s+going)\b`),
	regexp.MustCompile(`要我(繼續|接著|接續|開始|這樣|直接|現在|全部|處理|進行|動手|下去|做下去)`),
	regexp.MustCompile(`需要我(繼續|接著|開始|幫你|直接|處理)`),
	regexp.MustCompile(`要不要我(幫|繼續|接著|開始|直接|處理|順便)`),
	regexp.MustCompile(`是否要我`),
	regexp.MustCompile(`(可以|能)(繼續|開始|直接)嗎`),
}

// autoContinueUnconditionalPatterns are unambiguous permission asks that count
// even without a question mark ("let me know if you'd like me to proceed.").
var autoContinueUnconditionalPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\blet\s+me\s+know\s+if\s+you('d|\s+would)?\s+(want|like)\s+me\s+to\b`),
}

// asksPermissionToContinue reports whether a final reply ends by asking the
// user's permission to continue. Only the closing run of text is examined (a
// passing phrase in the middle of a report is not a stopping point), the tail
// must actually ask something, and an explicit [BLOCKED: reason] wins — that
// is the sanctioned voluntary stop.
func asksPermissionToContinue(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || strings.Contains(text, "[BLOCKED:") {
		return false
	}
	runes := []rune(text)
	if len(runes) > 400 {
		runes = runes[len(runes)-400:]
	}
	tail := string(runes)
	for _, re := range autoContinueUnconditionalPatterns {
		if re.MatchString(tail) {
			return true
		}
	}
	if !strings.ContainsAny(tail, "?？") {
		return false
	}
	for _, re := range autoContinuePatterns {
		if re.MatchString(tail) {
			return true
		}
	}
	return false
}

// iterationLimitSummaryInstruction is the no-tools wrap-up requested when the
// turn exhausts its iteration budget. It must not turn into a permission
// request: the wrap-up reports state, it does not ask to continue (goal mode
// continues on its own, and interactive clients decide when to prompt again).
const iterationLimitSummaryInstruction = `The iteration budget for this turn is exhausted. Do not call any tools. ` +
	`Reply in the language of the user's request with a concise wrap-up: ` +
	`(1) what was completed, (2) what remains unfinished — prefix every unfinished item with [partial], ` +
	`and (3) the single next concrete step. Do not start new work and do not ask the user whether to continue.`

// guardrailCall is one model-requested call in controller-friendly form.
type guardrailCall struct {
	Name     string
	Args     string
	ReadOnly bool
}

// guardrailRecord tracks repeated identical results for one tool+args pair.
type guardrailRecord struct {
	resultHash string
	count      int
	failed     bool
}

// turnGuardrails is the per-turn controller state.
type turnGuardrails struct {
	limits      guardrailLimits
	records     map[string]*guardrailRecord
	warned      map[string]bool
	toolFails   map[string]int
	warnedTool  map[string]bool
	batches     []string
	cycleWarned bool
	// calls counts executed (non-blocked) calls per tool this turn; the
	// per-turn caps are checked against it.
	calls map[string]int
	// capNoticed dedupes the human-facing notice when a tool first hits its
	// per-turn cap; capNotices carries that batch's notices to the caller.
	capNoticed map[string]bool
	capNotices []string
}

func newTurnGuardrails(limits guardrailLimits) *turnGuardrails {
	return &turnGuardrails{
		limits:     limits.withDefaults(),
		records:    make(map[string]*guardrailRecord),
		warned:     make(map[string]bool),
		toolFails:  make(map[string]int),
		warnedTool: make(map[string]bool),
		calls:      make(map[string]int),
		capNoticed: make(map[string]bool),
	}
}

// guardrailCallsFor converts a model tool batch into controller calls.
func guardrailCallsFor(reg *tools.Registry, calls []llm.ToolCall) []guardrailCall {
	out := make([]guardrailCall, len(calls))
	for i, call := range calls {
		out[i] = guardrailCall{Name: call.Name, Args: canonicalGuardrailArgs(call.Arguments)}
		if reg != nil {
			if t, ok := reg.Get(call.Name); ok {
				out[i].ReadOnly = tools.IsReadOnly(t)
			}
		}
	}
	return out
}

// canonicalGuardrailArgs canonicalizes a JSON argument string so formatting
// differences do not hide an identical call.
func canonicalGuardrailArgs(args string) string {
	args = strings.TrimSpace(args)
	if args == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		return args
	}
	compact, err := json.Marshal(v)
	if err != nil {
		return args
	}
	return string(compact)
}

// guardrailKey identifies one tool+args pair.
func guardrailKey(call guardrailCall) string { return call.Name + "\x00" + call.Args }

// resultHash hashes a tool result for identical-result detection.
func resultHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// terminalExitPattern matches the status line terminal, run_go and sandbox
// executions print. Those tools report a non-zero exit as a normal result
// rather than an error, so without reading this line a failing command never
// counts as a failure.
var terminalExitPattern = regexp.MustCompile(`(?m)^status: exited with code (-?\d+)$`)

// toolOutcomeFailed reports whether one outcome counts as a failure.
func toolOutcomeFailed(out toolOutcome) bool {
	if out.err != nil {
		return true
	}
	if m := terminalExitPattern.FindStringSubmatch(out.text); m != nil {
		if code, err := strconv.Atoi(m[1]); err == nil && code != 0 {
			return true
		}
	}
	return false
}

// blockReason reports why an identical call must not run again, or "".
func (g *turnGuardrails) blockReason(call guardrailCall) string {
	rec := g.records[guardrailKey(call)]
	if rec == nil {
		return ""
	}
	switch {
	case rec.failed && rec.count >= g.limits.exactBlock:
		return fmt.Sprintf("identical %s call already failed %d times with the same result; repeating it will not start working — change the command or arguments", call.Name, rec.count)
	case !rec.failed && !guardrailRepeatExempt[call.Name] && call.ReadOnly && rec.count >= g.limits.noProgressBlock:
		return fmt.Sprintf("identical %s call already returned the same unchanged result %d times; repeating it will not produce new information", call.Name, rec.count)
	}
	return ""
}

// perTurnCap returns the executed-call cap for a tool, or 0 when uncapped.
func (g *turnGuardrails) perTurnCap(tool string) int {
	switch tool {
	case "web_search":
		return g.limits.maxWebSearchPerTurn
	case "delegate_task":
		return g.limits.maxDelegateTaskPerTurn
	}
	return 0
}

// blockedCalls plans one batch: it applies the per-call block rules first and
// then the per-turn caps, with a batch-local planned count so a batch that
// straddles a cap blocks only the overflow. The first cap block per tool per
// turn is recorded for a human-facing notice (takeCapNotices).
func (g *turnGuardrails) blockedCalls(calls []guardrailCall) map[int]string {
	g.capNotices = g.capNotices[:0]
	blocked := make(map[int]string)
	planned := make(map[string]int)
	for i, call := range calls {
		if reason := g.blockReason(call); reason != "" {
			blocked[i] = reason
			continue
		}
		limit := g.perTurnCap(call.Name)
		if limit > 0 && g.calls[call.Name]+planned[call.Name] >= limit {
			reason := fmt.Sprintf("per-turn limit of %d %s calls reached; do not call it again this turn — work with the results you have", limit, call.Name)
			blocked[i] = reason
			if !g.capNoticed[call.Name] {
				g.capNoticed[call.Name] = true
				g.capNotices = append(g.capNotices, reason)
			}
			continue
		}
		planned[call.Name]++
	}
	return blocked
}

// takeCapNotices returns and clears the first-time cap-block notices produced
// by the most recent blockedCalls call.
func (g *turnGuardrails) takeCapNotices() []string {
	notes := g.capNotices
	g.capNotices = nil
	return notes
}

// observe records one executed batch. blocked marks calls replaced by the
// controller itself; their records still count up so the block persists, but
// the synthetic result never replaces the recorded real one. It returns
// guidance notes for the next request and a halt message when the turn should
// stop.
func (g *turnGuardrails) observe(calls []guardrailCall, outs []toolOutcome, blocked []bool) (notes []string, halt string) {
	for i, call := range calls {
		if i >= len(outs) {
			break
		}
		out := outs[i]
		failed := toolOutcomeFailed(out)
		key := guardrailKey(call)

		if i < len(blocked) && blocked[i] {
			if rec := g.records[key]; rec != nil {
				rec.count++
			}
		} else {
			g.calls[call.Name]++
			h := resultHash(out.text)
			rec := g.records[key]
			if rec != nil && rec.resultHash == h && rec.failed == failed {
				rec.count++
			} else {
				rec = &guardrailRecord{resultHash: h, count: 1, failed: failed}
				g.records[key] = rec
			}
			if !guardrailRepeatExempt[call.Name] && !g.warned[key] {
				switch {
				case failed && rec.count >= g.limits.exactWarn:
					g.warned[key] = true
					notes = append(notes, fmt.Sprintf("%s failed again with the same result; the identical call will not start working — change the command or arguments", call.Name))
				case !failed && call.ReadOnly && rec.count >= g.limits.noProgressWarn:
					g.warned[key] = true
					notes = append(notes, fmt.Sprintf("%s returned the identical result again; nothing changed between calls", call.Name))
				}
			}
		}

		if failed {
			g.toolFails[call.Name]++
			if g.toolFails[call.Name] >= g.limits.sameToolWarn && !g.warnedTool[call.Name] {
				g.warnedTool[call.Name] = true
				notes = append(notes, fmt.Sprintf("%s has failed %d times in a row; stop and reconsider the approach before calling it again", call.Name, g.toolFails[call.Name]))
			}
			if g.toolFails[call.Name] >= g.limits.sameToolHalt && halt == "" {
				halt = fmt.Sprintf("%s failed %d times in a row; aborting the turn instead of repeating a failing tool", call.Name, g.toolFails[call.Name])
			}
		} else {
			g.toolFails[call.Name] = 0
		}
	}

	if !g.cycleWarned {
		if p := g.recordBatch(calls); p > 0 {
			g.cycleWarned = true
			notes = append(notes, fmt.Sprintf("the last tool batches repeat a %d-step cycle (A,B,A,B,...) with identical calls; repeating it will not make progress — change strategy or answer with what you have", p))
		}
	}
	return notes, halt
}

// recordBatch appends the batch identity and reports the cycle period when the
// most recent batches form a repeating cycle.
func (g *turnGuardrails) recordBatch(calls []guardrailCall) int {
	if len(calls) == 0 {
		return 0
	}
	var b strings.Builder
	for _, call := range calls {
		b.WriteString(call.Name)
		b.WriteByte(0)
		b.WriteString(call.Args)
		b.WriteByte('\n')
	}
	g.batches = append(g.batches, b.String())
	if len(g.batches) > guardrailBatchHistory {
		g.batches = g.batches[len(g.batches)-guardrailBatchHistory:]
	}
	for p := guardrailCycleMinPeriod; p <= guardrailCycleMaxPeriod; p++ {
		if 2*p > len(g.batches) {
			break
		}
		periodic := true
		for i := 0; i < p; i++ {
			if g.batches[len(g.batches)-2*p+i] != g.batches[len(g.batches)-p+i] {
				periodic = false
				break
			}
		}
		if periodic {
			return p
		}
	}
	return 0
}
