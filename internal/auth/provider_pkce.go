package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// generateRandomURLSafe erzeugt numBytes kryptografisch zufällige Bytes als URL-sicheren Base64-String.
func generateRandomURLSafe(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// codeChallengeS256 berechnet die PKCE-S256-Challenge zu verifier.
func codeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// buildAuthURL baut eine OAuth-2.0-Authorization-URL mit PKCE-S256 und optionalen Zusatzparametern.
func buildAuthURL(baseAuthURL, clientID, redirectURI, state, challenge string, scopes []string, extraParams map[string]string) (string, error) {
	cleanBase := termtext.SanitizeTerminalText(strings.TrimSpace(baseAuthURL))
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
	for k, v := range extraParams {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// PKCELoginOptions konfiguriert eine lokale Loopback-PKCE-Login-Session.
type PKCELoginOptions struct {
	BaseAuthURL        string
	ClientID           string
	Scopes             []string
	ExtraAuthParams    map[string]string
	RedirectHost       string // z. B. "localhost" oder "127.0.0.1" (Standard: "127.0.0.1")
	ValidateHostHeader bool   // aktiviert DNS-Rebinding-Schutz über den Host-Header
	Exchange           func(ctx context.Context, code, state, redirectURI, verifier string) (TokenResponse, error)
}

type pkceCallbackResult struct {
	code string
	err  error
}

// PKCELoginSession verwaltet einen lokalen Loopback-Callback-Server für PKCE-OAuth-Logins.
type PKCELoginSession struct {
	AuthURL      string
	RedirectURI  string
	ExpectedHost string
	State        string
	CodeVerifier string

	validateHost bool
	exchange     func(ctx context.Context, code, state, redirectURI, verifier string) (TokenResponse, error)
	ln           net.Listener
	srv          *http.Server
	resultCh     chan pkceCallbackResult
	once         sync.Once
	closeOnce    sync.Once
}

// StartPKCELogin startet einen ephemeren Loopback-Callback-Server (127.0.0.1:0) und erzeugt die Auth-URL.
func StartPKCELogin(opts PKCELoginOptions) (*PKCELoginSession, error) {
	verifier, err := generateRandomURLSafe(32)
	if err != nil {
		return nil, fmt.Errorf("PKCE-Verifier konnte nicht erzeugt werden: %w", err)
	}
	state, err := generateRandomURLSafe(24)
	if err != nil {
		return nil, fmt.Errorf("OAuth-State konnte nicht erzeugt werden: %w", err)
	}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("lokaler OAuth-Callback-Server konnte nicht gestartet werden: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("unerwarteter Loopback-Adresstyp")
	}

	host := strings.TrimSpace(opts.RedirectHost)
	if host == "" {
		host = "127.0.0.1"
	}
	expectedHost := fmt.Sprintf("%s:%d", host, tcpAddr.Port)
	redirectURI := "http://" + expectedHost + "/callback"

	authURL, err := buildAuthURL(
		opts.BaseAuthURL,
		opts.ClientID,
		redirectURI,
		state,
		codeChallengeS256(verifier),
		opts.Scopes,
		opts.ExtraAuthParams,
	)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	sess := &PKCELoginSession{
		AuthURL:      authURL,
		RedirectURI:  redirectURI,
		ExpectedHost: expectedHost,
		State:        state,
		CodeVerifier: verifier,
		validateHost: opts.ValidateHostHeader,
		exchange:     opts.Exchange,
		ln:           ln,
		resultCh:     make(chan pkceCallbackResult, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", sess.HandleCallback)
	sess.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = sess.srv.Serve(ln)
	}()
	return sess, nil
}

func (s *PKCELoginSession) isValidCallbackHost(hostHeader string) bool {
	h := strings.ToLower(strings.TrimSpace(hostHeader))
	expected := strings.ToLower(strings.TrimSpace(s.ExpectedHost))
	if h == "" || expected == "" {
		return false
	}
	if h == expected {
		return true
	}
	if after, ok := strings.CutPrefix(expected, "localhost:"); ok {
		port := after
		if h == "127.0.0.1:"+port || h == "[::1]:"+port {
			return true
		}
	}
	return false
}

// HandleCallback verarbeitet den OAuth-Redirect auf /callback.
func (s *PKCELoginSession) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Methode nicht erlaubt", http.StatusMethodNotAllowed)
		return
	}
	if s.validateHost {
		if !s.isValidCallbackHost(r.Host) {
			http.Error(w, "Ungültiger Callback-Host", http.StatusForbidden)
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !strings.EqualFold(origin, "null") {
			http.Error(w, "Ungültiger Callback-Origin", http.StatusForbidden)
			return
		}
	}
	q := r.URL.Query()
	gotState := strings.TrimSpace(q.Get("state"))
	if gotState == "" || subtle.ConstantTimeCompare([]byte(gotState), []byte(s.State)) != 1 {
		http.Error(w, "Ungültiger OAuth-State", http.StatusBadRequest)
		return
	}

	if oauthErr := strings.TrimSpace(q.Get("error")); oauthErr != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		msg := termtext.SanitizeTerminalText(oauthErr)
		if desc != "" {
			msg = termtext.SanitizeTerminalText(oauthErr + ": " + desc)
		}
		http.Error(w, "OAuth-Fehler: "+msg, http.StatusBadRequest)
		s.once.Do(func() {
			s.resultCh <- pkceCallbackResult{err: fmt.Errorf("OAuth-Callback-Fehler: %s", msg)}
		})
		return
	}

	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		http.Error(w, "Fehlender OAuth-Autorisierungscode", http.StatusBadRequest)
		s.once.Do(func() {
			s.resultCh <- pkceCallbackResult{err: errors.New("OAuth-Callback enthält keinen Autorisierungscode")}
		})
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!DOCTYPE html><html lang="de"><head><meta charset="utf-8"><title>Anmeldung erfolgreich – s0lite</title></head><body><h1>Anmeldung erfolgreich</h1><p>Du kannst dieses Fenster schließen und zu s0lite zurückkehren.</p></body></html>`)

	s.once.Do(func() {
		s.resultCh <- pkceCallbackResult{code: code}
	})
}

// WaitAndExchange wartet auf den Callback-Code (oder ctx-Abbruch) und tauscht ihn über Exchange gegen Tokens.
func (s *PKCELoginSession) WaitAndExchange(ctx context.Context) (TokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return TokenResponse{}, ctx.Err()
	case res := <-s.resultCh:
		if res.err != nil {
			return TokenResponse{}, res.err
		}
		if s.exchange == nil {
			return TokenResponse{}, errors.New("kein OAuth-Token-Exchange konfiguriert")
		}
		return s.exchange(ctx, res.code, s.State, s.RedirectURI, s.CodeVerifier)
	}
}

// Close fährt den lokalen Loopback-Server herunter und schließt den Listener.
func (s *PKCELoginSession) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.srv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = s.srv.Shutdown(shutCtx)
		}
		if s.ln != nil {
			_ = s.ln.Close()
		}
	})
}
