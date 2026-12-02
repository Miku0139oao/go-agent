package tui

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/tools"
)

// refURLFetchTimeout bounds one @url: fetch. The caller's context cancels it
// earlier (turn interrupt / quit).
const refURLFetchTimeout = 30 * time.Second

// newURLExtract builds the @url: fetch function for one front end. It returns
// nil when web access is disabled (nil config, web.enabled=false or
// security.network=off), so @url fails closed with a notice and never opens a
// socket. The guarded client inside WebExtractTool enforces the scheme
// allowlist, SSRF blocking, redirect revalidation, the body cap and
// redaction; its 5-minute cache lives as long as the returned function.
func newURLExtract(cfg *config.Config) func(context.Context, string) (string, error) {
	if cfg == nil || !cfg.Web.IsEnabled() || cfg.Security.NetworkOff() {
		return nil
	}
	tool := tools.NewWebExtractTool()
	if cfg.Web.MaxExtractChars > 0 {
		tool.DefaultMaxChars = cfg.Web.MaxExtractChars
	}
	return func(ctx context.Context, rawURL string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, refURLFetchTimeout)
		defer cancel()
		args, err := json.Marshal(map[string]string{"url": rawURL})
		if err != nil {
			return "", err
		}
		return tool.Execute(ctx, args)
	}
}

// containsURLRef reports whether message carries at least one @url: token.
func containsURLRef(message string) bool {
	for _, ref := range parseContextRefs(message) {
		if ref.Kind == refURL {
			return true
		}
	}
	return false
}

// newRefExpander builds the model's @-ref expander wired to the model's
// extractor. onFetch, when set, runs before each URL fetch so normal turns
// can stream the "⌛ fetching" notice.
func (m *Model) newRefExpander(onFetch func(string)) *refExpander {
	return newRefExpander(m.workDir()).withURLFetch(m.urlFetch, onFetch)
}
