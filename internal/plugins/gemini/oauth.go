package gemini

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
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

func generateRandomURLSafe(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func codeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func buildAuthURL(baseAuthURL, clientID, redirectURI, state, challenge string, scopes []string) (string, error) {
	cleanBase := core.SanitizeTerminalText(strings.TrimSpace(baseAuthURL))
	u, err := url.Parse(cleanBase)
	if err != nil {
		return "", fmt.Errorf("ungültige Auth-URL: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type callbackResult struct {
	code string
	err  error
}

type pkceLoginSession struct {
	adapter      *Adapter
	cfg          *core.Config
	authURL      string
	redirectURI  string
	state        string
	codeVerifier string
	ln           net.Listener
	srv          *http.Server
	resultCh     chan callbackResult
	once         sync.Once
	closeOnce    sync.Once
}

func (a *Adapter) startPKCELogin(cfg *core.Config) (*pkceLoginSession, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return nil, fmt.Errorf(
			"keine Google-OAuth-Client-ID konfiguriert – bitte %s (und für Desktop-Clients ggf. %s) in .env oder der Umgebung setzen",
			EnvClientID, EnvClientSecret,
		)
	}

	verifier, err := generateRandomURLSafe(32)
	if err != nil {
		return nil, fmt.Errorf("PKCE-Verifier erzeugen: %w", err)
	}
	state, err := generateRandomURLSafe(24)
	if err != nil {
		return nil, fmt.Errorf("OAuth-State erzeugen: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("Loopback-Listener starten: %w", err)
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("unerwarteter Loopback-Adresstyp")
	}
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", tcpAddr.Port)

	authURL, err := buildAuthURL(
		a.authURL(),
		clientID,
		redirectURI,
		state,
		codeChallengeS256(verifier),
		a.scopes(cfg),
	)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	sess := &pkceLoginSession{
		adapter:      a,
		cfg:          cfg,
		authURL:      authURL,
		redirectURI:  redirectURI,
		state:        state,
		codeVerifier: verifier,
		ln:           ln,
		resultCh:     make(chan callbackResult, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", sess.handleCallback)
	sess.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = sess.srv.Serve(ln)
	}()

	return sess, nil
}

func (s *pkceLoginSession) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Methode nicht erlaubt", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	gotState := q.Get("state")
	if gotState == "" || subtle.ConstantTimeCompare([]byte(gotState), []byte(s.state)) != 1 {
		http.Error(w, "Ungültiger OAuth-State", http.StatusBadRequest)
		return
	}

	if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		msg := core.SanitizeTerminalText(oauthErr)
		if desc != "" {
			msg = core.SanitizeTerminalText(oauthErr + ": " + desc)
		}
		http.Error(w, "OAuth-Fehler: "+msg, http.StatusBadRequest)
		s.once.Do(func() {
			s.resultCh <- callbackResult{err: fmt.Errorf("OAuth-Callback-Fehler: %s", msg)}
		})
		return
	}

	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		http.Error(w, "Fehlender OAuth-Autorisierungscode", http.StatusBadRequest)
		s.once.Do(func() {
			s.resultCh <- callbackResult{err: errors.New("OAuth-Callback enthält keinen Autorisierungscode")}
		})
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!DOCTYPE html><html lang="de"><head><meta charset="utf-8"><title>Anmeldung erfolgreich – s0lite</title></head><body><h1>Anmeldung erfolgreich</h1><p>Du kannst dieses Fenster schließen und zu s0lite zurückkehren.</p></body></html>`)

	s.once.Do(func() {
		s.resultCh <- callbackResult{code: code}
	})
}

func (s *pkceLoginSession) waitAndExchange(ctx context.Context) (tokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var res callbackResult
	select {
	case <-ctx.Done():
		return tokenResponse{}, ctx.Err()
	case res = <-s.resultCh:
	}
	if res.err != nil {
		return tokenResponse{}, res.err
	}

	tok, err := s.adapter.exchangeAuthCode(ctx, s.cfg, res.code, s.redirectURI, s.codeVerifier)
	if err != nil {
		return tokenResponse{}, err
	}
	if err := saveTokens(s.cfg, tok.AccessToken, tok.RefreshToken, s.adapter.computeExpiresAt(tok.ExpiresIn)); err != nil {
		return tokenResponse{}, err
	}
	return tok, nil
}

func (s *pkceLoginSession) close() {
	s.closeOnce.Do(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if s.srv != nil {
			_ = s.srv.Shutdown(shutdownCtx)
		}
		if s.ln != nil {
			_ = s.ln.Close()
		}
	})
}

func (a *Adapter) onChooseProvider(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	chosen, _ := call.Result.(string)
	if strings.TrimSpace(chosen) != OAuthPresetName {
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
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
	if a.Config != nil {
		cfg = a.Config
	} else if cfg != nil {
		a.rememberConfig(cfg)
	} else {
		cfg = a.config()
	}
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}

	if !extensions.Asking(ctx, hooks, ui) {
		return nil
	}

	toks := readTokensFromEnv(cfg)
	if toks.accessToken != "" || toks.refreshToken != "" {
		choiceBox := extensions.NewBox()
		choiceBox.Label = "Google Gemini OAuth Login"
		choiceBox.Note = core.SanitizeTerminalText("Bestehender Google-OAuth-Login gefunden")
		choiceBox.Choices = []extensions.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: "Neuen Google-OAuth-Login starten"},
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
			return nil
		}
	}

	sess, err := a.startPKCELogin(cfg)
	if err != nil {
		return fmt.Errorf("Google-OAuth-Start fehlgeschlagen: %s", core.SanitizeTerminalText(err.Error()))
	}
	defer sess.close()

	safeURL := core.SanitizeTerminalText(sess.authURL)
	if ui != nil {
		ui.Write(fmt.Sprintf("Google-OAuth-Anmeldung im Browser öffnen:\n%s\n", safeURL), core.WriteOptions{})
	}

	box := extensions.NewBox()
	box.Label = "Google Gemini OAuth Login"
	box.KeysOnly = true
	box.Note = core.SanitizeTerminalText(fmt.Sprintf(
		"Browser-Login (Esc zum Abbrechen): %s",
		safeURL,
	))

	loginCtx, loginCancel := context.WithTimeout(ctx, LoginTimeout)
	defer loginCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	loginDone := make(chan struct{})
	var (
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(loginDone)
		if _, err := sess.waitAndExchange(loginCtx); err != nil {
			loginErr = err
			dialogCancel()
			return
		}
		loginOK = true
		dialogCancel()
	}()

	_, cancelled, dlgErr := extensions.RunDialog(dialogCtx, hooks, ui, box)
	loginCancel()
	sess.close()
	<-loginDone

	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		return nil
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
			return errors.New("Google-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
		}
		return fmt.Errorf("Google-OAuth-Login fehlgeschlagen: %s", core.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Google-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
	}
	return nil
}
