package kimi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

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
	maxOAuthErrorLen    = 300
)

type oauthTokens struct {
	accessToken  string
	refreshToken string
	expiresAt    string
}

type tokenResponse struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	ExpiresIn    int64           `json:"expires_in"`
	TokenType    string          `json:"token_type"`
	Error        json.RawMessage `json:"error"`
	ErrorDesc    string          `json:"error_description"`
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

func (a *Adapter) deviceAuthURL() string {
	if a != nil && strings.TrimSpace(a.DeviceURL) != "" {
		return strings.TrimSpace(a.DeviceURL)
	}
	return a.authBaseURL() + DefaultDeviceAuthPath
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
	if v := readEnvKey(cfg, EnvClientID); v != "" {
		return v
	}
	return DefaultClientID
}

func (a *Adapter) scopes(cfg *core.Config) []string {
	if a != nil && len(a.Scopes) > 0 {
		out := make([]string, 0, len(a.Scopes))
		for _, s := range a.Scopes {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if raw := readEnvKey(cfg, EnvScopes); raw != "" {
		fields := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})
		if len(fields) > 0 {
			return fields
		}
	}
	return nil
}

func readEnvKey(cfg *core.Config, key string) string {
	if cfg != nil {
		if v := strings.TrimSpace(cfg.Env()[key]); v != "" {
			return v
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

func readTokensFromEnv(cfg *core.Config) oauthTokens {
	var t oauthTokens
	if cfg != nil {
		envMap := cfg.Env()
		t.accessToken = strings.TrimSpace(envMap[EnvAccessToken])
		t.refreshToken = strings.TrimSpace(envMap[EnvRefreshToken])
		t.expiresAt = strings.TrimSpace(envMap[EnvExpiresAt])
	}
	if t.accessToken == "" {
		t.accessToken = strings.TrimSpace(os.Getenv(EnvAccessToken))
	}
	if t.refreshToken == "" {
		t.refreshToken = strings.TrimSpace(os.Getenv(EnvRefreshToken))
	}
	if t.expiresAt == "" {
		t.expiresAt = strings.TrimSpace(os.Getenv(EnvExpiresAt))
	}
	return t
}

func saveTokens(cfg *core.Config, accessToken, refreshToken string, expiresAt time.Time) error {
	if cfg == nil {
		var err error
		cfg, err = core.DefaultConfig()
		if err != nil || cfg == nil {
			return errors.New("keine Konfiguration zum Speichern der Kimi-OAuth-Tokens verfügbar")
		}
	}
	if trimmed := strings.TrimSpace(accessToken); trimmed != "" {
		if err := cfg.SetEnv(EnvAccessToken, trimmed); err != nil {
			return err
		}
	}
	if trimmed := strings.TrimSpace(refreshToken); trimmed != "" {
		if err := cfg.SetEnv(EnvRefreshToken, trimmed); err != nil {
			return err
		}
	}
	if !expiresAt.IsZero() {
		if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(expiresAt.Unix(), 10)); err != nil {
			return err
		}
	}
	return nil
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

func effectiveAuthMode(prov llm.Provider, cfg *core.Config) string {
	if prov.Extras != nil {
		if auth, ok := prov.Extras["auth"].(string); ok && strings.TrimSpace(auth) != "" {
			return strings.ToLower(strings.TrimSpace(auth))
		}
	}
	if cfg != nil && strings.TrimSpace(prov.Name) != "" {
		if v, ok := cfg.Get("providers", prov.Name, "extras", "auth"); ok {
			if auth, ok := v.(string); ok && strings.TrimSpace(auth) != "" {
				return strings.ToLower(strings.TrimSpace(auth))
			}
		}
	}
	return ""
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
	if isKimiAPIURL(u) {
		return nil
	}
	target := "<leer>"
	if u != nil {
		raw := strings.TrimSpace(u.String())
		if u.Scheme != "" || u.Host != "" {
			target = core.SanitizeTerminalText(u.Scheme + "://" + u.Host)
		} else if raw != "" {
			target = core.SanitizeTerminalText(raw)
		}
	}
	return fmt.Errorf("Kimi-OAuth-Subscription-Token darf aus Sicherheitsgründen nur an HTTPS-Endpoints unter *.kimi.com, *.moonshot.ai oder *.moonshot.cn gesendet werden (Ziel: %s) – bitte Ziel-URL prüfen oder auf API-Key-Auth wechseln", target)
}

func isSubscriptionAuthActive(prov llm.Provider, cfg *core.Config, req *http.Request, resolvedKey string, toks oauthTokens) bool {
	switch effectiveAuthMode(prov, cfg) {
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
	if toks.accessToken == "" && toks.refreshToken == "" {
		return false
	}
	return req != nil && isKimiAPIURL(req.URL)
}

func (a *Adapter) isOAuthMode(prov llm.Provider, cfg *core.Config, targetURL *url.URL, toks oauthTokens) bool {
	switch effectiveAuthMode(prov, cfg) {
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
	if toks.accessToken == "" && toks.refreshToken == "" {
		return false
	}
	return targetURL != nil && isKimiAPIURL(targetURL)
}

func (a *Adapter) oauthContextHash(prov llm.Provider, toks oauthTokens) string {
	return llm.BuildAuthContextHash(
		prov.Name,
		prov.EffectiveAPI(),
		prov.URL,
		llm.AuthModeOAuth,
		"oauth:env",
		toks.accessToken+"\x00"+toks.refreshToken,
	)
}

func (a *Adapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	toks := readTokensFromEnv(cfg)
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
		if strings.TrimSpace(toks.expiresAt) != "" {
			expTime, hasExp = parseExpiresAt(toks.expiresAt)
		} else if expUnix, ok := parseJWTExp(toks.accessToken); ok {
			expTime = time.Unix(expUnix, 0)
			hasExp = true
		}
		return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
			AccessToken:  toks.accessToken,
			RefreshToken: toks.refreshToken,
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

func parseExpiresAt(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil && n > 0 {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n), true
		}
		return time.Unix(n, 0), true
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func parseJWTExp(token string) (int64, bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return 0, false
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadRaw, &claims); err != nil || claims == nil {
		return 0, false
	}
	switch v := claims["exp"].(type) {
	case float64:
		if v > 0 {
			return int64(v), true
		}
	case int64:
		if v > 0 {
			return v, true
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

// TokenExpiringSoon meldet true, wenn der hinterlegte Ablaufzeitpunkt fehlt,
// nicht parsebar ist, weniger als skew in der Zukunft liegt oder bereits abgelaufen ist.
func TokenExpiringSoon(expiresAtRaw string, now time.Time, skew time.Duration) bool {
	exp, ok := parseExpiresAt(expiresAtRaw)
	if !ok {
		return true
	}
	return exp.Sub(now) < skew
}

func (a *Adapter) validateStaticToken(toks oauthTokens) error {
	if toks.accessToken == "" && toks.refreshToken == "" {
		return errors.New("nicht bei Kimi angemeldet (keine Kimi-OAuth-Tokens gefunden) – wähle kimi → Kimi-Subscription-OAuth im interaktiven /provider-Dialog zur Anmeldung")
	}
	if toks.refreshToken == "" {
		if exp, ok := parseExpiresAt(toks.expiresAt); ok && !exp.After(a.now()) {
			return errors.New("Kimi-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden")
		}
		if strings.TrimSpace(toks.expiresAt) == "" {
			if expUnix, ok := parseJWTExp(toks.accessToken); ok && !time.Unix(expUnix, 0).After(a.now()) {
				return errors.New("Kimi-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden")
			}
		}
	}
	return nil
}

func (a *Adapter) needsRefresh(toks oauthTokens) bool {
	if toks.refreshToken == "" {
		return false
	}
	if toks.accessToken == "" {
		return true
	}
	if strings.TrimSpace(toks.expiresAt) != "" {
		return TokenExpiringSoon(toks.expiresAt, a.now(), RefreshSkew)
	}
	if expUnix, ok := parseJWTExp(toks.accessToken); ok {
		return time.Unix(expUnix, 0).Sub(a.now()) < RefreshSkew
	}
	return false
}

func (a *Adapter) computeExpiresAt(expiresIn int64) time.Time {
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return a.now().Add(time.Duration(expiresIn) * time.Second)
}

func truncateOAuthErrorText(raw string) string {
	clean := core.SanitizeTerminalText(strings.TrimSpace(raw))
	runes := []rune(clean)
	if len(runes) > maxOAuthErrorLen {
		return string(runes[:maxOAuthErrorLen]) + "…"
	}
	return clean
}

func extractOAuthErrorCode(rawErr json.RawMessage) string {
	if len(rawErr) == 0 {
		return ""
	}
	var errStr string
	if err := json.Unmarshal(rawErr, &errStr); err == nil && strings.TrimSpace(errStr) != "" {
		return strings.TrimSpace(errStr)
	}
	var errObj struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rawErr, &errObj); err == nil {
		if c := strings.TrimSpace(errObj.Code); c != "" {
			return c
		}
		if t := strings.TrimSpace(errObj.Type); t != "" {
			return t
		}
		if m := strings.TrimSpace(errObj.Message); m != "" {
			return m
		}
	}
	return ""
}

func parseOAuthErrorMessage(rawErr json.RawMessage, errDesc string, raw []byte) string {
	if desc := strings.TrimSpace(errDesc); desc != "" {
		return truncateOAuthErrorText(desc)
	}
	if code := extractOAuthErrorCode(rawErr); code != "" {
		return truncateOAuthErrorText(code)
	}
	return truncateOAuthErrorText(string(raw))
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
