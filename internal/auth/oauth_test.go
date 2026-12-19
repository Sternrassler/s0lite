package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestFileTokenStoreSaveLoadDelete(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewFileTokenStore(dir)
	ctx := context.Background()

	want := TokenSet{
		AccessToken:  "acc-123",
		RefreshToken: "ref-456",
		TokenType:    "Bearer",
		ExpiresAt:    time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC),
		Scopes:       []string{"read", "write"},
	}

	if err := store.Save(ctx, "google/stitch:prod", want); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	path := filepath.Join(dir, "auth", "google_stitch_prod.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s) failed: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("unexpected file perm: got %o want 0600", perm)
	}

	got, ok, err := store.Load(ctx, "google/stitch:prod")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !ok {
		t.Fatal("expected token to be found")
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken {
		t.Fatalf("mismatch: got %+v want %+v", got, want)
	}

	if err := store.Delete(ctx, "google/stitch:prod"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	_, ok, err = store.Load(ctx, "google/stitch:prod")
	if err != nil {
		t.Fatalf("Load after delete failed: %v", err)
	}
	if ok {
		t.Fatal("expected token to be deleted")
	}
}

func TestManagerGetTokenMissingAuth(t *testing.T) {
	t.Parallel()
	store := NewFileTokenStore(t.TempDir())
	mgr := NewManager(store)
	_, err := mgr.GetToken(context.Background(), OAuthConfig{ProviderID: "stitch"})
	if !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("expected ErrNotAuthenticated, got %v", err)
	}
}

func TestManagerGetTokenValidAndAutoRefresh(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var refreshCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Fatalf("unexpected grant_type: %s", r.Form.Get("grant_type"))
		}
		if r.Form.Get("refresh_token") != "ref-1" {
			t.Fatalf("unexpected refresh_token: %s", r.Form.Get("refresh_token"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "acc-new",
			"expires_in":   3600,
			"token_type":   "Bearer",
		})
	}))
	defer srv.Close()

	store := NewFileTokenStore(t.TempDir())
	mgr := NewManager(store)
	mgr.HTTPClient = srv.Client()
	mgr.Now = func() time.Time { return now }

	ctx := context.Background()
	cfg := OAuthConfig{
		ProviderID: "github",
		TokenURL:   srv.URL,
		ClientID:   "cid-1",
	}

	// 1. Gültiges Token wird ohne Refresh zurückgegeben.
	if err := store.Save(ctx, "github", TokenSet{
		AccessToken:  "acc-valid",
		RefreshToken: "ref-1",
		ExpiresAt:    now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := mgr.GetToken(ctx, cfg)
	if err != nil {
		t.Fatalf("GetToken valid: %v", err)
	}
	if tok.AccessToken != "acc-valid" || refreshCalls.Load() != 0 {
		t.Fatalf("expected cached token without refresh, got %+v calls=%d", tok, refreshCalls.Load())
	}

	// 2. Token im Refresh-Fenster (< 60s) löst Refresh aus und behält RefreshToken.
	if err := store.Save(ctx, "github", TokenSet{
		AccessToken:  "acc-expiring",
		RefreshToken: "ref-1",
		ExpiresAt:    now.Add(30 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	tok, err = mgr.GetToken(ctx, cfg)
	if err != nil {
		t.Fatalf("GetToken refresh: %v", err)
	}
	if tok.AccessToken != "acc-new" || tok.RefreshToken != "ref-1" || refreshCalls.Load() != 1 {
		t.Fatalf("unexpected refreshed token: %+v calls=%d", tok, refreshCalls.Load())
	}
}

func TestManagerStartLoopbackLoginPKCE(t *testing.T) {
	t.Parallel()
	var capturedChallenge string

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" {
			t.Fatalf("unexpected grant_type: %s", r.Form.Get("grant_type"))
		}
		if r.Form.Get("code") != "auth-code-xyz" {
			t.Fatalf("unexpected code: %s", r.Form.Get("code"))
		}
		verifier := r.Form.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if gotChallenge != capturedChallenge {
			t.Fatalf("PKCE mismatch: got %s want %s", gotChallenge, capturedChallenge)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "acc-login",
			"refresh_token": "ref-login",
			"expires_in":    1800,
			"token_type":    "Bearer",
			"scope":         "openid profile",
		})
	}))
	defer tokenSrv.Close()

	store := NewFileTokenStore(t.TempDir())
	mgr := NewManager(store)
	mgr.HTTPClient = tokenSrv.Client()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := OAuthConfig{
		ProviderID:      "stitch",
		AuthURL:         "https://auth.example.test/authorize",
		TokenURL:        tokenSrv.URL,
		ClientID:        "client-stitch",
		Scopes:          []string{"openid", "profile"},
		ExtraAuthParams: map[string]string{"access_type": "offline"},
	}

	tok, err := mgr.StartLoopbackLogin(ctx, cfg, func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		q := u.Query()
		capturedChallenge = q.Get("code_challenge")
		if q.Get("access_type") != "offline" {
			return errors.New("missing access_type=offline")
		}
		redirectURI := q.Get("redirect_uri")
		state := q.Get("state")

		go func() {
			cbURL, _ := url.Parse(redirectURI)
			cbQ := cbURL.Query()
			cbQ.Set("code", "auth-code-xyz")
			cbQ.Set("state", state)
			cbURL.RawQuery = cbQ.Encode()
			resp, reqErr := http.Get(cbURL.String())
			if reqErr == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	})
	if err != nil {
		t.Fatalf("StartLoopbackLogin failed: %v", err)
	}
	if tok.AccessToken != "acc-login" || tok.RefreshToken != "ref-login" {
		t.Fatalf("unexpected token: %+v", tok)
	}
}

func TestManagerStartLoopbackLoginInvalidState(t *testing.T) {
	t.Parallel()
	store := NewFileTokenStore(t.TempDir())
	mgr := NewManager(store)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cfg := OAuthConfig{
		ProviderID: "stitch",
		AuthURL:    "https://auth.example.test/authorize",
		TokenURL:   "https://auth.example.test/token",
		ClientID:   "client-stitch",
	}

	_, err := mgr.StartLoopbackLogin(ctx, cfg, func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		redirectURI := u.Query().Get("redirect_uri")
		go func() {
			cbURL, _ := url.Parse(redirectURI)
			cbQ := cbURL.Query()
			cbQ.Set("code", "auth-code-xyz")
			cbQ.Set("state", "wrong-state")
			cbURL.RawQuery = cbQ.Encode()
			resp, reqErr := http.Get(cbURL.String())
			if reqErr == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	})
	if err == nil {
		t.Fatal("expected error for invalid state")
	}
}
