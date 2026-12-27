package gemini

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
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

var tokenSpec = auth.EnvTokenSpec{
	ProviderLabel: "Google-OAuth",
	AccessKey:     EnvAccessToken,
	RefreshKey:    EnvRefreshToken,
	ExpiresAtKey:  EnvExpiresAt,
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
	if v := auth.ReadEnvKey(cfg, EnvClientID); v != "" {
		return v
	}
	return DefaultClientID
}

func (a *Adapter) clientSecret(cfg *core.Config) string {
	if a != nil && strings.TrimSpace(a.ClientSecret) != "" {
		return strings.TrimSpace(a.ClientSecret)
	}
	return auth.ReadEnvKey(cfg, EnvClientSecret)
}

func (a *Adapter) scopes(cfg *core.Config) []string {
	var override []string
	if a != nil {
		override = a.Scopes
	}
	return auth.ParseScopes(override, cfg, EnvScopes, DefaultScopes)
}

func explicitGeminiAuthMode(prov llm.Provider, cfg *core.Config) string {
	switch auth.EffectiveAuthMode(prov.Name, prov.Extras, cfg) {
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

func isOAuthActive(prov llm.Provider, cfg *core.Config, req *http.Request, resolvedKey string, toks auth.EnvTokens) bool {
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
	if toks.AccessToken == "" && toks.RefreshToken == "" {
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

func (a *Adapter) isOAuthMode(prov llm.Provider, cfg *core.Config, targetURL *url.URL, toks auth.EnvTokens) bool {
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
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return false
	}
	return targetURL != nil && isGoogleAPIURL(targetURL)
}

func (a *Adapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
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
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "x-goog-api-key", "authorization")
}

func (a *Adapter) validateStaticToken(toks auth.EnvTokens) error {
	if toks.AccessToken == "" && toks.RefreshToken == "" {
		return errors.New("nicht bei Google angemeldet (keine Google-OAuth-Tokens gefunden) – wähle gemini-oauth im interaktiven /provider-Dialog zur Anmeldung")
	}
	if toks.RefreshToken == "" {
		if exp, ok := auth.ParseExpiresAt(toks.ExpiresAt); ok && !exp.After(a.now()) {
			return errors.New("Google-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (gemini-oauth) erneut anmelden")
		}
	}
	return nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (auth.TokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf(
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
	return auth.ExchangeFormToken(ctx, a.authHTTPClient(), a.tokenURL(), form, "Google-OAuth")
}

func (a *Adapter) exchangeAuthCode(ctx context.Context, cfg *core.Config, code, redirectURI, codeVerifier string) (auth.TokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf(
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
	return auth.ExchangeFormToken(ctx, a.authHTTPClient(), a.tokenURL(), form, "Google-OAuth")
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
		return "", fmt.Errorf("Google-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (gemini-oauth) erneut anmelden", err)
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
