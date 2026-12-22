package gemini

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
