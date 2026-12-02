package tools

import (
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// Post-write Go syntax check. The check is deliberately in-process
// (go/parser): it never executes a host go/gofmt binary, so it works without
// a toolchain, behaves identically under sandbox.backend=docker (no host exec
// crossing the container boundary), and cannot run anything the file
// contains. It is syntax-only — no type checking — and only ever appends a
// warning to a successful write; a warning never reverts, blocks or alters
// the file.
const (
	syntaxCheckMaxBytes  = 2 << 20 // 2 MiB; larger files are skipped
	syntaxCheckMaxErrors = 3
	syntaxCheckErrorClip = 240
)

// goSyntaxWarning parses src as Go source and returns a redacted, clipped
// warning when it does not parse; "" otherwise. Non-.go paths and oversized
// sources are skipped. It never executes anything.
func goSyntaxWarning(ctx context.Context, path, src string) string {
	if !strings.EqualFold(filepath.Ext(path), ".go") || len(src) > syntaxCheckMaxBytes {
		return ""
	}
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, path, src, parser.AllErrors|parser.SkipObjectResolution)
	if err == nil {
		return ""
	}
	var lines []string
	var list scanner.ErrorList
	if errors.As(err, &list) {
		for i, entry := range list {
			if i >= syntaxCheckMaxErrors {
				break
			}
			lines = append(lines, clipSyntaxMessage(fmt.Sprintf("%s:%d:%d: %s",
				path, entry.Pos.Line, entry.Pos.Column, entry.Msg)))
		}
	} else {
		lines = append(lines, clipSyntaxMessage(path+": "+err.Error()))
	}
	var b strings.Builder
	b.WriteString("warning: Go syntax check failed (syntax only, no type check):\n")
	for _, line := range lines {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString("The file was written; nothing was reverted.\n")
	b.WriteString(syntaxCheckRecoveryHint(ctx))
	return b.String()
}

// clipSyntaxMessage redacts and truncates one parser message. Parser errors can
// quote literal source tokens, so redaction is mandatory before the message
// reaches the model or logs.
func clipSyntaxMessage(msg string) string {
	msg = redact.Redact(msg)
	if len(msg) <= syntaxCheckErrorClip {
		return msg
	}
	cut := syntaxCheckErrorClip
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "…"
}

// syntaxCheckRecoveryHint tells the model how to recover. It never claims a
// snapshot exists: the checkpoint recorder may have skipped the file (for
// example when it exceeds its per-file cap), so the wording is conditional.
func syntaxCheckRecoveryHint(ctx context.Context) string {
	if hook, _ := ctx.Value(checkpointHookKey{}).(CheckpointHook); hook != nil {
		return "A rollback checkpoint may be available for this turn; run /rollback in the TUI (or /rollback <turn_id>) to restore the pre-edit version."
	}
	return "No pre-edit checkpoint is available; fix the file or re-run the tool with corrected content."
}
