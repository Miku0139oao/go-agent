package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Google Cloud Code constants. The provisioning API and user-info endpoint are
// shared by the Gemini CLI and Antigravity subscription flows.
const (
	defaultCloudCodeBaseURL = "https://cloudcode-pa.googleapis.com"
	googleUserInfoURL       = "https://www.googleapis.com/oauth2/v2/userinfo"
	resourceManagerURL      = "https://cloudresourcemanager.googleapis.com/v1/projects"
	geminiCLIUserAgent      = "GeminiCLI/0.1.5 (Windows; AMD64)"
	antigravityUserAgent    = "antigravity/hub/2.23.0 windows/amd64"
	antigravityVersion      = "2.23.0"
	onboardPollAttempts     = 5
)

// googleAuthorizeURL builds the Google OAuth consent URL shared by both
// Google subscription providers.
func googleAuthorizeURL(desc Descriptor, verifier, state string) string {
	q := url.Values{}
	q.Set("client_id", desc.ClientID)
	q.Set("redirect_uri", desc.RedirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(desc.Scopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("include_granted_scopes", "true")
	return desc.AuthorizeURL + "?" + q.Encode()
}

// loginGoogle runs the Google OAuth flow. Antigravity uses its fixed loopback
// callback; Gemini's built-in client only accepts the hosted code page, so its
// code is pasted into the terminal.
func loginGoogle(ctx context.Context, store *Store, desc Descriptor, opts LoginOptions) (*Credential, error) {
	verifier, err := randomBase64(32)
	if err != nil {
		return nil, err
	}
	state, err := randomBase64(32)
	if err != nil {
		return nil, err
	}
	authURL := googleAuthorizeURL(desc, verifier, state)
	fmt.Fprintf(opts.Err, "%s subscription login\n\nOpen this URL in your browser and approve access:\n\n   %s\n\n", desc.Name, authURL)
	opts.OpenBrowser(authURL)

	var code, gotState string
	if desc.Loopback {
		listener, listenErr := newLoopbackServer(desc.RedirectURI)
		if listenErr == nil {
			defer listener.close()
			fmt.Fprintf(opts.Err, "Waiting for the browser callback on %s ...\n", listener.url)
			res, err := listener.wait(ctx, state, loginCallbackWait)
			if err != nil {
				return nil, err
			}
			if res.err != nil {
				return nil, res.err
			}
			code, gotState = res.code, res.state
		} else {
			fmt.Fprintf(opts.Err, "Could not start the loopback listener (%v).\nFinish signing in, then paste the redirect URL or authorization code: ", listenErr)
			line, err := promptLine(opts.Err, opts.In, "")
			if err != nil {
				return nil, err
			}
			code, gotState = parseCodeInput(line)
			if gotState != "" && gotState != state {
				return nil, fmt.Errorf("auth: OAuth state mismatch; login aborted")
			}
		}
	} else {
		line, err := promptLine(opts.Err, opts.In, "Paste the authorization code (or the full callback URL): ")
		if err != nil {
			return nil, err
		}
		code, gotState = parseCodeInput(line)
		if gotState != "" && gotState != state {
			return nil, fmt.Errorf("auth: OAuth state mismatch; login aborted")
		}
	}
	if code == "" {
		return nil, fmt.Errorf("auth: no authorization code received")
	}

	tr, err := exchangeGoogle(ctx, store, desc, code, desc.RedirectURI, verifier)
	if err != nil {
		return nil, err
	}
	cred := newCredential(store.nowTime(), desc, tr)
	for _, warning := range store.enrichGoogleCredential(ctx, desc, cred) {
		fmt.Fprintf(opts.Err, "warning: %s\n", warning)
	}
	if err := store.Save(cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// exchangeGoogle redeems a Google authorization code with the built-in
// client's public secret.
func exchangeGoogle(ctx context.Context, store *Store, desc Descriptor, code, redirect, verifier string) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", desc.ClientID)
	form.Set("client_secret", desc.ClientSecret)
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirect)
	body, err := store.postForm(ctx, store.tokenURL(desc), form, nil)
	if err != nil {
		return nil, reauthIfInvalidGrant(err)
	}
	return decodeTokenResponse(body)
}

// refreshGoogle exchanges a Google refresh token. No scope or redirect URI is
// sent, matching the official clients.
func (s *Store) refreshGoogle(ctx context.Context, cred *Credential) (*Credential, error) {
	desc, ok := Lookup(cred.Provider)
	if !ok {
		return nil, unknownProviderError(cred.Provider)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", cred.RefreshToken)
	form.Set("client_id", valueOr(cred.ClientID, desc.ClientID))
	form.Set("client_secret", desc.ClientSecret)
	body, err := s.postForm(ctx, s.tokenURL(desc), form, nil)
	if err != nil {
		return nil, reauthIfInvalidGrant(err)
	}
	tr, err := decodeTokenResponse(body)
	if err != nil {
		return nil, err
	}
	return applyTokenResponse(s.nowTime(), cred, tr), nil
}

// --- account enrichment ----------------------------------------------------

// enrichGoogleCredential resolves the account email and a Cloud Code project.
// Failures become warnings: the credential is still saved, and Gemini can fall
// back to the AI Studio endpoint, but Antigravity needs the project.
func (s *Store) enrichGoogleCredential(ctx context.Context, desc Descriptor, cred *Credential) []string {
	var warnings []string
	if email, err := s.fetchGoogleEmail(ctx, cred.AccessToken); err != nil {
		warnings = append(warnings, "could not read the account email: "+err.Error())
	} else if email != "" {
		cred.AccountEmail = email
	}
	project, tierID, plan, err := s.provisionGoogleProject(ctx, desc, cred.AccessToken)
	if err != nil {
		warnings = append(warnings, "project provisioning failed: "+err.Error())
	} else {
		if project != "" {
			cred.ProjectID = project
		}
		if tierID != "" {
			cred.TierID = tierID
		}
		if plan != "" {
			cred.PlanType = plan
		}
	}
	if cred.ProjectID == "" {
		if desc.Name == ProviderAntigravity {
			warnings = append(warnings, "no Cloud Code project was provisioned; requests will fail until `go-agent login antigravity` succeeds")
		} else {
			warnings = append(warnings, "no Cloud Code project was provisioned; Gemini will use the AI Studio endpoint")
		}
	}
	return warnings
}

func (s *Store) fetchGoogleEmail(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.googleUserInfoURL(), nil)
	if err != nil {
		return "", fmt.Errorf("auth: build userinfo request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", geminiCLIUserAgent)
	body, err := s.do(req)
	if err != nil {
		return "", err
	}
	var info struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return "", fmt.Errorf("auth: decode userinfo: %w", err)
	}
	return strings.TrimSpace(info.Email), nil
}

// fetchResourceManagerProject finds an existing Cloud Code project when
// loadCodeAssist reports a tier without naming one. It prefers the companion
// project names the Gemini CLI creates, then "default", then the first active
// project.
func (s *Store) fetchResourceManagerProject(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.resourceManagerProjectsURL(), nil)
	if err != nil {
		return "", fmt.Errorf("auth: build projects request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", geminiCLIUserAgent)
	body, err := s.do(req)
	if err != nil {
		return "", err
	}
	var listing struct {
		Projects []struct {
			ProjectID      string `json:"projectId"`
			Name           string `json:"name"`
			LifecycleState string `json:"lifecycleState"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		return "", fmt.Errorf("auth: decode projects: %w", err)
	}
	best := ""
	bestScore := -1
	for _, project := range listing.Projects {
		if !strings.EqualFold(project.LifecycleState, "ACTIVE") || strings.TrimSpace(project.ProjectID) == "" {
			continue
		}
		haystack := strings.ToLower(project.ProjectID + " " + project.Name)
		score := 0
		switch {
		case strings.Contains(haystack, "cloud-ai-companion"),
			strings.Contains(haystack, "cloud ai companion"),
			strings.Contains(haystack, "code assist"):
			score = 2
		case strings.Contains(haystack, "default"):
			score = 1
		}
		if score > bestScore {
			best = project.ProjectID
			bestScore = score
		}
	}
	return best, nil
}

// --- Cloud Code project provisioning --------------------------------------

type cloudCodeTier struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsDefault bool   `json:"isDefault"`
}

type cloudCodeLoadResponse struct {
	Project      json.RawMessage `json:"cloudaicompanionProject"`
	CurrentTier  *cloudCodeTier  `json:"currentTier"`
	PaidTier     *cloudCodeTier  `json:"paidTier"`
	AllowedTiers []cloudCodeTier `json:"allowedTiers"`
}

type cloudCodeOnboardResponse struct {
	Done     bool            `json:"done"`
	Project  json.RawMessage `json:"cloudaicompanionProject"`
	Response *struct {
		Project json.RawMessage `json:"cloudaicompanionProject"`
	} `json:"response"`
}

// provisionGoogleProject resolves (or onboards) the Cloud Code project for an
// account. It returns the project, raw tier id and normalized plan; a missing
// project with a nil error means the account has no provisionable project.
func (s *Store) provisionGoogleProject(ctx context.Context, desc Descriptor, accessToken string) (string, string, string, error) {
	base := s.cloudCodeBase()
	headers := map[string]string{
		"Authorization": "Bearer " + accessToken,
		"User-Agent":    googleUserAgent(desc.Name),
	}
	body, err := s.postJSON(ctx, base+"/v1internal:loadCodeAssist", map[string]any{
		"metadata": googleLoadMetadata(desc.Name),
	}, headers)
	if err != nil {
		return "", "", "", err
	}
	var load cloudCodeLoadResponse
	if err := json.Unmarshal(body, &load); err != nil {
		return "", "", "", fmt.Errorf("auth: decode loadCodeAssist: %w", err)
	}
	tier := pickCloudCodeTier(load)
	plan := planFromTier(tier.ID)
	if project := parseProjectID(load.Project); project != "" {
		return project, tier.ID, plan, nil
	}
	// Accounts that already report a tier but no project usually have an
	// existing Cloud Code project that loadCodeAssist did not name; the Gemini
	// CLI flow looks it up in Cloud Resource Manager instead of onboarding
	// again. Antigravity accounts always onboard, matching the reference.
	if desc.Name != ProviderAntigravity && (load.PaidTier != nil || load.CurrentTier != nil) {
		project, err := s.fetchResourceManagerProject(ctx, accessToken)
		if err != nil {
			return "", tier.ID, plan, err
		}
		return project, tier.ID, plan, nil
	}
	if tier.ID == "" {
		tier.ID = "LEGACY"
	}

	for attempt := 0; attempt < onboardPollAttempts; attempt++ {
		body, err := s.postJSON(ctx, base+"/v1internal:onboardUser", map[string]any{
			"tierId":   tier.ID,
			"metadata": googleOnboardMetadata(desc.Name),
		}, headers)
		if err != nil {
			return "", tier.ID, plan, err
		}
		var onboard cloudCodeOnboardResponse
		if err := json.Unmarshal(body, &onboard); err != nil {
			return "", tier.ID, plan, fmt.Errorf("auth: decode onboardUser: %w", err)
		}
		if project := parseProjectID(onboard.Project); project != "" {
			return project, tier.ID, plan, nil
		}
		if onboard.Response != nil {
			if project := parseProjectID(onboard.Response.Project); project != "" {
				return project, tier.ID, plan, nil
			}
		}
		if onboard.Done {
			break
		}
		if attempt < onboardPollAttempts-1 {
			time.Sleep(2 * time.Second)
		}
	}
	return "", tier.ID, plan, nil
}

func (s *Store) cloudCodeBase() string {
	if s != nil {
		if value := strings.TrimSpace(s.cloudCodeBaseOverride); value != "" {
			return strings.TrimRight(value, "/")
		}
	}
	return defaultCloudCodeBaseURL
}

func (s *Store) googleUserInfoURL() string {
	if s != nil {
		if value := strings.TrimSpace(s.userInfoURLOverride); value != "" {
			return value
		}
	}
	return googleUserInfoURL
}

func (s *Store) resourceManagerProjectsURL() string {
	if s != nil {
		if value := strings.TrimSpace(s.resourceManagerURLOverride); value != "" {
			return value
		}
	}
	return resourceManagerURL
}

func googleUserAgent(provider Provider) string {
	if provider == ProviderAntigravity {
		return antigravityUserAgent
	}
	return geminiCLIUserAgent
}

func googleLoadMetadata(provider Provider) map[string]string {
	if provider == ProviderAntigravity {
		return map[string]string{
			"ideType":    "ANTIGRAVITY",
			"ideVersion": antigravityVersion,
			"ideName":    "antigravity",
		}
	}
	return map[string]string{
		"ideType":    "ANTIGRAVITY",
		"platform":   "PLATFORM_UNSPECIFIED",
		"pluginType": "GEMINI",
	}
}

func googleOnboardMetadata(provider Provider) map[string]string {
	return map[string]string{
		"ideType":    "ANTIGRAVITY",
		"platform":   "PLATFORM_UNSPECIFIED",
		"pluginType": "GEMINI",
	}
}

// parseProjectID accepts either a string project id or {"id": "..."}.
func parseProjectID(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return strings.TrimSpace(id)
	}
	var object struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &object); err == nil {
		return strings.TrimSpace(object.ID)
	}
	return ""
}

func pickCloudCodeTier(load cloudCodeLoadResponse) cloudCodeTier {
	if load.PaidTier != nil && strings.TrimSpace(load.PaidTier.ID) != "" {
		return *load.PaidTier
	}
	if load.CurrentTier != nil && strings.TrimSpace(load.CurrentTier.ID) != "" {
		return *load.CurrentTier
	}
	for _, tier := range load.AllowedTiers {
		if tier.IsDefault && strings.TrimSpace(tier.ID) != "" {
			return tier
		}
	}
	for _, tier := range load.AllowedTiers {
		if strings.TrimSpace(tier.ID) != "" {
			return tier
		}
	}
	return cloudCodeTier{}
}

// planFromTier normalizes provider tier ids (free-tier, g1-pro-tier, ...) into
// the short plan names the provider uses for endpoint selection.
func planFromTier(tierID string) string {
	lower := strings.ToLower(strings.TrimSpace(tierID))
	switch {
	case strings.Contains(lower, "ultra"):
		return "ultra"
	case strings.Contains(lower, "pro"):
		return "pro"
	case strings.Contains(lower, "free"):
		return "free"
	default:
		return ""
	}
}
