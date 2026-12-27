package kimi

import (
	"context"
	"encoding/json"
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

func (a *Adapter) config() *core.Config {
	if a == nil {
		return (*auth.ConfigCache)(nil).Resolve(nil)
	}
	return a.cfgCache.Resolve(a.Config)
}

func (a *Adapter) resolveEffectiveConfig(client *llm.Client) *core.Config {
	var clientCfg *core.Config
	if client != nil {
		clientCfg = client.Config
	}
	if a == nil {
		return (*auth.ConfigCache)(nil).ResolveWithFallback(nil, clientCfg)
	}
	return a.cfgCache.ResolveWithFallback(a.Config, clientCfg)
}

func (a *Adapter) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Adapter) sleep(ctx context.Context, d time.Duration) error {
	var custom func(context.Context, time.Duration) error
	if a != nil {
		custom = a.Sleep
	}
	return auth.SleepContext(ctx, d, custom)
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
	var explicit string
	if a != nil {
		explicit = a.ClientID
	}
	return auth.ResolveClientID(explicit, EnvClientID, DefaultClientID, cfg)
}

func (a *Adapter) scopes(cfg *core.Config) []string {
	var override []string
	if a != nil {
		override = a.Scopes
	}
	return auth.ParseScopes(override, cfg, EnvScopes, nil)
}

func setKimiAuthMode(cfg *core.Config, mode string) error {
	return auth.SaveProviderAuthMode(cfg, PresetName, mode, "Kimi")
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
	return auth.IsSubscriptionAuthActive(
		auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg),
		resolvedKey,
		req,
		toks,
		isKimiAPIURL,
		"Authorization",
	)
}

func (a *Adapter) isOAuthMode(prov llm.Provider, cfg *core.Config, targetURL *url.URL, toks auth.EnvTokens) bool {
	_, resolvedKey := llm.ResolveProviderKey(cfg, prov)
	_, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "authorization")
	return auth.IsOAuthMode(auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg), resolvedKey != "", hasHdr, targetURL, toks, isKimiAPIURL)
}

func (a *Adapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	parsedURL, _ := url.Parse(strings.TrimSpace(prov.URL))
	if a.isOAuthMode(prov, cfg, parsedURL, toks) {
		expTime, hasExp := auth.ResolveTokenExpiry(toks, true)
		return llm.EvaluateProviderEnvOAuthReadiness(prov, toks.AccessToken, toks.RefreshToken, expTime, hasExp, a.now(), RefreshSkew, validateOAuthTargetURL(parsedURL))
	}
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "authorization")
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
