package gemini

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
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
	// EnvUltraClientID überschreibt GOOGLE_OAUTH_CLIENT_ID optional für Google AI Ultra.
	EnvUltraClientID = "GOOGLE_AI_ULTRA_CLIENT_ID"
	// EnvUltraClientSecret überschreibt GOOGLE_OAUTH_CLIENT_SECRET optional für Google AI Ultra.
	EnvUltraClientSecret = "GOOGLE_AI_ULTRA_CLIENT_SECRET"
	// EnvUltraScopes überschreibt DefaultUltraScopes optional für Google AI Ultra.
	EnvUltraScopes = "GOOGLE_AI_ULTRA_SCOPES"
	// RefreshSkew ist das Restlaufzeit-Fenster (< 60s), innerhalb dessen automatisch erneuert wird.
	RefreshSkew = 60 * time.Second
	// LoginTimeout ist die maximale Wartezeit für einen interaktiven OAuth-Loopback-Login.
	LoginTimeout = 10 * time.Minute

	authModeAPIKey = "api-key"
	authModeOAuth  = "oauth"
	authModeUltra  = "oauth-ultra"
)

// DefaultScopes sind die Standard-OAuth-Scopes für die Google Gemini API.
// Nach dem Least-Privilege-Prinzip werden gezielte Generative-Language-Scopes statt
// des breiten cloud-platform-Scopes angefordert; bei Bedarf können abweichende Scopes
// über Adapter.Scopes oder GOOGLE_OAUTH_SCOPES konfiguriert werden.
var DefaultScopes = []string{
	"https://www.googleapis.com/auth/generative-language.retriever",
}

// DefaultUltraScopes sind die Standard-OAuth-Scopes für Google AI Ultra (OIDC + peruserquota).
var DefaultUltraScopes = []string{
	"openid",
	"email",
	"profile",
	"https://www.googleapis.com/auth/generative-language.peruserquota",
}

var tokenSpec = auth.EnvTokenSpec{
	ProviderLabel: "Google-OAuth",
	AccessKey:     EnvAccessToken,
	RefreshKey:    EnvRefreshToken,
	ExpiresAtKey:  EnvExpiresAt,
}

func (a *geminiAdapter) config() *core.Config {
	if a == nil {
		return (*auth.ConfigCache)(nil).Resolve(nil)
	}
	return a.cfgCache.Resolve(a.Config)
}

func (a *geminiAdapter) effectiveLoginTimeout() time.Duration {
	if a != nil && a.loginTimeout > 0 {
		return a.loginTimeout
	}
	return LoginTimeout
}

func (a *geminiAdapter) authURL() string {
	if a != nil && strings.TrimSpace(a.AuthURL) != "" {
		return strings.TrimSpace(a.AuthURL)
	}
	return DefaultAuthURL
}

func (a *geminiAdapter) tokenURL() string {
	if a != nil && strings.TrimSpace(a.TokenURL) != "" {
		return strings.TrimSpace(a.TokenURL)
	}
	return DefaultTokenURL
}

func (a *geminiAdapter) clientID(cfg *core.Config) string {
	var explicit string
	if a != nil {
		explicit = a.ClientID
	}
	return auth.ResolveClientID(explicit, EnvClientID, DefaultClientID, cfg)
}

func (a *geminiAdapter) clientSecret(cfg *core.Config) string {
	if a != nil && strings.TrimSpace(a.ClientSecret) != "" {
		return strings.TrimSpace(a.ClientSecret)
	}
	return auth.ReadEnvKey(cfg, EnvClientSecret)
}

func (a *geminiAdapter) scopes(cfg *core.Config) []string {
	var override []string
	if a != nil {
		override = a.Scopes
	}
	return auth.ParseScopes(override, cfg, EnvScopes, DefaultScopes)
}

func (a *geminiAdapter) ultraClientID(cfg *core.Config) string {
	if a != nil && strings.TrimSpace(a.ClientID) != "" {
		return strings.TrimSpace(a.ClientID)
	}
	if v := auth.ReadEnvKey(cfg, EnvUltraClientID); v != "" {
		return v
	}
	return auth.ResolveClientID("", EnvClientID, DefaultClientID, cfg)
}

func (a *geminiAdapter) ultraClientSecret(cfg *core.Config) string {
	if a != nil && strings.TrimSpace(a.ClientSecret) != "" {
		return strings.TrimSpace(a.ClientSecret)
	}
	if v := auth.ReadEnvKey(cfg, EnvUltraClientSecret); v != "" {
		return v
	}
	return auth.ReadEnvKey(cfg, EnvClientSecret)
}

func (a *geminiAdapter) ultraScopes(cfg *core.Config) []string {
	var override []string
	if a != nil {
		override = a.Scopes
	}
	return auth.ParseScopes(override, cfg, EnvUltraScopes, DefaultUltraScopes)
}

func (a *geminiAdapter) ultraStore(cfg *core.Config) auth.TokenStore {
	if a != nil && a.UltraStore != nil {
		return a.UltraStore
	}
	var baseDir string
	if cfg != nil && strings.TrimSpace(cfg.LocalDir) != "" {
		baseDir = cfg.LocalDir
	}
	if strings.TrimSpace(baseDir) == "" {
		baseDir = core.Home()
	}
	return auth.NewFileTokenStore(baseDir)
}

func (a *geminiAdapter) loadUltraTokens(ctx context.Context, cfg *core.Config) (auth.TokenSet, bool, auth.TokenStore, error) {
	if a != nil && a.UltraStore != nil {
		toks, ok, err := a.UltraStore.Load(ctx, UltraPresetName)
		return toks, ok, a.UltraStore, err
	}
	localDir := ""
	if cfg != nil {
		localDir = strings.TrimSpace(cfg.LocalDir)
	}
	if localDir != "" {
		localStore := auth.NewFileTokenStore(localDir)
		toks, ok, err := localStore.Load(ctx, UltraPresetName)
		if err != nil || ok {
			return toks, ok, localStore, err
		}
	}
	homeDir := strings.TrimSpace(core.Home())
	if homeDir != "" && (localDir == "" || filepath.Clean(homeDir) != filepath.Clean(localDir)) {
		homeStore := auth.NewFileTokenStore(homeDir)
		toks, ok, err := homeStore.Load(ctx, UltraPresetName)
		return toks, ok, homeStore, err
	}
	return auth.TokenSet{}, false, a.ultraStore(cfg), nil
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

func isUltraMode(prov llm.Provider) bool {
	if prov.Extras != nil {
		if dpop, ok := prov.Extras["dpop"].(bool); ok {
			return dpop
		}
	}
	if strings.EqualFold(strings.TrimSpace(prov.Name), UltraPresetName) {
		// Abwärtskompatibilität für manuelle Custom-Provider ohne dpop-Flag und mit explizitem Key.
		return strings.TrimSpace(prov.Key) == ""
	}
	return false
}

func isUltraOAuthActive(prov llm.Provider, cfg *core.Config, req *http.Request, resolvedKey string) bool {
	if !isUltraMode(prov) {
		return false
	}
	mode := explicitGeminiAuthMode(prov, cfg)
	switch mode {
	case "api-key":
		return false
	case "oauth":
		return true
	}
	if strings.TrimSpace(resolvedKey) != "" {
		return false
	}
	if req != nil && (strings.TrimSpace(req.Header.Get("x-goog-api-key")) != "" || strings.TrimSpace(req.Header.Get("Authorization")) != "") {
		return false
	}
	return true
}

func isGoogleAPIURL(u *url.URL) bool {
	return auth.IsHTTPSHost(u, "googleapis.com")
}

func isOAuthActive(prov llm.Provider, cfg *core.Config, req *http.Request, resolvedKey string, toks auth.EnvTokens) bool {
	return auth.IsSubscriptionAuthActive(
		explicitGeminiAuthMode(prov, cfg),
		resolvedKey,
		req,
		toks,
		isGoogleAPIURL,
		"x-goog-api-key", "Authorization",
	)
}

func (a *geminiAdapter) isOAuthMode(prov llm.Provider, cfg *core.Config, targetURL *url.URL, toks auth.EnvTokens) bool {
	_, resolvedKey := llm.ResolveProviderAPIKey(cfg, prov)
	_, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "x-goog-api-key", "authorization")
	return auth.IsOAuthMode(explicitGeminiAuthMode(prov, cfg), resolvedKey != "", hasHdr, targetURL, toks, isGoogleAPIURL)
}

func (a *geminiAdapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	if isUltraMode(prov) && explicitGeminiAuthMode(prov, cfg) != "api-key" {
		return a.checkUltraAuthReady(prov, cfg)
	}
	toks := auth.ReadEnvTokens(cfg, tokenSpec)
	parsedURL, _ := url.Parse(strings.TrimSpace(prov.URL))
	if a.isOAuthMode(prov, cfg, parsedURL, toks) {
		expTime, hasExp := auth.ResolveTokenExpiry(toks, false)
		return llm.EvaluateProviderEnvOAuthReadiness(prov, toks.AccessToken, toks.RefreshToken, expTime, hasExp, core.Now(a.Now), RefreshSkew, auth.ValidateOAuthProviderURL(prov.URL, "Gemini"))
	}
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "x-goog-api-key", "authorization")
}

func (a *geminiAdapter) checkUltraAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	parsedURL, _ := url.Parse(strings.TrimSpace(prov.URL))
	urlErr := auth.ValidateOAuthTargetURL(parsedURL, isGoogleAPIURL, "Google AI Ultra", "*.googleapis.com")
	urlReason := ""
	if urlErr != nil {
		urlReason = urlErr.Error()
	}
	toks, ok, _, loadErr := a.loadUltraTokens(context.Background(), cfg)
	hash := llm.BuildAuthContextHash(
		prov.Name,
		prov.EffectiveAPI(),
		prov.URL,
		llm.AuthModeOAuth,
		"oauth:ultra-dpop",
		toks.AccessToken+"\x00"+toks.RefreshToken+"\x00"+toks.DPoPKey,
	)
	if loadErr != nil {
		return llm.AuthReadiness{
			Status:          llm.AuthStatusExcluded,
			Mode:            llm.AuthModeOAuth,
			Reason:          "Google-AI-Ultra-Token-Store nicht lesbar",
			AuthContextHash: hash,
		}
	}
	if !ok || (strings.TrimSpace(toks.AccessToken) == "" && strings.TrimSpace(toks.RefreshToken) == "") {
		return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
			Now:         core.Now(a.Now),
			RefreshSkew: RefreshSkew,
			URLValid:    urlErr == nil,
			URLReason:   urlReason,
		}, hash)
	}
	if _, keyErr := auth.ParseDPoPKey(toks.DPoPKey); keyErr != nil {
		return llm.AuthReadiness{
			Status:          llm.AuthStatusExcluded,
			Mode:            llm.AuthModeOAuth,
			Reason:          "Google-AI-Ultra-DPoP-Schlüssel fehlt oder ist ungültig",
			AuthContextHash: hash,
		}
	}
	return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
		AccessToken:  toks.AccessToken,
		RefreshToken: toks.RefreshToken,
		ExpiresAt:    toks.ExpiresAt,
		HasExpiresAt: !toks.ExpiresAt.IsZero(),
		Now:          core.Now(a.Now),
		RefreshSkew:  RefreshSkew,
		URLValid:     urlErr == nil,
		URLReason:    urlReason,
	}, hash)
}

func (a *geminiAdapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (auth.TokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return auth.TokenResponse{}, fmt.Errorf(
			"keine Google-OAuth-Client-ID konfiguriert – bitte %s (und für Desktop-Clients ggf. %s) in .env oder der Umgebung setzen",
			EnvClientID, EnvClientSecret,
		)
	}
	return auth.ExchangeRefreshTokenForm(
		ctx,
		auth.DefaultHTTPClient(30*time.Second, a.HTTPClient),
		a.tokenURL(),
		clientID,
		a.clientSecret(cfg),
		refreshToken,
		"Google-OAuth",
	)
}

func (a *geminiAdapter) exchangeAuthCode(ctx context.Context, cfg *core.Config, code, redirectURI, codeVerifier string) (auth.TokenResponse, error) {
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
	return auth.ExchangeFormToken(ctx, auth.DefaultHTTPClient(30*time.Second, a.HTTPClient), a.tokenURL(), form, "Google-OAuth")
}

func (a *geminiAdapter) ensureFreshToken(ctx context.Context, cfg *core.Config) (string, error) {
	return auth.EnsureFreshEnvToken(ctx, cfg, &a.authMu, auth.RefreshTokenSpec{
		TokenSpec:     tokenSpec,
		Now:           a.Now,
		RefreshSkew:   RefreshSkew,
		MissingMsg:    "nicht bei Google angemeldet (keine Google-OAuth-Tokens gefunden) – wähle gemini-oauth im interaktiven /provider-Dialog zur Anmeldung",
		ExpiredMsg:    "Google-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (gemini-oauth) erneut anmelden",
		RefreshErrFmt: "Google-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (gemini-oauth) erneut anmelden",
		Refresh:       a.refreshAccessToken,
	})
}

func (a *geminiAdapter) refreshUltraAccessToken(
	ctx context.Context,
	cfg *core.Config,
	refreshToken string,
	dpopKey *ecdsa.PrivateKey,
	dpopNonce string,
) (auth.DPoPTokenExchangeResult, error) {
	clientID := a.ultraClientID(cfg)
	if clientID == "" {
		return auth.DPoPTokenExchangeResult{}, fmt.Errorf(
			"keine Google-AI-Ultra-OAuth-Client-ID konfiguriert – bitte %s oder %s (und ggf. %s/%s) in .env oder der Umgebung setzen",
			EnvUltraClientID, EnvClientID, EnvUltraClientSecret, EnvClientSecret,
		)
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	if secret := a.ultraClientSecret(cfg); secret != "" {
		form.Set("client_secret", secret)
	}
	return auth.ExchangeDPoPToken(ctx, auth.DPoPTokenExchangeOptions{
		HTTPClient:   auth.DefaultHTTPClient(30*time.Second, a.HTTPClient),
		Endpoint:     a.tokenURL(),
		Form:         form,
		Key:          dpopKey,
		InitialNonce: dpopNonce,
		Now:          a.Now,
		ErrorPrefix:  "Google-AI-Ultra-OAuth",
	})
}

func (a *geminiAdapter) exchangeUltraAuthCode(
	ctx context.Context,
	cfg *core.Config,
	code, redirectURI, codeVerifier, expectedNonce string,
	dpopKey *ecdsa.PrivateKey,
) (auth.DPoPTokenExchangeResult, error) {
	clientID := a.ultraClientID(cfg)
	if clientID == "" {
		return auth.DPoPTokenExchangeResult{}, fmt.Errorf(
			"keine Google-AI-Ultra-OAuth-Client-ID konfiguriert – bitte %s oder %s (und ggf. %s/%s) in .env oder der Umgebung setzen",
			EnvUltraClientID, EnvClientID, EnvUltraClientSecret, EnvClientSecret,
		)
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", codeVerifier)
	if secret := a.ultraClientSecret(cfg); secret != "" {
		form.Set("client_secret", secret)
	}
	res, err := auth.ExchangeDPoPToken(ctx, auth.DPoPTokenExchangeOptions{
		HTTPClient:  auth.DefaultHTTPClient(30*time.Second, a.HTTPClient),
		Endpoint:    a.tokenURL(),
		Form:        form,
		Key:         dpopKey,
		JTI:         auth.DPoPJTIForCode(code),
		Now:         a.Now,
		ErrorPrefix: "Google-AI-Ultra-OAuth",
	})
	if err != nil {
		return auth.DPoPTokenExchangeResult{}, err
	}
	if _, err := auth.ValidateGoogleIDToken(res.Token.IDToken, clientID, expectedNonce, core.Now(a.Now).Add(res.ClockSkew)); err != nil {
		return auth.DPoPTokenExchangeResult{}, err
	}
	return res, nil
}

func validateUltraTokenSnapshot(toks auth.TokenSet, ok bool, now time.Time) (accessToken string, needRefresh bool, err error) {
	if !ok || (strings.TrimSpace(toks.AccessToken) == "" && strings.TrimSpace(toks.RefreshToken) == "") {
		return "", false, errors.New("nicht bei Google AI Ultra angemeldet (keine Google-AI-Ultra-Tokens gefunden) – wähle google-ai-ultra im interaktiven /provider-Dialog zur Anmeldung")
	}
	if strings.TrimSpace(toks.RefreshToken) == "" {
		if !toks.ExpiresAt.IsZero() && !toks.ExpiresAt.After(now) {
			return "", false, errors.New("Google-AI-Ultra-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (google-ai-ultra) erneut anmelden")
		}
		if strings.TrimSpace(toks.AccessToken) == "" {
			return "", false, errors.New("nicht bei Google AI Ultra angemeldet (keine Google-AI-Ultra-Tokens gefunden) – wähle google-ai-ultra im interaktiven /provider-Dialog zur Anmeldung")
		}
		return strings.TrimSpace(toks.AccessToken), false, nil
	}
	if strings.TrimSpace(toks.AccessToken) != "" && !toks.ExpiresAt.IsZero() && toks.ExpiresAt.After(now.Add(RefreshSkew)) {
		return strings.TrimSpace(toks.AccessToken), false, nil
	}
	return "", true, nil
}

func (a *geminiAdapter) ensureFreshUltraToken(ctx context.Context, cfg *core.Config) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := core.Now(a.Now)
	toks, ok, _, err := a.loadUltraTokens(ctx, cfg)
	if err != nil {
		return "", fmt.Errorf("Google-AI-Ultra-Token-Store lesen fehlgeschlagen: %w", err)
	}
	if access, needRefresh, err := validateUltraTokenSnapshot(toks, ok, now); err != nil || !needRefresh {
		return access, err
	}

	a.authMu.Lock()
	defer a.authMu.Unlock()

	now = core.Now(a.Now)
	toks, ok, targetStore, err := a.loadUltraTokens(ctx, cfg)
	if err != nil {
		return "", fmt.Errorf("Google-AI-Ultra-Token-Store lesen fehlgeschlagen: %w", err)
	}
	if access, needRefresh, err := validateUltraTokenSnapshot(toks, ok, now); err != nil || !needRefresh {
		return access, err
	}

	dpopKey, err := auth.ParseDPoPKey(toks.DPoPKey)
	if err != nil {
		return "", fmt.Errorf("Google-AI-Ultra-DPoP-Schlüssel ungültig (%w) – bitte über den interaktiven /provider-Dialog (google-ai-ultra) erneut anmelden", err)
	}
	res, err := a.refreshUltraAccessToken(ctx, cfg, toks.RefreshToken, dpopKey, toks.DPoPNonce)
	if err != nil {
		return "", fmt.Errorf("Google-AI-Ultra-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (google-ai-ultra) erneut anmelden", err)
	}

	updated := buildRotatedUltraTokenSet(toks, res, core.Now(a.Now))
	latest, latestOK, latestErr := targetStore.Load(ctx, UltraPresetName)
	if latestErr != nil {
		return "", fmt.Errorf("Google-AI-Ultra-Token-Store prüfen fehlgeschlagen: %w", latestErr)
	}
	if latestOK && (latest.RefreshToken != toks.RefreshToken || latest.DPoPKey != toks.DPoPKey) {
		if access, needRefresh, snapErr := validateUltraTokenSnapshot(latest, latestOK, core.Now(a.Now)); snapErr == nil && !needRefresh && access != "" {
			return access, nil
		}
		return strings.TrimSpace(updated.AccessToken), nil
	}
	if err := targetStore.Save(ctx, UltraPresetName, updated); err != nil {
		return "", err
	}
	return strings.TrimSpace(updated.AccessToken), nil
}

func buildRotatedUltraTokenSet(prev auth.TokenSet, res auth.DPoPTokenExchangeResult, now time.Time) auth.TokenSet {
	refresh := strings.TrimSpace(res.Token.RefreshToken)
	if refresh == "" {
		refresh = prev.RefreshToken
	}
	nonce := strings.TrimSpace(res.Nonce)
	if nonce == "" {
		nonce = prev.DPoPNonce
	}
	scopes := prev.Scopes
	if fields := strings.Fields(res.Token.Scope); len(fields) > 0 {
		scopes = fields
	}
	tokenType := strings.TrimSpace(res.Token.TokenType)
	if tokenType == "" {
		tokenType = prev.TokenType
	}
	return auth.TokenSet{
		AccessToken:  strings.TrimSpace(res.Token.AccessToken),
		RefreshToken: refresh,
		TokenType:    tokenType,
		ExpiresAt:    auth.ComputeExpiresAt(now, res.Token.ExpiresIn),
		Scopes:       scopes,
		DPoPKey:      prev.DPoPKey,
		DPoPNonce:    nonce,
	}
}
