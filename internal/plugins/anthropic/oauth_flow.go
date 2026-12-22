package anthropic

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
)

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
