package anthropic

import (
	"bytes"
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

	authModeAPIKey   = "api-key"
	authModeOAuth    = "oauth"
	maxOAuthErrorLen = 300
)

// DefaultScopes sind die Standard-OAuth-Scopes für Claude Pro/Max Subscription-Auth.
var DefaultScopes = []string{
	"org:create_api_key",
	"user:profile",
	"user:inference",
}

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
			return errors.New("keine Konfiguration zum Speichern der Anthropic-OAuth-Tokens verfügbar")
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
	if isAnthropicAPIURL(u) {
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
	return fmt.Errorf("Anthropic-OAuth-Subscription-Token darf aus Sicherheitsgründen nur an HTTPS-Endpoints unter *.anthropic.com gesendet werden (Ziel: %s) – bitte Ziel-URL prüfen oder auf API-Key-Auth wechseln", target)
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
	if req != nil && (strings.TrimSpace(req.Header.Get("x-api-key")) != "" || strings.TrimSpace(req.Header.Get("Authorization")) != "") {
		return false
	}
	if toks.accessToken == "" && toks.refreshToken == "" {
		return false
	}
	return req != nil && isAnthropicAPIURL(req.URL)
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
	if _, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "x-api-key", "authorization"); hasHdr {
		return false
	}
	if toks.accessToken == "" && toks.refreshToken == "" {
		return false
	}
	return targetURL != nil && isAnthropicAPIURL(targetURL)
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
	return llm.EvaluateAPIKeyReadiness(cfg, prov, "x-api-key", "authorization")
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
		return errors.New("nicht bei Claude angemeldet (keine Anthropic-OAuth-Tokens gefunden) – wähle anthropic im interaktiven /provider-Dialog zur Anmeldung")
	}
	if toks.refreshToken == "" {
		if exp, ok := parseExpiresAt(toks.expiresAt); ok && !exp.After(a.now()) {
			return errors.New("Anthropic-OAuth-Access-Token ist abgelaufen und es ist kein Refresh-Token vorhanden – bitte über den interaktiven /provider-Dialog (anthropic) erneut anmelden")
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

func truncateOAuthErrorText(raw string) string {
	clean := core.SanitizeTerminalText(strings.TrimSpace(raw))
	runes := []rune(clean)
	if len(runes) > maxOAuthErrorLen {
		return string(runes[:maxOAuthErrorLen]) + "…"
	}
	return clean
}

func parseOAuthErrorMessage(parsed tokenResponse, raw []byte) string {
	if desc := strings.TrimSpace(parsed.ErrorDesc); desc != "" {
		return truncateOAuthErrorText(desc)
	}
	if len(parsed.Error) > 0 {
		var errStr string
		if err := json.Unmarshal(parsed.Error, &errStr); err == nil && strings.TrimSpace(errStr) != "" {
			return truncateOAuthErrorText(errStr)
		}
		var errObj struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(parsed.Error, &errObj); err == nil {
			if msg := strings.TrimSpace(errObj.Message); msg != "" {
				return truncateOAuthErrorText(msg)
			}
			if typ := strings.TrimSpace(errObj.Type); typ != "" {
				return truncateOAuthErrorText(typ)
			}
		}
	}
	return truncateOAuthErrorText(string(raw))
}

func (a *Adapter) exchangeJSONToken(ctx context.Context, payload map[string]any) (tokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return tokenResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL(), bytes.NewReader(encoded))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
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
		msg := parseOAuthErrorMessage(parsed, raw)
		return tokenResponse{}, fmt.Errorf("Anthropic-OAuth-Token-Fehler (HTTP %d): %s", resp.StatusCode, msg)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return tokenResponse{}, errors.New("Anthropic-OAuth-Antwort enthält kein access_token")
	}
	return parsed, nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, cfg *core.Config, refreshToken string) (tokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf("keine Anthropic-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
	}
	return a.exchangeJSONToken(ctx, map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"client_id":     clientID,
	})
}

func (a *Adapter) exchangeAuthCode(ctx context.Context, cfg *core.Config, code, state, redirectURI, codeVerifier string) (tokenResponse, error) {
	clientID := a.clientID(cfg)
	if clientID == "" {
		return tokenResponse{}, fmt.Errorf("keine Anthropic-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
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
		return "", fmt.Errorf("Anthropic-OAuth-Token-Erneuerung fehlgeschlagen (%w) – bitte über den interaktiven /provider-Dialog (anthropic) erneut anmelden", err)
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
	q.Set("code", "true")
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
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
	expectedHost string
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
		return nil, fmt.Errorf("keine Anthropic-OAuth-Client-ID konfiguriert – bitte %s in .env oder der Umgebung setzen", EnvClientID)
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
	expectedHost := fmt.Sprintf("localhost:%d", tcpAddr.Port)
	redirectURI := "http://" + expectedHost + "/callback"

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
		expectedHost: expectedHost,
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

func (s *pkceLoginSession) isValidCallbackHost(hostHeader string) bool {
	h := strings.TrimSpace(hostHeader)
	if h == "" {
		return false
	}
	if s.expectedHost != "" && strings.EqualFold(h, s.expectedHost) {
		return true
	}
	return strings.EqualFold(h, "localhost") || h == "127.0.0.1"
}

func (s *pkceLoginSession) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Methode nicht erlaubt", http.StatusMethodNotAllowed)
		return
	}
	if !s.isValidCallbackHost(r.Host) {
		http.Error(w, "Ungültiger Callback-Host", http.StatusForbidden)
		return
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !strings.EqualFold(origin, "null") {
		http.Error(w, "Ungültiger Callback-Origin", http.StatusForbidden)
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

func (s *pkceLoginSession) exchangeCallback(ctx context.Context) (tokenResponse, error) {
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

	return s.adapter.exchangeAuthCode(ctx, s.cfg, res.code, s.state, s.redirectURI, s.codeVerifier)
}

func (s *pkceLoginSession) waitAndExchange(ctx context.Context) (tokenResponse, error) {
	tok, err := s.exchangeCallback(ctx)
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
				state.selectedAnthropic = true
			}
		}
		return err
	}
	if state.selectedAnthropic && strings.HasPrefix(box.Label, "API Key (") {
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
	modeBox.Label = "Anthropic Auth"
	modeBox.Note = "Authentifizierungsmethode für Anthropic wählen"
	modeBox.Choices = []extensions.Choice{
		{
			Value:       authModeAPIKey,
			Label:       "API-Key",
			Description: "Anthropic API-Key ($ANTHROPIC_API_KEY)",
			Current:     curMode != authModeOAuth,
		},
		{
			Value:       authModeOAuth,
			Label:       "Claude-Subscription-OAuth",
			Description: "Claude Pro/Max Subscription (OAuth 2.0 PKCE)",
			Current:     curMode == authModeOAuth,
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
	case authModeOAuth, "claude-subscription-oauth", "subscription":
		return a.handleOAuthLogin(ctx, call, cfg, hooks, ui)
	default:
		call.SetResult("")
		return nil
	}
}

func (a *Adapter) handleAPIKeyAuth(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI, prov llm.Provider) error {
	keyExpr := prov.EffectiveKey()
	if keyExpr == "" {
		keyExpr = "$ANTHROPIC_API_KEY"
	}
	keyDisplay := keyExpr
	if !strings.HasPrefix(keyExpr, "$") {
		keyDisplay = "configured"
	}
	resolved := keyExpr
	envName := "ANTHROPIC_API_KEY"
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

	return setAnthropicAuthMode(cfg, authModeAPIKey)
}

func (a *Adapter) handleOAuthLogin(ctx context.Context, call *core.Call, cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) error {
	toks := readTokensFromEnv(cfg)
	if toks.accessToken != "" || toks.refreshToken != "" {
		choiceBox := extensions.NewBox()
		choiceBox.Label = "Claude Subscription OAuth Login"
		choiceBox.Note = core.SanitizeTerminalText("Bestehender Claude-OAuth-Login gefunden")
		choiceBox.Choices = []extensions.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: "Neuen Claude-OAuth-Login starten"},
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
			return setAnthropicAuthMode(cfg, authModeOAuth)
		}
	}

	sess, err := a.startPKCELogin(cfg)
	if err != nil {
		return fmt.Errorf("Claude-OAuth-Start fehlgeschlagen: %s", core.SanitizeTerminalText(err.Error()))
	}
	defer sess.close()

	safeURL := core.SanitizeTerminalText(sess.authURL)
	if ui != nil {
		ui.Write(fmt.Sprintf("Claude-OAuth-Anmeldung im Browser öffnen:\n%s\n", safeURL), core.WriteOptions{})
	}

	box := extensions.NewBox()
	box.Label = "Claude Subscription OAuth Login"
	box.KeysOnly = true
	box.Note = core.SanitizeTerminalText(fmt.Sprintf(
		"Browser-Login (Esc zum Abbrechen): %s",
		safeURL,
	))

	loginCtx, loginCancel := context.WithTimeout(ctx, a.effectiveLoginTimeout())
	defer loginCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	loginDone := make(chan struct{})
	var (
		loginTok tokenResponse
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(loginDone)
		tok, err := sess.exchangeCallback(loginCtx)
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
	loginCancel()
	sess.close()
	<-loginDone

	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		if err := saveTokens(cfg, loginTok.AccessToken, loginTok.RefreshToken, a.computeExpiresAt(loginTok.ExpiresIn)); err != nil {
			return err
		}
		return setAnthropicAuthMode(cfg, authModeOAuth)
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
			return errors.New("Claude-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
		}
		return fmt.Errorf("Claude-OAuth-Login fehlgeschlagen: %s", core.SanitizeTerminalText(loginErr.Error()))
	}
	if errors.Is(dlgErr, context.DeadlineExceeded) {
		return errors.New("Claude-OAuth-Login fehlgeschlagen: Zeitüberschreitung beim Warten auf die Browser-Anmeldung")
	}
	return nil
}
