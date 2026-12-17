package codex

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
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
	// DefaultAuthURL ist die Basis-URL für den OpenAI-Codex-OAuth-Server.
	DefaultAuthURL = "https://auth.openai.com"
	// DefaultClientID ist die Standard-OAuth-Client-ID für OpenAI Codex CLI.
	DefaultClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	// EnvAccessToken ist der .env-Schlüssel für das Codex-Access-Token.
	EnvAccessToken = "CODEX_ACCESS_TOKEN"
	// EnvRefreshToken ist der .env-Schlüssel für das Codex-Refresh-Token.
	EnvRefreshToken = "CODEX_REFRESH_TOKEN"
	// DeviceCodeTTL ist die Gültigkeitsdauer eines Device-Code-Logins.
	DeviceCodeTTL = 15 * time.Minute
	// RefreshSkew ist das Restlaufzeit-Fenster (<= 60s), ab dem automatisch erneuert wird.
	RefreshSkew = 60 * time.Second
)

func (a *Adapter) authBaseURL() string {
	if a != nil && strings.TrimSpace(a.AuthBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(a.AuthBaseURL), "/")
	}
	return DefaultAuthURL
}

func (a *Adapter) clientID() string {
	if a != nil && strings.TrimSpace(a.ClientID) != "" {
		return strings.TrimSpace(a.ClientID)
	}
	return DefaultClientID
}

func (a *Adapter) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now()
	}
	return time.Now()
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

func (a *Adapter) isCodexAPIKeyMode(prov llm.Provider, cfg *core.Config, req *http.Request) bool {
	switch effectiveAuthMode(prov, cfg) {
	case "api-key", "apikey", "api_key":
		return true
	case "oauth":
		return false
	}
	if _, resolvedKey := llm.ResolveProviderKey(cfg, prov); resolvedKey != "" {
		return true
	}
	if _, _, hasHdr := llm.ResolveProviderAuthHeader(cfg, prov.Headers, "authorization", "api-key"); hasHdr {
		return true
	}
	if req != nil && (strings.TrimSpace(req.Header.Get("Authorization")) != "" || strings.TrimSpace(req.Header.Get("api-key")) != "") {
		return true
	}
	return false
}

func validateCodexOAuthURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("Codex-Provider-URL darf nicht leer sein")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
		return errors.New("ungültige Codex-OAuth-Ziel-URL")
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return errors.New("ungültiges Schema für Codex-OAuth-Ziel-URL")
	}
	return nil
}

func (a *Adapter) checkAuthReady(prov llm.Provider, cfg *core.Config) llm.AuthReadiness {
	prov.Normalize()
	if a.isCodexAPIKeyMode(prov, cfg, nil) {
		return llm.EvaluateAPIKeyReadiness(cfg, prov, "authorization", "api-key")
	}
	accessToken, refreshToken := readTokensFromEnv(cfg)
	urlErr := validateCodexOAuthURL(prov.URL)
	urlReason := ""
	if urlErr != nil {
		urlReason = urlErr.Error()
	}
	expUnix, accountID := ParseJWTClaims(accessToken)
	var expTime time.Time
	hasExp := false
	if expUnix > 0 {
		expTime = time.Unix(expUnix, 0)
		hasExp = true
	}
	accountSource := "oauth:env"
	if accountID != "" {
		accountSource = "oauth:account:" + accountID
	}
	hash := llm.BuildAuthContextHash(
		prov.Name,
		prov.EffectiveAPI(),
		prov.URL,
		llm.AuthModeOAuth,
		accountSource,
		accessToken+"\x00"+refreshToken,
	)
	return llm.EvaluateOAuthReadiness(llm.OAuthTokenState{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expTime,
		HasExpiresAt: hasExp,
		Now:          a.now(),
		RefreshSkew:  RefreshSkew,
		URLValid:     urlErr == nil,
		URLReason:    urlReason,
	}, hash)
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

func (a *Adapter) authHTTPClient(fallback *http.Client) *http.Client {
	if a != nil && a.HTTPClient != nil {
		return a.HTTPClient
	}
	if fallback != nil {
		return fallback
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *Adapter) getSessionID() string {
	if env := strings.TrimSpace(os.Getenv("S0LITE_SESSION")); env != "" {
		return env
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.sessionID != "" {
		return a.sessionID
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		a.sessionID = hex.EncodeToString(buf[:])
	} else {
		a.sessionID = strconv.FormatInt(a.now().UnixNano(), 16)
	}
	return a.sessionID
}

// ParseJWTClaims extrahiert Ablaufzeitpunkt (exp) und chatgpt_account_id aus einem JWT-Payload.
func ParseJWTClaims(token string) (expUnix int64, accountID string) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return 0, ""
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadRaw, &claims); err != nil || claims == nil {
		return 0, ""
	}

	switch v := claims["exp"].(type) {
	case float64:
		expUnix = int64(v)
	case int64:
		expUnix = v
	case json.Number:
		if n, err := v.Int64(); err == nil {
			expUnix = n
		}
	}

	if authMap, ok := claims["https://api.openai.com/auth"].(map[string]any); ok && authMap != nil {
		if id, ok := authMap["chatgpt_account_id"].(string); ok {
			accountID = strings.TrimSpace(id)
		}
	}
	if accountID == "" {
		if id, ok := claims["chatgpt_account_id"].(string); ok {
			accountID = strings.TrimSpace(id)
		} else if id, ok := claims["account_id"].(string); ok {
			accountID = strings.TrimSpace(id)
		}
	}
	return expUnix, accountID
}

// TokenExpiringSoon meldet true, wenn ein JWT-Access-Token innerhalb von skew abläuft oder bereits abgelaufen ist.
func TokenExpiringSoon(token string, now time.Time, skew time.Duration) bool {
	expUnix, _ := ParseJWTClaims(token)
	if expUnix <= 0 {
		return false
	}
	return !now.Before(time.Unix(expUnix, 0).Add(-skew))
}

func readTokensFromEnv(cfg *core.Config) (accessToken, refreshToken string) {
	if cfg != nil {
		envMap := cfg.Env()
		accessToken = strings.TrimSpace(envMap[EnvAccessToken])
		refreshToken = strings.TrimSpace(envMap[EnvRefreshToken])
	}
	if accessToken == "" {
		accessToken = strings.TrimSpace(os.Getenv(EnvAccessToken))
	}
	if refreshToken == "" {
		refreshToken = strings.TrimSpace(os.Getenv(EnvRefreshToken))
	}
	return accessToken, refreshToken
}

func saveTokens(cfg *core.Config, accessToken, refreshToken string) error {
	if cfg == nil {
		var err error
		cfg, err = core.DefaultConfig()
		if err != nil || cfg == nil {
			return errors.New("keine Konfiguration zum Speichern der Codex-Tokens verfügbar")
		}
	}
	if strings.TrimSpace(accessToken) != "" {
		if err := cfg.SetEnv(EnvAccessToken, strings.TrimSpace(accessToken)); err != nil {
			return err
		}
	}
	if strings.TrimSpace(refreshToken) != "" {
		if err := cfg.SetEnv(EnvRefreshToken, strings.TrimSpace(refreshToken)); err != nil {
			return err
		}
	}
	return nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func (a *Adapter) exchangeFormToken(ctx context.Context, httpClient *http.Client, form url.Values) (tokenResponse, error) {
	endpoint := a.authBaseURL() + "/oauth/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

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
		msg := strings.TrimSpace(parsed.ErrorDesc)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Error)
		}
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return tokenResponse{}, fmt.Errorf("OAuth-Token-Fehler (HTTP %d): %s", resp.StatusCode, core.SanitizeTerminalText(msg))
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return tokenResponse{}, errors.New("OAuth-Antwort enthält kein access_token")
	}
	return parsed, nil
}

func (a *Adapter) refreshAccessToken(ctx context.Context, httpClient *http.Client, refreshToken string) (tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", a.clientID())
	return a.exchangeFormToken(ctx, httpClient, form)
}

func (a *Adapter) ensureFreshToken(ctx context.Context, cfg *core.Config, httpClient *http.Client) (string, error) {
	accessToken, refreshToken := readTokensFromEnv(cfg)
	needsRefresh := (accessToken == "" && refreshToken != "") ||
		(accessToken != "" && TokenExpiringSoon(accessToken, a.now(), RefreshSkew))
	if !needsRefresh || refreshToken == "" {
		return accessToken, nil
	}

	a.authMu.Lock()
	defer a.authMu.Unlock()

	accessToken, refreshToken = readTokensFromEnv(cfg)
	needsRefresh = (accessToken == "" && refreshToken != "") ||
		(accessToken != "" && TokenExpiringSoon(accessToken, a.now(), RefreshSkew))
	if !needsRefresh || refreshToken == "" {
		return accessToken, nil
	}

	tok, err := a.refreshAccessToken(ctx, a.authHTTPClient(httpClient), refreshToken)
	if err != nil {
		return "", err
	}
	newRefresh := strings.TrimSpace(tok.RefreshToken)
	if newRefresh == "" {
		newRefresh = refreshToken
	}
	if err := saveTokens(cfg, tok.AccessToken, newRefresh); err != nil {
		return "", err
	}
	return strings.TrimSpace(tok.AccessToken), nil
}

type deviceCodeStart struct {
	DeviceAuthID    string `json:"device_auth_id"`
	UserCode        string `json:"user_code"`
	Interval        any    `json:"interval"`
	VerificationURI string `json:"verification_uri"`
	VerificationURL string `json:"verification_url"`
}

func parsePollInterval(v any) time.Duration {
	const fallback = 5 * time.Second
	switch val := v.(type) {
	case float64:
		if val > 0 {
			return time.Duration(val) * time.Second
		}
	case int:
		if val > 0 {
			return time.Duration(val) * time.Second
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return fallback
}

func (a *Adapter) requestDeviceCode(ctx context.Context, httpClient *http.Client) (deviceAuthID, userCode, verifyURL string, interval time.Duration, err error) {
	bodyBytes, err := json.Marshal(map[string]any{
		"client_id": a.clientID(),
	})
	if err != nil {
		return "", "", "", 0, err
	}
	endpoint := a.authBaseURL() + "/api/accounts/deviceauth/usercode"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", "", "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", "", "", 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return "", "", "", 0, err
	}
	if resp.StatusCode >= 400 {
		return "", "", "", 0, fmt.Errorf("Device-Code-Anfrage fehlgeschlagen (HTTP %d): %s", resp.StatusCode, core.SanitizeTerminalText(strings.TrimSpace(string(raw))))
	}

	var parsed deviceCodeStart
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", "", "", 0, fmt.Errorf("Device-Code-Antwort ungültig: %w", err)
	}
	deviceAuthID = strings.TrimSpace(parsed.DeviceAuthID)
	userCode = strings.TrimSpace(parsed.UserCode)
	verifyURL = strings.TrimSpace(parsed.VerificationURI)
	if verifyURL == "" {
		verifyURL = strings.TrimSpace(parsed.VerificationURL)
	}
	if verifyURL == "" {
		verifyURL = a.authBaseURL() + "/codex/device"
	}
	if deviceAuthID == "" || userCode == "" {
		return "", "", "", 0, errors.New("Device-Code-Antwort unvollständig")
	}
	return deviceAuthID, userCode, verifyURL, parsePollInterval(parsed.Interval), nil
}

func (a *Adapter) pollDeviceToken(ctx context.Context, httpClient *http.Client, deviceAuthID, userCode string, interval time.Duration) (tokenResponse, error) {
	pollURL := a.authBaseURL() + "/api/accounts/deviceauth/token"
	payloadBytes, err := json.Marshal(map[string]any{
		"device_auth_id": deviceAuthID,
		"user_code":      userCode,
	})
	if err != nil {
		return tokenResponse{}, err
	}

	for {
		if err := a.sleep(ctx, interval); err != nil {
			return tokenResponse{}, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, pollURL, bytes.NewReader(payloadBytes))
		if err != nil {
			return tokenResponse{}, err
		}
		req.Header.Set("Content-Type", "application/json")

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

		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusPreconditionRequired {
			continue
		}

		var pollRes struct {
			AuthorizationCode string `json:"authorization_code"`
			CodeVerifier      string `json:"code_verifier"`
			AccessToken       string `json:"access_token"`
			RefreshToken      string `json:"refresh_token"`
			Error             string `json:"error"`
			ErrorDesc         string `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &pollRes)

		if resp.StatusCode >= 400 {
			errCode := strings.ToLower(strings.TrimSpace(pollRes.Error))
			if errCode == "authorization_pending" {
				continue
			}
			if errCode == "slow_down" {
				interval += 5 * time.Second
				continue
			}
			msg := strings.TrimSpace(pollRes.ErrorDesc)
			if msg == "" {
				msg = strings.TrimSpace(pollRes.Error)
			}
			if msg == "" {
				msg = strings.TrimSpace(string(raw))
			}
			return tokenResponse{}, fmt.Errorf("Device-Login fehlgeschlagen (HTTP %d): %s", resp.StatusCode, core.SanitizeTerminalText(msg))
		}

		if strings.TrimSpace(pollRes.AccessToken) != "" {
			return tokenResponse{
				AccessToken:  pollRes.AccessToken,
				RefreshToken: pollRes.RefreshToken,
			}, nil
		}
		if strings.TrimSpace(pollRes.AuthorizationCode) != "" {
			form := url.Values{}
			form.Set("grant_type", "authorization_code")
			form.Set("code", pollRes.AuthorizationCode)
			form.Set("redirect_uri", a.authBaseURL()+"/deviceauth/callback")
			form.Set("client_id", a.clientID())
			if strings.TrimSpace(pollRes.CodeVerifier) != "" {
				form.Set("code_verifier", pollRes.CodeVerifier)
			}
			return a.exchangeFormToken(ctx, httpClient, form)
		}
		return tokenResponse{}, errors.New("Device-Login-Antwort enthält weder access_token noch authorization_code")
	}
}

func askingDialog(ctx context.Context, hooks *core.HookRegistry, ui *core.UI) bool {
	if hooks == nil {
		return ui != nil && ui.TTY() && ui.StdinIsTTY()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := hooks.InvokeContext(ctx, "input.asking", func(_ context.Context, _ *core.Call) (any, error) {
		return false, nil
	}, ui)
	if err != nil {
		return false
	}
	b, _ := res.(bool)
	return b
}

func runBoxDialog(ctx context.Context, hooks *core.HookRegistry, ui *core.UI, box *extensions.Box) (string, bool, error) {
	if hooks == nil || box == nil {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := hooks.InvokeContext(ctx, "input.run", func(_ context.Context, _ *core.Call) (any, error) {
		return "", extensions.ErrDialogCancelled
	}, box, ui)
	if err != nil {
		if errors.Is(err, extensions.ErrDialogCancelled) || errors.Is(err, io.EOF) {
			return "", true, nil
		}
		return "", false, err
	}
	s, _ := res.(string)
	return s, false, nil
}

func (a *Adapter) onChooseProvider(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	chosen, _ := call.Result.(string)
	if strings.TrimSpace(chosen) != PresetName {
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
	if cfg == nil {
		cfg, _ = core.DefaultConfig()
	}
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}

	if !askingDialog(ctx, hooks, ui) {
		return nil
	}

	accessToken, refreshToken := readTokensFromEnv(cfg)
	if accessToken != "" || refreshToken != "" {
		choiceBox := extensions.NewBox()
		choiceBox.Label = "OpenAI Codex Login"
		choiceBox.Note = core.SanitizeTerminalText("Bestehender Codex-Login gefunden")
		choiceBox.Choices = []extensions.Choice{
			{Value: "keep", Label: "keep", Description: "Bestehenden Login beibehalten", Current: true},
			{Value: "new", Label: "new", Description: "Mit neuem Device-Code anmelden"},
		}
		act, cancelled, dlgErr := runBoxDialog(ctx, hooks, ui, choiceBox)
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

	httpClient := a.authHTTPClient(nil)
	deviceAuthID, userCode, verifyURL, interval, err := a.requestDeviceCode(ctx, httpClient)
	if err != nil {
		return fmt.Errorf("Codex-Device-Code-Anfrage fehlgeschlagen: %s", core.SanitizeTerminalText(err.Error()))
	}

	safeURL := core.SanitizeTerminalText(verifyURL)
	safeCode := core.SanitizeTerminalText(userCode)

	box := extensions.NewBox()
	box.Label = "OpenAI Codex Device Login"
	box.KeysOnly = true
	box.Note = core.SanitizeTerminalText(fmt.Sprintf(
		"Öffne %s und gib Code %s ein (gültig 15m). Warte auf Anmeldung (Esc zum Abbrechen)...",
		safeURL, safeCode,
	))

	pollCtx, pollCancel := context.WithTimeout(ctx, DeviceCodeTTL)
	defer pollCancel()
	dialogCtx, dialogCancel := context.WithCancel(ctx)
	defer dialogCancel()

	pollDone := make(chan struct{})
	var (
		loginOK  bool
		loginErr error
	)
	go func() {
		defer close(pollDone)
		tok, err := a.pollDeviceToken(pollCtx, httpClient, deviceAuthID, userCode, interval)
		if err != nil {
			loginErr = err
			dialogCancel()
			return
		}
		if saveErr := saveTokens(cfg, tok.AccessToken, tok.RefreshToken); saveErr != nil {
			loginErr = saveErr
			dialogCancel()
			return
		}
		loginOK = true
		dialogCancel()
	}()

	_, cancelled, dlgErr := runBoxDialog(dialogCtx, hooks, ui, box)
	pollCancel()
	<-pollDone
	if cancelled {
		call.SetResult("")
		return nil
	}
	if loginOK {
		return nil
	}
	if dlgErr != nil && !errors.Is(dlgErr, context.Canceled) {
		return dlgErr
	}
	if loginErr != nil {
		if errors.Is(loginErr, context.Canceled) && ctx.Err() == nil {
			call.SetResult("")
			return nil
		}
		return fmt.Errorf("Codex-Login fehlgeschlagen: %s", core.SanitizeTerminalText(loginErr.Error()))
	}
	return nil
}
