package auth

import (
	"strings"
	"time"

	"github.com/Miku0139oao/go-agent/internal/redact"
)

// Credential is one provider's stored subscription login. It is persisted as
// JSON under <home>/auth/<provider>.json with 0600 permissions and never
// written to the state database or logs.
type Credential struct {
	Provider     string    `json:"provider"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	Scopes       []string  `json:"scopes,omitempty"`
	AccountID    string    `json:"account_id,omitempty"`
	AccountEmail string    `json:"account_email,omitempty"`
	PlanType     string    `json:"plan_type,omitempty"`
	OrgID        string    `json:"organization_id,omitempty"`
	// ProjectID is the Google Cloud project provisioned for Gemini/Antigravity
	// subscription calls.
	ProjectID string `json:"project_id,omitempty"`
	// TierID is the raw Cloud Code tier returned during provisioning.
	TierID   string            `json:"tier_id,omitempty"`
	ClientID string            `json:"client_id,omitempty"`
	Extra    map[string]string `json:"extra,omitempty"`
}

// registerSecrets adds the credential's tokens to the process-wide redactor so
// they cannot leak through logs or model output, even if some code path
// formats them by mistake.
func (c *Credential) registerSecrets() {
	if c == nil {
		return
	}
	redact.RegisterSecret(strings.TrimSpace(c.AccessToken))
	redact.RegisterSecret(strings.TrimSpace(c.RefreshToken))
}

// expiresWithin reports whether the access token expires within d. A zero
// ExpiresAt is treated as unknown and therefore stale.
func (c *Credential) expiresWithin(now time.Time, d time.Duration) bool {
	if c == nil {
		return true
	}
	if c.ExpiresAt.IsZero() {
		return true
	}
	return !c.ExpiresAt.After(now.Add(d))
}
