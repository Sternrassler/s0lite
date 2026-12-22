package gemini

import (
	"context"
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
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// DefaultAuthURL ist der Standard-Google-OAuth-2.0-Authorization-Endpoint.
	DefaultAuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	// DefaultTokenURL ist der Standard-Google-OAuth-2.0-Token-Endpoint.
	DefaultTokenURL = "https://oauth2.googleapis.com/token"
	// DefaultClientID ist bewusst leer, da Google für den Desktop-PKCE-Flow eine
	// registrierte OAuth-Client-ID erfordert (konfigurierbar über GOOGLE_OAUTH_CLIENT_ID
	// und für Desktop-Clients ggf. GOOGLE_OAUTH_CLIENT_SECRET bzw. Adapter.ClientID / Adapter.ClientSecret).
	DefaultClientID = ""
	// EnvAccessToken ist der .env-Schlüssel für das Google-OAuth-Access-Token.
	EnvAccessToken = "GOOGLE_OAUTH_ACCESS_TOKEN"
	// EnvRefreshToken ist der .env-Schlüssel für das Google-OAuth-Refresh-Token.
	EnvRefreshToken = "GOOGLE_OAUTH_REFRESH_TOKEN"
	// EnvExpiresAt ist der .env-Schlüssel für den Ablaufzeitpunkt des Access-Tokens (Unix-Sekunden).
	EnvExpiresAt = "GOOGLE_OAUTH_EXPIRES_AT"
	// EnvClientID ist der .env-Schlüssel für die registrierte Google-OAuth-Client-ID.
	EnvClientID = "GOOGLE_OAUTH_CLIENT_ID"
	// EnvClientSecret ist der optionale .env-Schlüssel für ein Google-OAuth-Client-Secret.
	EnvClientSecret = "GOOGLE_OAUTH_CLIENT_SECRET"
	// EnvScopes ist der optionale .env-Schlüssel für abweichende OAuth-Scopes (durch Leerzeichen oder Kommas getrennt).
	EnvScopes = "GOOGLE_OAUTH_SCOPES"
	// RefreshSkew ist das Restlaufzeit-Fenster (< 60s), innerhalb dessen automatisch erneuert wird.
	RefreshSkew = 60 * time.Second
	// LoginTimeout ist die maximale Wartezeit für einen interaktiven OAuth-Loopback-Login.
	LoginTimeout = 10 * time.Minute
)

// DefaultScopes sind die Standard-OAuth-Scopes für die Google Gemini API.
// Nach dem Least-Privilege-Prinzip werden gezielte Generative-Language-Scopes statt
// des breiten cloud-platform-Scopes angefordert; bei Bedarf können abweichende Scopes
// über Adapter.Scopes oder GOOGLE_OAUTH_SCOPES konfiguriert werden.
var DefaultScopes = []string{
	"https://www.googleapis.com/auth/generative-language.retriever",
}

type oauthTokens struct {
	accessToken  string
	refreshToken string
	expiresAt    string
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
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
	if v := readEnvKey(cfg, EnvClientID); v != "" {
		return v
	}
	return DefaultClientID
}

func (a *Adapter) clientSecret(cfg *core.Config) string {
	if a != nil && strings.TrimSpace(a.ClientSecret) != "" {
		return strings.TrimSpace(a.ClientSecret)
	}
	return readEnvKey(cfg, EnvClientSecret)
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
	return append([]string(nil), DefaultScopes...)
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
			return errors.New("keine Konfiguration zum Speichern der Google-OAuth-Tokens verfügbar")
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

func explicitGeminiAuthMode(prov llm.Provider, cfg *core.Config) string {
	switch effectiveAuthMode(prov, cfg) {
	case "oauth":
		return "oauth"
	case "api-key", "apikey", "api_key":
		return "api-key"
	}
	if strings.EqualFold(strings.TrimSpace(prov.Name), OAuthPresetName) {
		return "oauth"
	}
	return ""
}

func isGoogleAPIURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return host == "googleapis.com" || strings.HasSuffix(host, ".googleapis.com")
}

func isOAuthActive(prov llm.Provider, cfg *core.Config, req *http.Request, resolvedKey string, toks oauthTokens) bool {
	switch explicitGeminiAuthMode(prov, cfg) {
	case "oauth":
		return true
	case "api-key":
		return false
	}
	if strings.TrimSpace(resolvedKey) != "" {
		return false
	}
	if req != nil && (strings.TrimSpace(req.Header.Get("x-goog-api-key")) != "" || strings.TrimSpace(req.Header.Get("Authorization")) != "") {
		return false
	}
	if toks.accessToken == "" && toks.refreshToken == "" {
		return false
	}
	return req != nil && isGoogleAPIURL(req.URL)
}

func validateGeminiOAuthURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("Gemini-Provider-URL darf nicht leer sein")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
		return errors.New("ungültige Gemini-OAuth-Ziel-URL")
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return errors.New("ungültiges Schema für Gemini-OAuth-Ziel-URL")
	}
	return nil
}

func (a *Adapter) isOAuthMode(prov llm.Provider, cfg *core.Config, targetURL *url.URL, toks oauthTokens) bool {
	switch explicitGeminiAuthMode(prov, cfg) {
	case "oauth":
		return true
	case "api-key":
		return false
	}
	if _, resolvedKey := llm.ResolveProviderKey(cfg, prov); resolvedKey != "" {
		return false
	}
	if _, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "x-goog-api-key", "authorization"); hasHdr {
		return false
	}
	if toks.accessToken == "" && toks.refreshToken == "" {
		return false
	}
	return targetURL != nil && isGoogleAPIURL(targetURL)
}

func (a *Adapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	toks := readTokensFromEnv(cfg)
	parsedURL, parseErr := url.Parse(strings.TrimSpace(prov.URL))
	if parseErr != nil {
		parsedURL = nil
	}
	if a.isOAuthMode(prov, cfg, parsedURL, toks) {
		urlErr := validateGeminiOAuthURL(prov.URL)
		urlReason := ""
		if urlErr != nil {
			urlReason = urlErr.Error()
		}
		expTime, hasExp := parseExpiresAt(toks.expiresAt)
		hash := llm.BuildAuthContextHash(
			prov.Name,
			prov.EffectiveAPI(),
			prov.URL,
			llm.AuthModeOAuth,
			"oauth:env",
			toks.accessToken+"\x00"+toks.refreshToken,
		)
		return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
			AccessToken:  toks.accessToken,
			RefreshToken: toks.refreshToken,
			ExpiresAt:    expTime,
			HasExpiresAt: hasExp,
			Now:          a.now(),
			RefreshSkew:  RefreshSkew,
			URLValid:     urlErr == nil,
			URLReason:    urlReason,
		}, hash)
	}
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "x-goog-api-key", "authorization")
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
		return errors.New("nicht bei Google angemeldet (keine Google-OAuth-Tokens gefunden) – wähle gemini-oauth im interaktiven /provider-Dialog zur Anmeldung")
	}
	if toks.refreshToken == "" {
		if exp, ok := parseExpiresAt(toks.expiresAt); ok && !exp.After(a.now()) {
			return errors.New("Google-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (gemini-oauth) erneut anmelden")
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
	return TokenExpiringSoon(toks.expiresAt, a.now(), RefreshSkew)
}

func (a *Adapter) computeExpiresAt(expiresIn int64) time.Time {
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return a.now().Add(time.Duration(expiresIn) * time.Second)
}

func (a *Adapter) exchangeFormToken(ctx context.Context, form url.Values) (tokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := a.authHTTPClient().Do(req)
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
		msg := strings.TrimSpace(parsed.ErrorDesc)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Error)
		}
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return tokenResponse{}, fmt.Errorf("Google-OAuth-Token-Fehler (HTTP %d): %s", resp.StatusCode, core.SanitizeTerminalText(msg))
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return tokenResponse{}, errors.New("Google-OAuth-Antwort enthält kein access_token")
	}
	return parsed, nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (tokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf(
			"keine Google-OAuth-Client-ID konfiguriert – bitte %s (und für Desktop-Clients ggf. %s) in .env oder der Umgebung setzen",
			EnvClientID, EnvClientSecret,
		)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	if secret := a.clientSecret(cfg); secret != "" {
		form.Set("client_secret", secret)
	}
	return a.exchangeFormToken(ctx, form)
}

func (a *Adapter) exchangeAuthCode(ctx context.Context, cfg *core.Config, code, redirectURI, codeVerifier string) (tokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf(
			"keine Google-OAuth-Client-ID konfiguriert – bitte %s (und für Desktop-Clients ggf. %s) in .env oder der Umgebung setzen",
			EnvClientID, EnvClientSecret,
		)
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", codeVerifier)
	if secret := a.clientSecret(cfg); secret != "" {
		form.Set("client_secret", secret)
	}
	return a.exchangeFormToken(ctx, form)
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
		return "", fmt.Errorf("Google-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (gemini-oauth) erneut anmelden", err)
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
