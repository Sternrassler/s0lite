package gemini

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func setupGeminiOAuthTestPlugin(t *testing.T, adapter *Adapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.PluginRegistry) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	t.Setenv(EnvExpiresAt, "")
	t.Setenv(EnvClientID, "")
	t.Setenv(EnvClientSecret, "")
	t.Cleanup(func() {
		_ = os.Unsetenv("GEMINI_API_KEY")
		_ = os.Unsetenv(EnvAccessToken)
		_ = os.Unsetenv(EnvRefreshToken)
		_ = os.Unsetenv(EnvExpiresAt)
		_ = os.Unsetenv(EnvClientID)
		_ = os.Unsetenv(EnvClientSecret)
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if adapter == nil {
		adapter = NewAdapter()
	}
	if adapter.Config == nil {
		adapter.Config = cfg
	}
	k := core.NewKernel(cfg, hooks, cmds, plugins, nil)
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	return cfg, hooks, cmds, plugins
}

func TestGeminiOAuthPresetAndBackwardCompat(t *testing.T) {
	cfg, _, _, _ := setupGeminiOAuthTestPlugin(t, nil)

	apiProv, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("gemini-Preset fehlt nach core.config.load")
	}
	if apiProv.URL != DefaultURL || apiProv.Key != "$GEMINI_API_KEY" || apiProv.EffectiveAPI() != "gemini" {
		t.Fatalf("gemini-Preset unerwartet: %#v", apiProv)
	}

	oauthProv, ok := llm.ProviderFromConfig(cfg, OAuthPresetName)
	if !ok {
		t.Fatal("gemini-oauth-Preset fehlt nach core.config.load")
	}
	if oauthProv.URL != DefaultURL || !oauthProv.HasKey || oauthProv.Key != "" || oauthProv.EffectiveKey() != "" || oauthProv.EffectiveAPI() != "gemini" {
		t.Fatalf("gemini-oauth-Preset unerwartet: %#v", oauthProv)
	}
	if oauthProv.Extras == nil || oauthProv.Extras["auth"] != "oauth" {
		t.Fatalf("gemini-oauth Extras[auth] erwartet \"oauth\", bekam %#v", oauthProv.Extras)
	}
	if oauthProv.Reasoning.Field != "generationConfig/thinkingConfig/thinkingLevel" ||
		!slices.Equal(oauthProv.Reasoning.Levels, []string{"minimal", "low", "medium", "high"}) {
		t.Fatalf("gemini-oauth Reasoning unerwartet: %#v", oauthProv.Reasoning)
	}

	// Konfigurierbarkeit über config.json prüfen (MergeProviderPreset lässt Nutzer-Overrides gewinnen).
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			OAuthPresetName: map[string]any{
				"title": "Custom Gemini OAuth",
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	customOAuth, ok := llm.ProviderFromConfig(cfg, OAuthPresetName)
	if !ok || customOAuth.Title != "Custom Gemini OAuth" || customOAuth.Extras["auth"] != "oauth" {
		t.Fatalf("gemini-oauth Override unerwartet: %#v", customOAuth)
	}
}

func TestGeminiOAuthPKCELoopbackStateAndEnvPersistence(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var tokenHits atomic.Int32
	var gotForm url.Values

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		tokenHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		gotForm = form
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.pkce-access",
			"refresh_token": "1//pkce-refresh",
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	defer tokenSrv.Close()

	adapter := NewAdapter()
	adapter.AuthURL = "https://accounts.example/o/oauth2/v2/auth"
	adapter.TokenURL = tokenSrv.URL + "/token"
	adapter.ClientID = "test-client-id"
	adapter.ClientSecret = "test-client-secret"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, _, _, _ := setupGeminiOAuthTestPlugin(t, adapter)

	sess, err := adapter.startPKCELogin(cfg)
	if err != nil {
		t.Fatalf("startPKCELogin Fehler: %v", err)
	}
	defer sess.close()

	parsedAuth, err := url.Parse(sess.authURL)
	if err != nil {
		t.Fatalf("Auth-URL ungültig: %v", err)
	}
	q := parsedAuth.Query()
	if q.Get("response_type") != "code" ||
		q.Get("client_id") != "test-client-id" ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" ||
		q.Get("state") == "" ||
		!strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") {
		t.Fatalf("PKCE Auth-URL Parameter unvollständig: %v", q)
	}

	httpClient := &http.Client{Timeout: 5 * time.Second}

	// 1. Ungültiger State muss mit HTTP 400 abgelehnt werden und darf keinen Token-Exchange auslösen.
	badCB, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		t.Fatal(err)
	}
	badQ := badCB.Query()
	badQ.Set("code", "evil-code")
	badQ.Set("state", "wrong-state")
	badCB.RawQuery = badQ.Encode()
	badResp, err := httpClient.Get(badCB.String())
	if err != nil {
		t.Fatalf("Callback mit falschem State Fehler: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Falscher State HTTP-Status = %d, erwartet 400", badResp.StatusCode)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("Falscher State darf keinen Token-Exchange auslösen (hits=%d)", tokenHits.Load())
	}

	// 2. Gültiger Callback liefert Code an Loopback-Server -> Exchange mit S256-Verifier.
	goodCB, _ := url.Parse(q.Get("redirect_uri"))
	goodQ := goodCB.Query()
	goodQ.Set("code", "auth-code-pkce")
	goodQ.Set("state", q.Get("state"))
	goodCB.RawQuery = goodQ.Encode()
	goodResp, err := httpClient.Get(goodCB.String())
	if err != nil {
		t.Fatalf("Gültiger Callback Fehler: %v", err)
	}
	_ = goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("Gültiger Callback HTTP-Status = %d, erwartet 200", goodResp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := sess.waitAndExchange(ctx); err != nil {
		t.Fatalf("waitAndExchange Fehler: %v", err)
	}

	if tokenHits.Load() != 1 {
		t.Fatalf("Token-Endpoint Aufrufe = %d, erwartet 1", tokenHits.Load())
	}
	if gotForm.Get("grant_type") != "authorization_code" ||
		gotForm.Get("code") != "auth-code-pkce" ||
		gotForm.Get("redirect_uri") != q.Get("redirect_uri") ||
		gotForm.Get("client_id") != "test-client-id" ||
		gotForm.Get("client_secret") != "test-client-secret" {
		t.Fatalf("Token-Exchange Formular unerwartet: %v", gotForm)
	}
	verifier := gotForm.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if verifier == "" || expectedChallenge != q.Get("code_challenge") {
		t.Fatalf("PKCE S256 Verifier passt nicht zur Challenge: verifier=%q got=%q want=%q", verifier, expectedChallenge, q.Get("code_challenge"))
	}

	envPath := filepath.Join(cfg.Closest(), ".env")
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("os.Stat(%s) Fehler: %v", envPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}
	envMap := cfg.Env()
	wantExp := strconv.FormatInt(fakeNow.Add(3600*time.Second).Unix(), 10)
	if envMap[EnvAccessToken] != "ya29.pkce-access" ||
		envMap[EnvRefreshToken] != "1//pkce-refresh" ||
		envMap[EnvExpiresAt] != wantExp {
		t.Fatalf("Gespeicherte OAuth-Tokens in .env unerwartet: %#v", envMap)
	}
}

func TestGeminiOAuthAutoRefreshSkipMissingAndConcurrency(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var refreshHits atomic.Int32
	var gotAuthHeaders []string
	var gotGoogKeys []string
	var headerMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			n := refreshHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(raw))
			if form.Get("grant_type") != "refresh_token" {
				http.Error(w, "bad grant_type", http.StatusBadRequest)
				return
			}
			time.Sleep(15 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.refreshed-" + strconv.Itoa(int(n)),
				"refresh_token": "1//rt-rotated-" + strconv.Itoa(int(n)),
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			headerMu.Lock()
			gotAuthHeaders = append(gotAuthHeaders, r.Header.Get("Authorization"))
			gotGoogKeys = append(gotGoogKeys, r.Header.Get("x-goog-api-key"))
			headerMu.Unlock()
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.TokenURL = srv.URL + "/token"
	adapter.ClientID = "cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupGeminiOAuthTestPlugin(t, adapter)
	prov, ok := llm.ProviderFromConfig(cfg, OAuthPresetName)
	if !ok {
		t.Fatal("gemini-oauth Preset fehlt")
	}
	prov.URL = srv.URL

	// 1. Ablauf in 30s (< 60s) -> Auto-Refresh + Rotation + 0600 Persistenz.
	if err := cfg.SetEnv(EnvAccessToken, "ya29.expiring"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "1//rt-initial"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(30*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	models, err := client.Models(context.Background(), prov)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if !slices.Equal(models, []string{"gemini-2.5-pro"}) {
		t.Fatalf("Models unerwartet: %v", models)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Auto-Refresh Aufrufe = %d, erwartet 1", refreshHits.Load())
	}
	if gotAuthHeaders[0] != "Bearer ya29.refreshed-1" || gotGoogKeys[0] != "" {
		t.Fatalf("Header unerwartet: auth=%q x-goog-api-key=%q", gotAuthHeaders[0], gotGoogKeys[0])
	}

	envPath := filepath.Join(cfg.Closest(), ".env")
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != "ya29.refreshed-1" || envMap[EnvRefreshToken] != "1//rt-rotated-1" {
		t.Fatalf("Rotierte Tokens in .env unerwartet: %#v", envMap)
	}

	// 2. Frisches Token (3600s) -> Skip Refresh.
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("2. Models Fehler: %v", err)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Frisches Token hätte keinen Refresh auslösen dürfen (hits=%d)", refreshHits.Load())
	}

	// 3. Fehlendes Access-Token bei vorhandenem Refresh-Token -> Refresh.
	if err := cfg.SetEnv(EnvAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	_ = os.Unsetenv(EnvAccessToken)
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("3. Models (fehlendes Access-Token) Fehler: %v", err)
	}
	if refreshHits.Load() != 2 {
		t.Fatalf("Fehlendes Access-Token hätte Refresh auslösen müssen (hits=%d)", refreshHits.Load())
	}

	// 4. Nebenläufige Requests bei ablaufendem Token -> Mutex verhindert doppelten Refresh.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(10*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := adapter.ensureFreshToken(context.Background(), cfg); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Nebenläufiger Refresh Fehler: %v", err)
	}
	if refreshHits.Load() != 3 {
		t.Fatalf("Mutex hätte genau 1 weiteren Refresh erlauben dürfen (hits=%d)", refreshHits.Load())
	}
}

func TestGeminiOAuthBearerVsAPIKeyHeaders(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var seen []struct {
		auth    string
		googKey string
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, struct {
			auth    string
			googKey string
		}{
			auth:    r.Header.Get("Authorization"),
			googKey: r.Header.Get("x-goog-api-key"),
		})
		_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-flash","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupGeminiOAuthTestPlugin(t, adapter)
	if err := cfg.SetEnv(EnvAccessToken, "ya29.sub-token"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "1//sub-refresh"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())

	// 1. Standard gemini Preset mit GEMINI_API_KEY -> x-goog-api-key (auch wenn OAuth-Tokens in .env stehen).
	t.Setenv("GEMINI_API_KEY", "AIza-api-key")
	apiProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	apiProv.URL = srv.URL
	if _, err := client.Models(context.Background(), apiProv); err != nil {
		t.Fatalf("API-Key Models Fehler: %v", err)
	}

	// 2. gemini-oauth Preset -> Bearer Token und explizit kein x-goog-api-key (selbst wenn gesetzt).
	oauthProv, _ := llm.ProviderFromConfig(cfg, OAuthPresetName)
	oauthProv.URL = srv.URL
	oauthProv.Headers = map[string]string{"x-goog-api-key": "should-be-stripped"}
	if _, err := client.Models(context.Background(), oauthProv); err != nil {
		t.Fatalf("OAuth Preset Models Fehler: %v", err)
	}

	// 3. Custom Provider mit Extras["auth"] == "oauth" -> Bearer Token.
	customOAuth := llm.Provider{
		Name:   "google-ai-ultra",
		URL:    srv.URL,
		Key:    "$GEMINI_API_KEY",
		HasKey: true,
		API:    "gemini",
		Extras: map[string]any{"auth": "oauth"},
	}
	if _, err := client.Models(context.Background(), customOAuth); err != nil {
		t.Fatalf("Extras[auth]=oauth Models Fehler: %v", err)
	}

	// 4. gemini Preset ohne API-Key (leer) bei vorhandenen OAuth-Tokens -> Bearer Token.
	t.Setenv("GEMINI_API_KEY", "")
	if _, err := client.Models(context.Background(), apiProv); err != nil {
		t.Fatalf("Leerer API-Key + OAuth Models Fehler: %v", err)
	}

	if len(seen) != 4 {
		t.Fatalf("Erwartete 4 Requests, bekam %d", len(seen))
	}
	if seen[0].googKey != "AIza-api-key" || seen[0].auth != "" {
		t.Fatalf("#1 API-Key Header unerwartet: %+v", seen[0])
	}
	for i := 1; i <= 3; i++ {
		if seen[i].auth != "Bearer ya29.sub-token" || seen[i].googKey != "" {
			t.Fatalf("#%d OAuth Header unerwartet: %+v", i+1, seen[i])
		}
	}
}

func TestGeminiOAuthChooseProviderDialogKeepNewEscCLINoLoginAndSanitize(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var tokenHits atomic.Int32

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		n := tokenHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.dialog-" + strconv.Itoa(int(n)),
			"refresh_token": "1//dialog-rt-" + strconv.Itoa(int(n)),
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	adapter := NewAdapter()
	// Enthält gezielt Steuersequenzen zur Prüfung von core.SanitizeTerminalText.
	adapter.AuthURL = "https://auth.example/o/oauth2/v2/auth\x1b]0;evil\x07\x1b[31m"
	adapter.TokenURL = tokenSrv.URL + "/token"
	adapter.ClientID = "dialog-client"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, cmds, _ := setupGeminiOAuthTestPlugin(t, adapter)
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, tokenSrv.Client()), ui)
	modelExt.Register(hooks, cmds)

	// 1. CLI `/provider gemini-oauth` startet KEINEN OAuth-Login.
	if code, err := cmds.Run(context.Background(), "/provider gemini-oauth"); err != nil || code != 0 {
		t.Fatalf("/provider gemini-oauth Fehler (%d, %v)", code, err)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("CLI /provider gemini-oauth darf keinen Login starten (tokenHits=%d)", tokenHits.Load())
	}
	if prov, _ := modelExt.ActiveSelection(); prov != OAuthPresetName {
		t.Fatalf("Provider = %q, erwartet %q", prov, OAuthPresetName)
	}

	// 2. choose_provider bei input.asking == false startet ebenfalls keinen Login.
	callRes, err := hooks.InvokeContext(context.Background(), "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return OAuthPresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || callRes != OAuthPresetName || tokenHits.Load() != 0 {
		t.Fatalf("Nicht-interaktives choose_provider darf keinen Login starten: res=%v err=%v hits=%d", callRes, err, tokenHits.Load())
	}

	// 3. Interaktives /provider -> gemini-oauth -> PKCE-Dialog (Sanitized Auth-URL -> Loopback Callback -> 0600 .env).
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var seenNote string
	var cbErr atomic.Value
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*extensions.Box)
		if box.Label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		_, seenNote = box.Snapshot()

		var authURLStr string
		for _, field := range strings.Fields(seenNote) {
			if strings.HasPrefix(field, "https://") || strings.HasPrefix(field, "http://") {
				authURLStr = field
				break
			}
		}
		if authURLStr != "" {
			go func(rawURL string) {
				u, parseErr := url.Parse(rawURL)
				if parseErr != nil {
					cbErr.Store(parseErr.Error())
					return
				}
				cbURL, parseErr := url.Parse(u.Query().Get("redirect_uri"))
				if parseErr != nil {
					cbErr.Store(parseErr.Error())
					return
				}
				cq := cbURL.Query()
				cq.Set("code", "dialog-auth-code")
				cq.Set("state", u.Query().Get("state"))
				cbURL.RawQuery = cq.Encode()
				resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbURL.String())
				if getErr != nil {
					cbErr.Store(getErr.Error())
					return
				}
				_ = resp.Body.Close()
			}(authURLStr)
		}

		<-c.Context.Done()
		return c.Context.Err()
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider gemini-oauth Fehler (%d, %v)", code, err)
	}
	if v := cbErr.Load(); v != nil {
		t.Fatalf("Loopback-Callback Fehler: %v", v)
	}
	if !strings.Contains(seenNote, "https://auth.example/o/oauth2/v2/auth") {
		t.Fatalf("Auth-URL fehlt in Dialog-Note: %q", seenNote)
	}
	if strings.Contains(seenNote, "\x1b") || strings.Contains(seenNote, "\x07") {
		t.Fatalf("Dialog-Note enthält unbereinigte Steuerzeichen: %q", seenNote)
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != "ya29.dialog-1" || envMap[EnvRefreshToken] != "1//dialog-rt-1" || envMap[EnvExpiresAt] == "" {
		t.Fatalf("Tokens nach Dialog-Login unerwartet: %#v", envMap)
	}
	envPath := filepath.Join(cfg.Closest(), ".env")
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}

	// 4. Vorhandene Tokens -> keep/new-Dialog -> "keep" behält Tokens ohne neuen Exchange.
	hitsBeforeKeep := tokenHits.Load()
	hooks.Clear("input.run")
	var sawKeepChoice bool
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*extensions.Box)
		if box.Label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		if len(box.Choices) == 2 && box.Choices[0].Value == "keep" && box.Choices[1].Value == "new" {
			sawKeepChoice = true
			c.SetResult("keep")
			return nil
		}
		return extensions.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider keep Fehler (%d, %v)", code, err)
	}
	if !sawKeepChoice || tokenHits.Load() != hitsBeforeKeep {
		t.Fatalf("keep hätte bestehenden Login beibehalten müssen: saw=%v hits=%d->%d", sawKeepChoice, hitsBeforeKeep, tokenHits.Load())
	}

	// 5. "new" -> Esc während Warten auf Loopback-Callback bricht mit call.SetResult("") ohne Provider-Wechsel ab.
	if err := cfg.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*extensions.Box)
		if box.Label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		if len(box.Choices) == 2 && box.Choices[0].Value == "keep" {
			c.SetResult("new")
			return nil
		}
		return extensions.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc-Abbruch während Login hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc-Abbruch darf Provider nicht gewechselt werden: %q", prov)
	}
	if envMap := cfg.Env(); envMap[EnvAccessToken] != "ya29.dialog-1" {
		t.Fatalf("Bestehende Tokens hätten bei Esc erhalten bleiben müssen: %#v", envMap)
	}

	// 6. Esc direkt im keep/new-Dialog bricht ebenfalls ohne Provider-Wechsel ab.
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*extensions.Box)
		if box.Label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		return extensions.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc im keep/new-Dialog hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc im keep/new-Dialog darf Provider nicht gewechselt werden: %q", prov)
	}
}
