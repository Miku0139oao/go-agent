package mcp

import "context"

// bearerKey carries a per-request Authorization override through the
// tool-call context.
type bearerKey struct{}

// WithBearer returns a context carrying token. HTTP transports configured
// with an Authorization header set that header from the context when present,
// so one shared MCP session can act as the current turn's user. Servers
// without a configured Authorization header and stdio transports are
// unaffected. An empty token returns ctx unchanged.
func WithBearer(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, bearerKey{}, token)
}

// BearerFromContext reports the per-request bearer token, if any.
func BearerFromContext(ctx context.Context) (string, bool) {
	tok, ok := ctx.Value(bearerKey{}).(string)
	return tok, ok && tok != ""
}
