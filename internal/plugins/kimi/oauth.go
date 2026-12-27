package kimi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// DefaultAuthBaseURL ist die Basis-URL für den Kimi-OAuth-Device-Flow (kimi.com).
	DefaultAuthBaseURL = "https://auth.kimi.com"
	// DefaultAuthBaseURLAI ist die Basis-URL für den Kimi-OAuth-Device-Flow (kimi.ai).
	DefaultAuthBaseURLAI = "https://auth.kimi.ai"
	// EnvAuthBaseURL ist der optionale .env-Schlüssel für die Kimi-OAuth-Basis-URL.
	EnvAuthBaseURL = "KIMI_OAUTH_AUTH_URL"
	// DefaultDeviceAuthPath ist der Standard-Pfad für Device-Code-Anforderungen.
	DefaultDeviceAuthPath = "/api/oauth/device_authorization"
	// DefaultTokenPath ist der Standard-Pfad für Token-Polling und Refresh.
	DefaultTokenPath = "/api/oauth/token"
	// DefaultClientID ist die Standard-OAuth-Client-ID für Kimi-Subscription-Logins.
	DefaultClientID = "17e5f671-d194-4dfb-9706-5516cb48c098"
	// EnvAccessToken ist der .env-Schlüssel für das Kimi-OAuth-Access-Token.
	EnvAccessToken = "KIMI_OAUTH_ACCESS_TOKEN"
	// EnvRefreshToken ist der .env-Schlüssel für das Kimi-OAuth-Refresh-Token.
	EnvRefreshToken = "KIMI_OAUTH_REFRESH_TOKEN"
	// EnvExpiresAt ist der .env-Schlüssel für den Ablaufzeitpunkt des Access-Tokens (Unix-Sekunden).
	EnvExpiresAt = "KIMI_OAUTH_EXPIRES_AT"
	// EnvClientID ist der optionale .env-Schlüssel für eine abweichende Kimi-OAuth-Client-ID.
	EnvClientID = "KIMI_OAUTH_CLIENT_ID"
	// EnvScopes ist der optionale .env-Schlüssel für abweichende OAuth-Scopes.
	EnvScopes = "KIMI_OAUTH_SCOPES"
	// RefreshSkew ist das Restlaufzeit-Fenster (< 60s), innerhalb dessen automatisch erneuert wird.
	RefreshSkew = 60 * time.Second
	// DeviceCodeTTL ist die Standard-Gültigkeitsdauer eines Device-Code-Logins.
	DeviceCodeTTL = 15 * time.Minute

	defaultPollInterval = 5 * time.Second
	authModeAPIKey      = "api-key"
	authModeOAuth       = "oauth"
	authModeOAuthAI     = "oauth-ai"
)

var tokenSpec = auth.EnvTokenSpec{
	AccessKey:     EnvAccessToken,
	RefreshKey:    EnvRefreshToken,
	ExpiresAtKey:  EnvExpiresAt,
	ProviderLabel: "Kimi-OAuth",
}

type deviceCodeResponse struct {
	DeviceCode              string          `json:"device_code"`
	UserCode                string          `json:"user_code"`
	VerificationURI         string          `json:"verification_uri"`
	VerificationURIComplete string          `json:"verification_uri_complete"`
	VerificationURL         string          `json:"verification_url"`
	ExpiresIn               any             `json:"expires_in"`
	Interval                any             `json:"interval"`
	Error                   json.RawMessage `json:"error"`
	ErrorDesc               string          `json:"error_description"`
}

type deviceCodeGrant struct {
	deviceCode string
	userCode   string
	verifyURL  string
	interval   time.Duration
	expiresIn  time.Duration
}

type chooseProviderStateKey struct{}

type chooseProviderState struct {
	selectedKimi bool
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

func (a *Adapter) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if a != nil && a.Sleep != nil {
		return a.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *Adapter) authHTTPClient() *http.Client {
	if a != nil && a.HTTPClient != nil {
		return a.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *Adapter) authBaseURL() string {
	if a != nil && strings.TrimSpace(a.AuthBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(a.AuthBaseURL), "/")
	}
	if cfg := a.config(); cfg != nil {
		if v := strings.TrimSpace(cfg.Env()[EnvAuthBaseURL]); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return DefaultAuthBaseURL
}

func (a *Adapter) tokenURL() string {
	if a != nil && strings.TrimSpace(a.TokenURL) != "" {
		return strings.TrimSpace(a.TokenURL)
	}
	return a.authBaseURL() + DefaultTokenPath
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
	return auth.ParseScopes(override, cfg, EnvScopes, nil)
}

func setKimiAuthMode(cfg *core.Config, mode string) error {
	if cfg == nil {
		var err error
		cfg, err = core.DefaultConfig()
		if err != nil || cfg == nil {
			return errors.New("keine Konfiguration zum Speichern des Kimi-Auth-Modus verfügbar")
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

func isKimiDomainURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || strings.HasPrefix(host, ".") {
		return false
	}
	return host == "kimi.com" || strings.HasSuffix(host, ".kimi.com") ||
		host == "kimi.ai" || strings.HasSuffix(host, ".kimi.ai")
}

func isKimiAPIURL(u *url.URL) bool {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || strings.HasPrefix(host, ".") {
		return false
	}
	return host == "kimi.com" || strings.HasSuffix(host, ".kimi.com") ||
		host == "moonshot.ai" || strings.HasSuffix(host, ".moonshot.ai") ||
		host == "moonshot.cn" || strings.HasSuffix(host, ".moonshot.cn")
}

func validateOAuthTargetURL(u *url.URL) error {
	return auth.ValidateOAuthTargetURL(u, isKimiAPIURL, "Kimi", "*.kimi.com, *.moonshot.ai oder *.moonshot.cn")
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
	if req != nil && strings.TrimSpace(req.Header.Get("Authorization")) != "" {
		return false
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return req != nil && isKimiAPIURL(req.URL)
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
	if _, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "authorization"); hasHdr {
		return false
	}
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return targetURL != nil && isKimiAPIURL(targetURL)
}

func (a *Adapter) oauthContextHash(prov llm.Provider, toks auth.EnvTokens) string {
	return llm.BuildAuthContextHash(
		prov.Name,
		prov.EffectiveAPI(),
		prov.URL,
		llm.AuthModeOAuth,
		"oauth:env",
		toks.AccessToken+"\x00"+toks.RefreshToken,
	)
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
		var expTime time.Time
		hasExp := false
		if strings.TrimSpace(toks.ExpiresAt) != "" {
			expTime, hasExp = auth.ParseExpiresAt(toks.ExpiresAt)
		} else if expUnix, ok := auth.ParseJWTExp(toks.AccessToken); ok {
			expTime = time.Unix(expUnix, 0)
			hasExp = true
		}
		return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
			AccessToken:  toks.AccessToken,
			RefreshToken: toks.RefreshToken,
			ExpiresAt:    expTime,
			HasExpiresAt: hasExp,
			Now:          a.now(),
			RefreshSkew:  RefreshSkew,
			URLValid:     urlErr == nil,
			URLReason:    urlReason,
		}, a.oauthContextHash(prov, toks))
	}
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "authorization")
}

func (a *Adapter) validateStaticToken(toks auth.EnvTokens) error {
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return errors.New("keine Kimi-OAuth-Tokens konfiguriert – bitte über den interaktiven /provider-Dialog (kimi) anmelden")
	}
	if toks.RefreshToken == "" {
		if strings.TrimSpace(toks.ExpiresAt) != "" {
			if exp, ok := auth.ParseExpiresAt(toks.ExpiresAt); ok && !exp.After(a.now()) {
				return errors.New("Kimi-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden")
			}
		} else if expUnix, ok := auth.ParseJWTExp(toks.AccessToken); ok {
			if !time.Unix(expUnix, 0).After(a.now()) {
				return errors.New("Kimi-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden")
			}
		}
	}
	return nil
}

func (a *Adapter) needsRefresh(toks auth.EnvTokens) bool {
	if toks.RefreshToken == "" {
		return false
	}
	if toks.AccessToken == "" {
		return true
	}
	if strings.TrimSpace(toks.ExpiresAt) != "" {
		return auth.TokenExpiringSoon(toks.ExpiresAt, a.now(), RefreshSkew)
	}
	if expUnix, ok := auth.ParseJWTExp(toks.AccessToken); ok {
		return time.Unix(expUnix, 0).Sub(a.now()) < RefreshSkew
	}
	return false
}

func parseDurationSeconds(v any, fallback time.Duration) time.Duration {
	switch val := v.(type) {
	case float64:
		if val > 0 {
			return time.Duration(val) * time.Second
		}
	case int:
		if val > 0 {
			return time.Duration(val) * time.Second
		}
	case int64:
		if val > 0 {
			return time.Duration(val) * time.Second
		}
	case json.Number:
		if n, err := val.Int64(); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return fallback
}
