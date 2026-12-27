package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// DefaultAuthURL ist der Standard-Anthropic-OAuth-2.0-Authorization-Endpoint für Claude Pro/Max.
	DefaultAuthURL = "https://claude.ai/oauth/authorize"
	// DefaultTokenURL ist der Standard-Anthropic-OAuth-2.0-Token-Endpoint.
	DefaultTokenURL = "https://console.anthropic.com/v1/oauth/token"
	// DefaultClientID ist die Standard-OAuth-Client-ID für Claude Pro/Max.
	DefaultClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	// EnvAccessToken ist der .env-Schlüssel für das Anthropic-OAuth-Access-Token.
	EnvAccessToken = "ANTHROPIC_OAUTH_ACCESS_TOKEN"
	// EnvRefreshToken ist der .env-Schlüssel für das Anthropic-OAuth-Refresh-Token.
	EnvRefreshToken = "ANTHROPIC_OAUTH_REFRESH_TOKEN"
	// EnvExpiresAt ist der .env-Schlüssel für den Ablaufzeitpunkt des Access-Tokens (Unix-Sekunden).
	EnvExpiresAt = "ANTHROPIC_OAUTH_EXPIRES_AT"
	// EnvClientID ist der optionale .env-Schlüssel für eine abweichende Anthropic-OAuth-Client-ID.
	EnvClientID = "ANTHROPIC_OAUTH_CLIENT_ID"
	// EnvScopes ist der optionale .env-Schlüssel für abweichende OAuth-Scopes (durch Leerzeichen oder Kommas getrennt).
	EnvScopes = "ANTHROPIC_OAUTH_SCOPES"
	// RefreshSkew ist das Restlaufzeit-Fenster (< 60s), innerhalb dessen automatisch erneuert wird.
	RefreshSkew = 60 * time.Second
	// LoginTimeout ist die maximale Wartezeit für einen interaktiven OAuth-Loopback-Login.
	LoginTimeout = 10 * time.Minute

	authModeAPIKey = "api-key"
	authModeOAuth  = "oauth"
)

// DefaultScopes sind die Standard-OAuth-Scopes für Claude Pro/Max Subscription-Auth.
var DefaultScopes = []string{
	"org:create_api_key",
	"user:profile",
	"user:inference",
}

var tokenSpec = auth.EnvTokenSpec{
	ProviderLabel: "Anthropic-OAuth",
	AccessKey:     EnvAccessToken,
	RefreshKey:    EnvRefreshToken,
	ExpiresAtKey:  EnvExpiresAt,
}

type chooseProviderStateKey struct{}

type chooseProviderState struct {
	selectedAnthropic bool
}

func (a *Adapter) rememberConfig(cfg *core.Config) {
	if a == nil || cfg == nil {
		return
	}
	a.cfgMu.Lock()
	a.observedCfg = cfg
	a.cfgMu.Unlock()
}

func (a *Adapter) config() *core.Config {
	if a != nil {
		if a.Config != nil {
			return a.Config
		}
		a.cfgMu.RLock()
		cfg := a.observedCfg
		a.cfgMu.RUnlock()
		if cfg != nil {
			return cfg
		}
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (a *Adapter) resolveEffectiveConfig(client *llm.Client) *core.Config {
	if a != nil && a.Config != nil {
		return a.Config
	}
	if client != nil && client.Config != nil {
		return client.Config
	}
	return a.config()
}

func (a *Adapter) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Adapter) effectiveLoginTimeout() time.Duration {
	if a != nil && a.loginTimeout > 0 {
		return a.loginTimeout
	}
	return LoginTimeout
}

func (a *Adapter) authHTTPClient() *http.Client {
	if a != nil && a.HTTPClient != nil {
		return a.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *Adapter) authURL() string {
	if a != nil && strings.TrimSpace(a.AuthURL) != "" {
		return strings.TrimSpace(a.AuthURL)
	}
	return DefaultAuthURL
}

func (a *Adapter) tokenURL() string {
	if a != nil && strings.TrimSpace(a.TokenURL) != "" {
		return strings.TrimSpace(a.TokenURL)
	}
	return DefaultTokenURL
}

func (a *Adapter) clientID(cfg *core.Config) string {
	if a != nil && strings.TrimSpace(a.ClientID) != "" {
		return strings.TrimSpace(a.ClientID)
	}
	if v := auth.ReadEnvKey(cfg, EnvClientID); v != "" {
		return v
	}
	return DefaultClientID
}

func (a *Adapter) scopes(cfg *core.Config) []string {
	var override []string
	if a != nil {
		override = a.Scopes
	}
	return auth.ParseScopes(override, cfg, EnvScopes, DefaultScopes)
}

func setAnthropicAuthMode(cfg *core.Config, mode string) error {
	if cfg == nil {
		var err error
		cfg, err = core.DefaultConfig()
		if err != nil || cfg == nil {
			return errors.New("keine Konfiguration zum Speichern des Anthropic-Auth-Modus verfügbar")
		}
	}
	return cfg.Save(map[string]any{
		"providers": map[string]any{
			PresetName: map[string]any{
				"extras": map[string]any{
					"auth": mode,
				},
			},
		},
	}, true)
}

func isAnthropicAPIURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || strings.HasPrefix(host, ".") {
		return false
	}
	return host == "anthropic.com" || strings.HasSuffix(host, ".anthropic.com")
}

func validateOAuthTargetURL(u *url.URL) error {
	return auth.ValidateOAuthTargetURL(u, isAnthropicAPIURL, "Anthropic", "*.anthropic.com")
}

func isSubscriptionAuthActive(prov llm.Provider, cfg *core.Config, req *http.Request, resolvedKey string, toks auth.EnvTokens) bool {
	switch auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg) {
	case authModeOAuth:
		return true
	case authModeAPIKey, "apikey", "api_key":
		return false
	}
	if strings.TrimSpace(resolvedKey) != "" {
		return false
	}
	if req != nil && (strings.TrimSpace(req.Header.Get("x-api-key")) != "" || strings.TrimSpace(req.Header.Get("Authorization")) != "") {
		return false
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return req != nil && isAnthropicAPIURL(req.URL)
}

func (a *Adapter) isOAuthMode(prov llm.Provider, cfg *core.Config, targetURL *url.URL, toks auth.EnvTokens) bool {
	switch auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg) {
	case authModeOAuth:
		return true
	case authModeAPIKey, "apikey", "api_key":
		return false
	}
	if _, resolvedKey := llm.ResolveProviderKey(cfg, prov); resolvedKey != "" {
		return false
	}
	if _, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "x-api-key", "authorization"); hasHdr {
		return false
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return targetURL != nil && isAnthropicAPIURL(targetURL)
}

func (a *Adapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	parsedURL, parseErr := url.Parse(strings.TrimSpace(prov.URL))
	if parseErr != nil {
		parsedURL = nil
	}
	if a.isOAuthMode(prov, cfg, parsedURL, toks) {
		urlErr := validateOAuthTargetURL(parsedURL)
		urlReason := ""
		if urlErr != nil {
			urlReason = urlErr.Error()
		}
		expTime, hasExp := auth.ParseExpiresAt(toks.ExpiresAt)
		hash := llm.BuildAuthContextHash(
			prov.Name,
			prov.EffectiveAPI(),
			prov.URL,
			llm.AuthModeOAuth,
			"oauth:env",
			toks.AccessToken+"\x00"+toks.RefreshToken,
		)
		return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
			AccessToken:  toks.AccessToken,
			RefreshToken: toks.RefreshToken,
			ExpiresAt:    expTime,
			HasExpiresAt: hasExp,
			Now:          a.now(),
			RefreshSkew:  RefreshSkew,
			URLValid:     urlErr == nil,
			URLReason:    urlReason,
		}, hash)
	}
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "x-api-key", "authorization")
}

func (a *Adapter) validateStaticToken(toks auth.EnvTokens) error {
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return errors.New("nicht bei Claude angemeldet (keine Anthropic-OAuth-Tokens gefunden) – wähle anthropic im interaktiven /provider-Dialog zur Anmeldung")
	}
	if toks.RefreshToken == "" {
		if exp, ok := auth.ParseExpiresAt(toks.ExpiresAt); ok && !exp.After(a.now()) {
			return errors.New("Anthropic-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (anthropic) erneut anmelden")
		}
	}
	return nil
}

func (a *Adapter) exchangeJSONToken(ctx context.Context, payload map[string]any) (auth.TokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return auth.TokenResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL(), bytes.NewReader(encoded))
	if err != nil {
		return auth.TokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := a.authHTTPClient().Do(req)
	if err != nil {
		return auth.TokenResponse{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return auth.TokenResponse{}, err
	}
	var parsed auth.TokenResponse
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode >= 400 {
		msg := auth.ParseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
		return auth.TokenResponse{}, fmt.Errorf("Anthropic-OAuth-Token-Fehler (HTTP %d): %s", resp.StatusCode, msg)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return auth.TokenResponse{}, errors.New("Anthropic-OAuth-Antwort enthält kein access_token")
	}
	return parsed, nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (auth.TokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf("keine Anthropic-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	return a.exchangeJSONToken(ctx, map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"client_id":     clientID,
	})
}

func (a *Adapter) exchangeAuthCode(ctx context.Context, cfg *core.Config, code, state, redirectURI, codeVerifier string) (auth.TokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf("keine Anthropic-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	return a.exchangeJSONToken(ctx, map[string]any{
		"grant_type":    "authorization_code",
		"code":          code,
		"state":         state,
		"client_id":     clientID,
		"redirect_uri":  redirectURI,
		"code_verifier": codeVerifier,
	})
}

func (a *Adapter) ensureFreshToken(ctx context.Context, cfg *core.Config) (string, error) {
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	if err := a.validateStaticToken(toks); err != nil {
		return "", err
	}
	if !auth.NeedsRefresh(toks, a.now(), RefreshSkew) {
		return toks.AccessToken, nil
	}

	a.authMu.Lock()
	defer a.authMu.Unlock()

	toks = auth.ReadEnvTokens(cfg, tokenSpec)
	if err := a.validateStaticToken(toks); err != nil {
		return "", err
	}
	if !auth.NeedsRefresh(toks, a.now(), RefreshSkew) {
		return toks.AccessToken, nil
	}

	res, err := a.refreshAccessToken(ctx, cfg, toks.RefreshToken)
	if err != nil {
		return "", fmt.Errorf("Anthropic-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (anthropic) erneut anmelden", err)
	}
	newRefresh := strings.TrimSpace(res.RefreshToken)
	if newRefresh == "" {
		newRefresh = toks.RefreshToken
	}
	if err := auth.SaveEnvTokens(cfg, tokenSpec, res.AccessToken, newRefresh, auth.ComputeExpiresAt(a.now(), res.ExpiresIn)); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.AccessToken), nil
}
