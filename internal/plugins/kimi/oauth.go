package kimi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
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

func (a *Adapter) exchangeFormToken(ctx context.Context, httpClient *http.Client, form url.Values) (tokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return tokenResponse{}, err
	}
	var parsed tokenResponse
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode >= 400 {
		msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
		return tokenResponse{}, fmt.Errorf("Kimi-OAuth-Token-Fehler (HTTP %d): %s", resp.StatusCode, msg)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return tokenResponse{}, errors.New("Kimi-OAuth-Antwort enthält kein access_token")
	}
	return parsed, nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (tokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	return a.exchangeFormToken(ctx, a.authHTTPClient(), form)
}

func (a *Adapter) ensureFreshToken(ctx context.Context, cfg *core.Config) (string, error) {
	toks := readTokensFromEnv(cfg)
	if err := a.validateStaticToken(toks); err != nil {
		return "", err
	}
	if !a.needsRefresh(toks) {
		return toks.accessToken, nil
	}

	a.authMu.Lock()
	defer a.authMu.Unlock()

	toks = readTokensFromEnv(cfg)
	if err := a.validateStaticToken(toks); err != nil {
		return "", err
	}
	if !a.needsRefresh(toks) {
		return toks.accessToken, nil
	}

	res, err := a.refreshAccessToken(ctx, cfg, toks.refreshToken)
	if err != nil {
		return "", fmt.Errorf("Kimi-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (kimi) erneut anmelden", err)
	}
	newRefresh := strings.TrimSpace(res.RefreshToken)
	if newRefresh == "" {
		newRefresh = toks.refreshToken
	}
	if err := saveTokens(cfg, res.AccessToken, newRefresh, a.computeExpiresAt(res.ExpiresIn)); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.AccessToken), nil
}

func (a *Adapter) requestDeviceCode(ctx context.Context, cfg *core.Config, httpClient *http.Client) (deviceCodeGrant, error) {
	return a.requestDeviceCodeWithBase(ctx, cfg, httpClient, a.authBaseURL())
}

func (a *Adapter) requestDeviceCodeWithBase(ctx context.Context, cfg *core.Config, httpClient *http.Client, baseURL string) (deviceCodeGrant, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = a.authHTTPClient()
	}
	clientID := a.clientID(cfg)
	if clientID == "" {
		return deviceCodeGrant{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	if scopes := a.scopes(cfg); len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, func() string {
		if u := strings.TrimSpace(a.DeviceURL); u != "" {
			return u
		}
		return baseURL + DefaultDeviceAuthPath
	}(), strings.NewReader(form.Encode()))
	if err != nil {
		return deviceCodeGrant{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return deviceCodeGrant{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return deviceCodeGrant{}, err
	}

	var parsed deviceCodeResponse
	unmarshalErr := json.Unmarshal(raw, &parsed)
	if resp.StatusCode >= 400 {
		msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
		return deviceCodeGrant{}, fmt.Errorf("Device-Code-Anfrage fehlgeschlagen (HTTP %d): %s", resp.StatusCode, msg)
	}
	if unmarshalErr != nil {
		return deviceCodeGrant{}, fmt.Errorf("Device-Code-Antwort ungültig: %w", unmarshalErr)
	}

	deviceCode := strings.TrimSpace(parsed.DeviceCode)
	userCode := strings.TrimSpace(parsed.UserCode)
	verifyURL := strings.TrimSpace(parsed.VerificationURIComplete)
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(parsed.VerificationURI)
	}
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(parsed.VerificationURL)
	}
	if verifyURL == "" {
		verifyURL = baseURL + "/activate"
	}
	if deviceCode == "" || userCode == "" {
		return deviceCodeGrant{}, errors.New("Device-Code-Antwort unvollständig")
	}

	return deviceCodeGrant{
		deviceCode: deviceCode,
		userCode:   userCode,
		verifyURL:  verifyURL,
		interval:   parseDurationSeconds(parsed.Interval, defaultPollInterval),
		expiresIn:  parseDurationSeconds(parsed.ExpiresIn, DeviceCodeTTL),
	}, nil
}

func (a *Adapter) pollDeviceToken(ctx context.Context, cfg *core.Config, httpClient *http.Client, deviceCode string, interval time.Duration) (tokenResponse, error) {
	return a.pollDeviceTokenWithBase(ctx, cfg, httpClient, a.authBaseURL(), deviceCode, interval)
}

func (a *Adapter) pollDeviceTokenWithBase(ctx context.Context, cfg *core.Config, httpClient *http.Client, baseURL string, deviceCode string, interval time.Duration) (tokenResponse, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = a.authHTTPClient()
	}
	if interval <= 0 {
		interval = defaultPollInterval
	}
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf("keine Kimi-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	form.Set("device_code", deviceCode)
	form.Set("client_id", clientID)
	encodedForm := form.Encode()
	tokenEndpoint := func() string {
		if u := strings.TrimSpace(a.TokenURL); u != "" {
			return u
		}
		return baseURL + DefaultTokenPath
	}()

	for {
		if err := a.sleep(ctx, interval); err != nil {
			return tokenResponse{}, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(encodedForm))
		if err != nil {
			return tokenResponse{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return tokenResponse{}, ctx.Err()
			}
			return tokenResponse{}, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return tokenResponse{}, readErr
		}

		var parsed tokenResponse
		_ = json.Unmarshal(raw, &parsed)

		errCode := strings.ToLower(extractOAuthErrorCode(parsed.Error))
		switch errCode {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			interval += 5 * time.Second
			continue
		}
		if resp.StatusCode >= 400 {
			msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
			return tokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen (HTTP %d): %s", resp.StatusCode, msg)
		}
		if errCode != "" {
			msg := parseOAuthErrorMessage(parsed.Error, parsed.ErrorDesc, raw)
			return tokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen: %s", msg)
		}
		if strings.TrimSpace(parsed.AccessToken) == "" {
			return tokenResponse{}, errors.New("Device-Login-Antwort enthält kein access_token")
		}
		return parsed, nil
	}
}

func (a *Adapter) wrapInputRun(call *core.Call, next func() error) error {
	if call == nil || call.Context == nil || len(call.Args) == 0 {
		return next()
	}
	state, _ := call.Context.Value(chooseProviderStateKey{}).(*chooseProviderState)
	if state == nil {
		return next()
	}
	box, ok := call.Args[0].(*extensions.Box)
	if !ok || box == nil {
		return next()
	}
	if box.Label == "Provider" {
		err := next()
		if err == nil {
			if s, ok := call.Result.(string); ok && strings.EqualFold(strings.TrimSpace(s), PresetName) {
				state.selectedKimi = true
			}
		}
		return err
	}
	if state.selectedKimi && strings.HasPrefix(box.Label, "API Key (") {
		call.SetResult("")
		return nil
	}
	return next()
}

func (a *Adapter) wrapChooseProvider(call *core.Call, next func() error) error {
	if call == nil {
		return next()
	}
	origCtx := call.Context
	if origCtx == nil {
		origCtx = context.Background()
	}

	var cfg *core.Config
	var hooks *core.HookRegistry
	var ui *core.UI
	if len(call.Args) > 1 {
		cfg, _ = call.Args[1].(*core.Config)
	}
	if len(call.Args) > 2 {
		hooks, _ = call.Args[2].(*core.HookRegistry)
	}
	if len(call.Args) > 3 {
		ui, _ = call.Args[3].(*core.UI)
	}
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}

	if !extensions.Asking(origCtx, hooks, ui) {
		return next()
	}

	state := &chooseProviderState{}
	call.Context = context.WithValue(origCtx, chooseProviderStateKey{}, state)
	err := next()
	call.Context = origCtx
	if err != nil {
		return err
	}
	if call.Err != nil {
		return call.Err
	}

	chosen, _ := call.Result.(string)
	if !strings.EqualFold(strings.TrimSpace(chosen), PresetName) {
		return nil
	}

	if a.Config != nil {
		cfg = a.Config
	} else if cfg != nil {
		a.rememberConfig(cfg)
	} else {
		cfg = a.config()
	}
	if !extensions.Asking(origCtx, hooks, ui) {
		return nil
	}

	return a.handleChooseProvider(origCtx, call, cfg, hooks, ui)
}

func (a *Adapter) handleChooseProvider(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	curMode := effectiveAuthMode(prov, cfg)
	if curMode == "" {
		toks := readTokensFromEnv(cfg)
		if strings.TrimSpace(core.Resolve(prov.EffectiveKey())) == "" && (toks.accessToken != "" || toks.refreshToken != "") {
			curMode = authModeOAuth
		} else {
			curMode = authModeAPIKey
		}
	}

	modeBox := extensions.NewBox()
	modeBox.Label = "Kimi Auth"
	modeBox.Note = "Authentifizierungsmethode für Kimi wählen"
	modeBox.Choices = []extensions.Choice{
		{
			Value:       authModeAPIKey,
			Label:       "API-Key",
			Description: "Kimi / Moonshot API-Key ($KIMI_API_KEY)",
			Current:     curMode != authModeOAuth,
		},
		{
			Value:       authModeOAuth,
			Label:       "Kimi-Subscription-OAuth (kimi.com)",
			Description: "Kimi Subscription (OAuth Device-Code Login via auth.kimi.com)",
			Current:     curMode == authModeOAuth && a.authBaseURL() != DefaultAuthBaseURLAI,
		},
		{
			Value:       authModeOAuthAI,
			Label:       "Kimi-Subscription-OAuth (kimi.ai)",
			Description: "Kimi Code (OAuth Device-Code Login via auth.kimi.ai)",
			Current:     curMode == authModeOAuth && a.authBaseURL() == DefaultAuthBaseURLAI,
		},
	}

	selectedMode, cancelled, dlgErr := extensions.RunDialog(ctx, hooks, ui, modeBox)
	if dlgErr != nil {
		return dlgErr
	}
	if cancelled || strings.TrimSpace(selectedMode) == "" {
		call.SetResult("")
		return nil
	}

	switch strings.ToLower(strings.TrimSpace(selectedMode)) {
	case authModeAPIKey, "api_key", "apikey":
		return a.handleAPIKeyAuth(ctx, call, cfg, hooks, ui, prov)
	case authModeOAuth, "kimi-subscription-oauth", "subscription":
		return a.handleDeviceLogin(ctx, call, cfg, hooks, ui, DefaultAuthBaseURL)
	case authModeOAuthAI:
		return a.handleDeviceLogin(ctx, call, cfg, hooks, ui, DefaultAuthBaseURLAI)
	default:
		call.SetResult("")
		return nil
	}
}

func (a *Adapter) handleAPIKeyAuth(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, prov llm.Provider) error {
	keyExpr := prov.EffectiveKey()
	if keyExpr == "" {
		keyExpr = "$KIMI_API_KEY"
	}
	keyDisplay := keyExpr
	if !strings.HasPrefix(keyExpr, "$") {
		keyDisplay = "configured"
	}
	resolved := keyExpr
	envName := "KIMI_API_KEY"
	if strings.HasPrefix(keyExpr, "$") {
		resolved = core.Resolve(keyExpr)
		envName = keyExpr[1:]
	}

	if resolved != "" {
		actBox := extensions.NewBox()
		actBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		actBox.Choices = []extensions.Choice{
			{Value: "use", Label: "use", Description: fmt.Sprintf("Use existing key (%s)", keyDisplay)},
			{Value: "change", Label: "change", Description: "Enter a new API key"},
		}
		act, actCancelled, actErr := extensions.RunDialog(ctx, hooks, ui, actBox)
		if actErr != nil {
			return actErr
		}
		if actCancelled {
			call.SetResult("")
			return nil
		}
		if strings.EqualFold(strings.TrimSpace(act), "change") {
			secBox := extensions.NewBox()
			secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
			secBox.Secret = true
			newKey, secCancelled, secErr := extensions.RunDialog(ctx, hooks, ui, secBox)
			if secErr != nil {
				return secErr
			}
			if secCancelled {
				call.SetResult("")
				return nil
			}
			if strings.TrimSpace(newKey) != "" {
				if err := cfg.SetEnv(envName, newKey); err != nil {
					return err
				}
				if !strings.HasPrefix(keyExpr, "$") {
					_ = cfg.Save(map[string]any{"providers": map[string]any{PresetName: map[string]any{"key": "$" + envName}}}, true)
				}
			}
		}
	} else {
		secBox := extensions.NewBox()
		secBox.Label = fmt.Sprintf("API Key (%s)", keyDisplay)
		secBox.Secret = true
		newKey, secCancelled, secErr := extensions.RunDialog(ctx, hooks, ui, secBox)
		if secErr != nil {
			return secErr
		}
		if secCancelled {
			call.SetResult("")
			return nil
		}
		if strings.TrimSpace(newKey) != "" {
			if err := cfg.SetEnv(envName, newKey); err != nil {
				return err
			}
		}
	}

	return setKimiAuthMode(cfg, authModeAPIKey)
}

func formatTTL(d time.Duration) string {
	if d <= 0 {
		d = DeviceCodeTTL
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.Round(time.Second).String()
}

func (a *Adapter) handleDeviceLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, targetAuthBaseURL string) error {
	toks := readTokensFromEnv(cfg)
	if toks.accessToken != "" || toks.refreshToken != "" {
		choiceBox := extensions.NewBox()
		choiceBox.Label = "Kimi Subscription OAuth Login"
		choiceBox.Note = core.SanitizeTerminalText("Bestehender Kimi-OAuth-Login gefunden")
		choiceBox.Choices = []extensions.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: "Mit neuem Device-Code anmelden"},
		}
		act, cancelled, dlgErr := extensions.RunDialog(ctx, hooks, ui, choiceBox)
		if dlgErr != nil {
			return dlgErr
		}
		if cancelled {
			call.SetResult("")
			return nil
		}
		switch strings.ToLower(strings.TrimSpace(act)) {
		case "", "keep", "use":
			return setKimiAuthMode(cfg, authModeOAuth)
		}
	}

	httpClient := a.authHTTPClient()
	baseURL := strings.TrimSpace(targetAuthBaseURL)
	if a != nil && strings.TrimSpace(a.AuthBaseURL) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(a.AuthBaseURL), "/")
	} else if baseURL == "" {
		baseURL = a.authBaseURL()
	}
	grant, err := a.requestDeviceCodeWithBase(ctx, cfg, httpClient, baseURL)
	if err != nil {
		return fmt.Errorf("Kimi-Device-Code-Anfrage fehlgeschlagen: %s", core.SanitizeTerminalText(err.Error()))
	}

	safeURL := core.SanitizeTerminalText(grant.verifyURL)
	safeCode := core.SanitizeTerminalText(grant.userCode)
	ttlLabel := formatTTL(grant.expiresIn)

	if ui != nil {
		ui.Write(fmt.Sprintf("Kimi-OAuth-Anmeldung im Browser öffnen:\n%s (Code: %s)\n", safeURL, safeCode), core.WriteOptions{})
	}

	box := extensions.NewBox()
	box.Label = "Kimi Device Login"
	box.KeysOnly = true
	box.Note = core.SanitizeTerminalText(fmt.Sprintf(
		"Öffne %s und gib Code %s ein (gültig %s). Warte auf Anmeldung (Esc zum Abbrechen)...",
		safeURL, safeCode, ttlLabel,
	))

	pollCtx, pollCancel := context.WithTimeout(ctx, grant.expiresIn)
	defer pollCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	pollDone := make(chan struct{})
	var (
		loginTok tokenResponse
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(pollDone)
		tok, err := a.pollDeviceTokenWithBase(pollCtx, cfg, httpClient, baseURL, grant.deviceCode, grant.interval)
		if err != nil {
			loginErr = err
			dialogCancel()
			return
		}
		loginTok = tok
		loginOK = true
		dialogCancel()
	}()

	_, cancelled, dlgErr := extensions.RunDialog(dialogCtx, hooks, ui, box)
	pollCancel()
	<-pollDone

	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		if err := saveTokens(cfg, loginTok.AccessToken, loginTok.RefreshToken, a.computeExpiresAt(loginTok.ExpiresIn)); err != nil {
			return err
		}
		if strings.TrimSpace(targetAuthBaseURL) != "" {
			if err := cfg.SetEnv(EnvAuthBaseURL, targetAuthBaseURL); err != nil {
				return err
			}
		}
		return setKimiAuthMode(cfg, authModeOAuth)
	}
	if dlgErr != nil && !errors.Is(dlgErr, context.Canceled) && !errors.Is(dlgErr, context.DeadlineExceeded) {
		return dlgErr
	}
	if loginErr != nil {
		if errors.Is(loginErr, context.Canceled) && ctx.Err() == nil {
			call.SetResult("")
			return nil
		}
		if errors.Is(loginErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("Kimi-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Geräte-Anmeldung")
		}
		return fmt.Errorf("Kimi-OAuth-Login fehlgeschlagen: %s", core.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Kimi-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Geräte-Anmeldung")
	}
	return nil
}
