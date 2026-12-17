//go:build tos

// Minimal live-progress rendering for the Discord gateway (spec Q20=c).
//
// The router's live message is operator-grade: tool names, argument summaries
// and steering lines. On a public server that trace is noise (and leaks what
// the model is doing into a community channel). live_style: minimal keeps the
// streamed answer tail — the part users care about — and replaces everything
// above the separator with one humanized progress line.
//
// The transform sits at the adapter boundary (SendTextReturningID/EditText), so
// the router keeps building the detailed body; only what Discord displays
// changes.
package gateway

import (
	"strings"
)

// liveViewSeparator is the rule the router draws between its process record
// and the streamed answer tail (router.renderLocked).
const liveViewSeparator = "\n\n──────────────\n"

// tosToolLabels maps known tool names to zh-TW progress labels. Unknown names
// fall back to a heuristic in tosToolLabel.
var tosToolLabels = map[string]string{
	"tos_search":            "查資料",
	"tos_get_card":          "查卡片",
	"tos_get_skill":         "查技能",
	"tos_get_stage":         "查關卡",
	"tos_list_stages":       "查關卡列表",
	"tos_enemy_skills":      "查敵技",
	"tos_counters":          "查解盾",
	"tos_find_cards_by_tag": "查功能卡",
	"tos_extreme_rank":      "查極限排行",
	"tos_render_image":      "生成攻略圖",
}

// minimalLiveText rewrites one live-progress body into its public form:
//
//	⏳ 查詢中 · 12s
//	🔎 查卡片、查解盾
//	👀 已收到補充：換個角度 · 會併入本次回答
//
//	──────────────
//	<streamed answer tail, unchanged>
//
// Bodies that are not live progress (plain notices, final answers) pass
// through untouched.
func minimalLiveText(text string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	head, tail := text, ""
	if i := strings.Index(text, liveViewSeparator); i >= 0 {
		head = text[:i]
		tail = text[i+len(liveViewSeparator):]
	}
	lines := strings.Split(head, "\n")
	if len(lines) == 0 {
		return text
	}
	first := strings.TrimSpace(lines[0])

	var status string
	finished := false
	switch {
	case strings.HasPrefix(first, "🧠 thinking · "):
		status = "⏳ 查詢中 · " + strings.TrimPrefix(first, "🧠 thinking · ")
	case strings.HasPrefix(first, "⚙️ working · "):
		status = "⏳ 查詢中" + liveWorkingSuffix(first)
	case strings.HasPrefix(first, "✅ done · "):
		status = "✅ 完成" + liveDoneSuffix(first)
		finished = true
	case strings.HasPrefix(first, "✗ failed · "):
		status = "✗ 失敗 · " + strings.TrimPrefix(first, "✗ failed · ")
		finished = true
	default:
		return text
	}

	labels := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	more := false
	steer := ""
	for _, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "… +") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "↪ steer · "); ok {
			// The router's detailed steer trace. Minimal keeps only the
			// newest steer, as a plain receipt line (and only while the turn
			// is still running — a finished record saying "will be folded in"
			// would be stale).
			if rest = strings.TrimSpace(rest); rest != "" {
				steer = rest
			}
			continue
		}
		name := liveToolName(line)
		if name == "" {
			continue
		}
		label := tosToolLabel(name)
		if seen[label] {
			continue
		}
		seen[label] = true
		if len(labels) < 3 {
			labels = append(labels, label)
		} else {
			more = true
		}
	}
	if len(labels) > 0 {
		line := "🔎 " + strings.Join(labels, "、")
		if more {
			line += "…"
		}
		status += "\n" + line
	}
	if steer != "" && !finished {
		status += "\n👀 已收到補充：" + steer + " · 會併入本次回答"
	}
	if strings.TrimSpace(tail) != "" {
		status += liveViewSeparator + tail
	}
	return status
}

// liveWorkingSuffix extracts " · <duration>" from the working header.
func liveWorkingSuffix(line string) string {
	parts := strings.Split(line, " · ")
	if len(parts) >= 2 {
		return " · " + strings.TrimSpace(parts[1])
	}
	return ""
}

// liveDoneSuffix extracts the elapsed time from the done header
// ("✅ done · N tools · 1.2s" or "✅ done · 1.2s").
func liveDoneSuffix(line string) string {
	parts := strings.Split(line, " · ")
	if len(parts) < 2 {
		return ""
	}
	last := strings.TrimSpace(parts[len(parts)-1])
	if strings.Contains(last, "tool") && len(parts) >= 3 {
		last = strings.TrimSpace(parts[len(parts)-2])
	}
	return " · " + last
}

// liveToolName parses a rendered tool line's name:
//
//	🔧 search_files · `…` …
//	✓ terminal · `go test` (1.2s)
func liveToolName(line string) string {
	for _, glyph := range []string{"🔧 ", "✓ ", "✗ "} {
		if !strings.HasPrefix(line, glyph) {
			continue
		}
		rest := strings.TrimPrefix(line, glyph)
		if i := strings.Index(rest, " · "); i >= 0 {
			rest = rest[:i]
		}
		return strings.TrimSpace(rest)
	}
	return ""
}

// tosToolLabel turns a tool name into a short zh-TW progress label.
func tosToolLabel(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndex(n, "__"); i >= 0 {
		n = n[i+2:]
	}
	if label, ok := tosToolLabels[n]; ok {
		return label
	}
	switch {
	case strings.Contains(n, "tos_"):
		return "查資料"
	case strings.Contains(n, "search") || strings.Contains(n, "grep") || strings.Contains(n, "find"):
		return "搜尋資料"
	case strings.Contains(n, "read") || strings.Contains(n, "fetch") || strings.Contains(n, "web"):
		return "讀取資料"
	case strings.Contains(n, "terminal") || strings.Contains(n, "exec") || strings.Contains(n, "bash"):
		return "執行工具"
	case strings.Contains(n, "write") || strings.Contains(n, "edit"):
		return "整理資料"
	case strings.Contains(n, "task") || strings.Contains(n, "agent") || strings.Contains(n, "skill"):
		return "分析中"
	default:
		return "處理中"
	}
}
