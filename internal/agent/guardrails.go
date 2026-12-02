package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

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
// explanatory tool result instead of executing it.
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
)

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

// iterationLimitSummaryInstruction is the no-tools wrap-up requested when the
// turn exhausts its iteration budget.
const iterationLimitSummaryInstruction = `The iteration budget for this turn is exhausted. Do not call any tools. ` +
	`Reply in the language of the user's request with a concise wrap-up: ` +
	`(1) what was completed, (2) what remains unfinished — prefix every unfinished item with [partial], ` +
	`and (3) the single next concrete step. Do not start new work.`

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
	records     map[string]*guardrailRecord
	warned      map[string]bool
	toolFails   map[string]int
	warnedTool  map[string]bool
	batches     []string
	cycleWarned bool
}

func newTurnGuardrails() *turnGuardrails {
	return &turnGuardrails{
		records:    make(map[string]*guardrailRecord),
		warned:     make(map[string]bool),
		toolFails:  make(map[string]int),
		warnedTool: make(map[string]bool),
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
	case rec.failed && rec.count >= guardrailExactBlock:
		return fmt.Sprintf("identical %s call already failed %d times with the same result; repeating it will not start working — change the command or arguments", call.Name, rec.count)
	case !rec.failed && !guardrailRepeatExempt[call.Name] && call.ReadOnly && rec.count >= guardrailNoProgressBlock:
		return fmt.Sprintf("identical %s call already returned the same unchanged result %d times; repeating it will not produce new information", call.Name, rec.count)
	}
	return ""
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
				case failed && rec.count >= guardrailExactWarn:
					g.warned[key] = true
					notes = append(notes, fmt.Sprintf("%s failed again with the same result; the identical call will not start working — change the command or arguments", call.Name))
				case !failed && call.ReadOnly && rec.count >= guardrailNoProgressWarn:
					g.warned[key] = true
					notes = append(notes, fmt.Sprintf("%s returned the identical result again; nothing changed between calls", call.Name))
				}
			}
		}

		if failed {
			g.toolFails[call.Name]++
			if g.toolFails[call.Name] >= guardrailSameToolWarn && !g.warnedTool[call.Name] {
				g.warnedTool[call.Name] = true
				notes = append(notes, fmt.Sprintf("%s has failed %d times in a row; stop and reconsider the approach before calling it again", call.Name, g.toolFails[call.Name]))
			}
			if g.toolFails[call.Name] >= guardrailSameToolHalt && halt == "" {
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
