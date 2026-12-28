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

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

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
	t.Setenv(EnvScopes, "")
	t.Cleanup(func() {
		_ = os.Unsetenv("GEMINI_API_KEY")
		_ = os.Unsetenv(EnvAccessToken)
		_ = os.Unsetenv(EnvRefreshToken)
		_ = os.Unsetenv(EnvExpiresAt)
		_ = os.Unsetenv(EnvClientID)
		_ = os.Unsetenv(EnvClientSecret)
		_ = os.Unsetenv(EnvScopes)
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
	var formMu sync.Mutex
	var gotForm url.Values

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		tokenHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		formMu.Lock()
		gotForm = form
		formMu.Unlock()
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
	defer sess.Close()

	parsedAuth, err := url.Parse(sess.AuthURL)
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
	goodBody, _ := io.ReadAll(goodResp.Body)
	_ = goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("Gültiger Callback HTTP-Status = %d, erwartet 200", goodResp.StatusCode)
	}
	if !strings.Contains(string(goodBody), `lang="de"`) || !strings.Contains(string(goodBody), "<title>") {
		t.Fatalf("Erfolgsseite fehlen lang/title: %q", string(goodBody))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := sess.WaitAndExchange(ctx); err != nil {
		t.Fatalf("waitAndExchange Fehler: %v", err)
	}

	if tokenHits.Load() != 1 {
		t.Fatalf("Token-Endpoint Aufrufe = %d, erwartet 1", tokenHits.Load())
	}
	formMu.Lock()
	capturedForm := gotForm
	formMu.Unlock()
	if capturedForm.Get("grant_type") != "authorization_code" ||
		capturedForm.Get("code") != "auth-code-pkce" ||
		capturedForm.Get("redirect_uri") != q.Get("redirect_uri") ||
		capturedForm.Get("client_id") != "test-client-id" ||
		capturedForm.Get("client_secret") != "test-client-secret" {
		t.Fatalf("Token-Exchange Formular unerwartet: %v", capturedForm)
	}
	verifier := capturedForm.Get("code_verifier")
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
	headerMu.Lock()
	firstAuth := gotAuthHeaders[0]
	firstGoogKey := gotGoogKeys[0]
	headerMu.Unlock()
	if firstAuth != "Bearer ya29.refreshed-1" || firstGoogKey != "" {
		t.Fatalf("Header unerwartet: auth=%q x-goog-api-key=%q", firstAuth, firstGoogKey)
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
	for range 5 {
		wg.Go(func() {
			if _, err := adapter.ensureFreshToken(context.Background(), cfg); err != nil {
				errs <- err
			}
		})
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
	type seenReq struct {
		auth    string
		googKey string
	}
	var seenMu sync.Mutex
	var seen []seenReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		seen = append(seen, seenReq{
			auth:    r.Header.Get("Authorization"),
			googKey: r.Header.Get("x-goog-api-key"),
		})
		seenMu.Unlock()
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

	// 4. gemini Preset mit DefaultURL (Google-API-Host) ohne API-Key bei vorhandenen OAuth-Tokens -> Bearer Token (offline per RoundTripper).
	t.Setenv("GEMINI_API_KEY", "")
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	googleHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			cloned := r.Clone(r.Context())
			cloned.URL.Scheme = srvURL.Scheme
			cloned.URL.Host = srvURL.Host
			cloned.Host = srvURL.Host
			tr := srv.Client().Transport
			if tr == nil {
				tr = http.DefaultTransport
			}
			return tr.RoundTrip(cloned)
		}),
	}
	googleClient := llm.NewClient(cfg, hooks, googleHTTP)
	defaultAPIProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	if _, err := googleClient.Models(context.Background(), defaultAPIProv); err != nil {
		t.Fatalf("Leerer API-Key + Google-API-Host OAuth Models Fehler: %v", err)
	}

	// 5. Fremdhost (nicht *.googleapis.com) mit leerem API-Key darf Google-OAuth-Token NICHT leaken.
	foreignProv := llm.Provider{
		Name:   "local-proxy",
		URL:    srv.URL,
		Key:    "",
		HasKey: true,
		API:    "gemini",
	}
	if _, err := client.Models(context.Background(), foreignProv); err != nil {
		t.Fatalf("Fremdhost Models Fehler: %v", err)
	}
	if _, err := client.Models(context.Background(), apiProv); err != nil {
		t.Fatalf("gemini Preset mit überschriebener Nicht-Google-URL Fehler: %v", err)
	}

	seenMu.Lock()
	snapshot := append([]seenReq(nil), seen...)
	seenMu.Unlock()

	if len(snapshot) != 6 {
		t.Fatalf("Erwartete 6 Requests, bekam %d", len(snapshot))
	}
	if snapshot[0].googKey != "AIza-api-key" || snapshot[0].auth != "" {
		t.Fatalf("#1 API-Key Header unerwartet: %+v", snapshot[0])
	}
	for i := 1; i <= 3; i++ {
		if snapshot[i].auth != "Bearer ya29.sub-token" || snapshot[i].googKey != "" {
			t.Fatalf("#%d OAuth Header unerwartet: %+v", i+1, snapshot[i])
		}
	}
	for i := 4; i <= 5; i++ {
		if snapshot[i].auth != "" || snapshot[i].googKey != "" {
			t.Fatalf("#%d Fremdhost darf keinen Google-OAuth-Token erhalten: %+v", i+1, snapshot[i])
		}
	}
}

func testGeminiDialogInfo(t *testing.T, arg any) (label string, choices []core.Choice, note string, ok bool) {
	t.Helper()
	switch b := arg.(type) {
	case *core.Box:
		ch, n := b.Snapshot()
		return b.DialogLabel(), ch, n, true
	case *tui.Box:
		ch, n := b.Snapshot()
		return b.DialogLabel(), ch, n, true
	default:
		t.Errorf("unerwarteter Dialog-Typ %T", arg)
		return "", nil, "", false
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
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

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
	var noteMu sync.Mutex
	var seenNote string
	var cbErr atomic.Value
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, _, note, ok := testGeminiDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		noteMu.Lock()
		seenNote = note
		noteMu.Unlock()

		var authURLStr string
		for field := range strings.FieldsSeq(note) {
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
	noteMu.Lock()
	capturedNote := seenNote
	noteMu.Unlock()
	if !strings.Contains(capturedNote, "https://auth.example/o/oauth2/v2/auth") {
		t.Fatalf("Auth-URL fehlt in Dialog-Note: %q", capturedNote)
	}
	if strings.Contains(capturedNote, "\x1b") || strings.Contains(capturedNote, "\x07") {
		t.Fatalf("Dialog-Note enthält unbereinigte Steuerzeichen: %q", capturedNote)
	}
	if !strings.Contains(stdout.String(), "https://auth.example/o/oauth2/v2/auth") ||
		strings.Contains(stdout.String(), "\x1b") || strings.Contains(stdout.String(), "\x07") {
		t.Fatalf("UI-Ausgabe muss bereinigte Auth-URL für schmale Terminals enthalten: %q", stdout.String())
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
	var sawKeepChoice atomic.Bool
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, choices, _, ok := testGeminiDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" && choices[1].Value == "new" {
			sawKeepChoice.Store(true)
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider keep Fehler (%d, %v)", code, err)
	}
	if !sawKeepChoice.Load() || tokenHits.Load() != hitsBeforeKeep {
		t.Fatalf("keep hätte bestehenden Login beibehalten müssen: saw=%v hits=%d->%d", sawKeepChoice.Load(), hitsBeforeKeep, tokenHits.Load())
	}

	// 5. "new" -> Esc während Warten auf Loopback-Callback bricht mit call.SetResult("") ohne Provider-Wechsel ab.
	if err := cfg.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, choices, _, ok := testGeminiDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("new")
			return nil
		}
		return core.ErrDialogCancelled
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
		label, _, _, ok := testGeminiDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(OAuthPresetName)
			return nil
		}
		return core.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc im keep/new-Dialog hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc im keep/new-Dialog darf Provider nicht gewechselt werden: %q", prov)
	}
}

func TestGeminiOAuthErrorPathsExpiryClientIDSuppressionAndCallback(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)

	// 1. DefaultScopes nach Least-Privilege (kein breiter cloud-platform-Scope).
	for _, sc := range DefaultScopes {
		if strings.Contains(sc, "cloud-platform") {
			t.Fatalf("DefaultScopes sollte nicht cloud-platform enthalten: %v", DefaultScopes)
		}
	}

	// 2. Fehlende Client-ID bricht vor Listener-Start klar mit Hinweis auf GOOGLE_OAUTH_CLIENT_ID ab.
	noClientAdapter := NewAdapter()
	noClientCfg, _, _, _ := setupGeminiOAuthTestPlugin(t, noClientAdapter)
	if _, err := noClientAdapter.startPKCELogin(noClientCfg); err == nil ||
		!strings.Contains(err.Error(), EnvClientID) ||
		!strings.Contains(err.Error(), EnvClientSecret) {
		t.Fatalf("Fehlende Client-ID hätte klaren Fehler mit %s/%s liefern müssen, bekam: %v", EnvClientID, EnvClientSecret, err)
	}

	// 3. TokenExpiringSoon bei fehlendem/ungültigem EXPIRES_AT -> true.
	if !auth.TokenExpiringSoon("", fakeNow, RefreshSkew) || !auth.TokenExpiringSoon("not-a-timestamp", fakeNow, RefreshSkew) {
		t.Fatal("TokenExpiringSoon muss bei fehlendem oder unparsebarem Ablaufzeitpunkt true liefern")
	}

	var apiHits atomic.Int32
	var refreshHits atomic.Int32
	var failRefresh atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			refreshHits.Add(1)
			if failRefresh.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_grant",
					"error_description": "Token has been revoked",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.recovered",
				"refresh_token": "1//recovered-rt",
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			apiHits.Add(1)
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.AuthURL = "https://auth.example/o/oauth2/v2/auth"
	adapter.TokenURL = srv.URL + "/token"
	adapter.ClientID = "test-cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupGeminiOAuthTestPlugin(t, adapter)
	client := llm.NewClient(cfg, hooks, srv.Client())
	oauthProv, _ := llm.ProviderFromConfig(cfg, OAuthPresetName)
	oauthProv.URL = srv.URL

	// 4. gemini-oauth ohne Tokens -> klarer Fehler, kein anonymer API-Request.
	_, err := client.Models(context.Background(), oauthProv)
	if err == nil || !strings.Contains(err.Error(), "/provider") {
		t.Fatalf("Fehlende Tokens hätten klaren Login-Fehler liefern müssen, bekam: %v", err)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("Ohne Tokens darf kein API-Request rausgehen (apiHits=%d)", apiHits.Load())
	}

	// 5. Abgelaufenes Access-Token ohne Refresh-Token -> klarer Fehler statt stiller Weiterverwendung.
	if err := cfg.SetEnv(EnvAccessToken, "ya29.expired-only"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	_, err = client.Models(context.Background(), oauthProv)
	if err == nil || !strings.Contains(err.Error(), "abgelaufen") || !strings.Contains(err.Error(), "/provider") {
		t.Fatalf("Abgelaufenes Access-Token ohne Refresh-Token hätte klaren Fehler liefern müssen, bekam: %v", err)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("Mit abgelaufenem Access-Token ohne Refresh darf kein API-Request rausgehen (apiHits=%d)", apiHits.Load())
	}

	// 6. Fehlendes EXPIRES_AT bei vorhandenem Refresh-Token -> automatischer Refresh statt stillem Weiterreichen.
	if err := cfg.SetEnv(EnvAccessToken, "ya29.manual-no-exp"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "1//manual-rt"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, ""); err != nil {
		t.Fatal(err)
	}
	_ = os.Unsetenv(EnvExpiresAt)
	if _, err := client.Models(context.Background(), oauthProv); err != nil {
		t.Fatalf("Refresh bei fehlendem EXPIRES_AT Fehler: %v", err)
	}
	if refreshHits.Load() != 1 || apiHits.Load() != 1 {
		t.Fatalf("Fehlendes EXPIRES_AT hätte 1 Refresh + 1 API-Aufruf auslösen müssen (refresh=%d api=%d)", refreshHits.Load(), apiHits.Load())
	}

	// 7. Fehlgeschlagener Refresh (invalid_grant) liefert Re-Login-Hinweis.
	failRefresh.Store(true)
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(10*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	_, err = client.Models(context.Background(), oauthProv)
	if err == nil || !strings.Contains(err.Error(), "Token has been revoked") || !strings.Contains(err.Error(), "/provider") {
		t.Fatalf("Refresh-Fehler hätte Ursache und Re-Login-Hinweis enthalten müssen, bekam: %v", err)
	}

	// 8. WithAskingSuppressed unterdrückt interaktiven OAuth-Dialog (core.Asking).
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var dialogRan atomic.Bool
	hooks.Before("input.run", 0, func(_ *core.Call) error {
		dialogRan.Store(true)
		return core.ErrDialogCancelled
	})
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	res, err := hooks.InvokeContext(suppressedCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return OAuthPresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || res != OAuthPresetName || dialogRan.Load() {
		t.Fatalf("WithAskingSuppressed hätte Dialog unterdrücken müssen: res=%v err=%v dialogRan=%v", res, err, dialogRan.Load())
	}

	// 9. Callback mit gültigem State aber fehlendem code beendet waitAndExchange sofort statt zu hängen.
	sess, err := adapter.startPKCELogin(cfg)
	if err != nil {
		t.Fatalf("startPKCELogin Fehler: %v", err)
	}
	defer sess.Close()
	parsedAuth, err := url.Parse(sess.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	missingCodeCB, _ := url.Parse(parsedAuth.Query().Get("redirect_uri"))
	mcq := missingCodeCB.Query()
	mcq.Set("state", parsedAuth.Query().Get("state"))
	missingCodeCB.RawQuery = mcq.Encode()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(missingCodeCB.String())
	if err != nil {
		t.Fatalf("Callback ohne code Fehler: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("Callback ohne code HTTP-Status = %d, erwartet 400", resp.StatusCode)
	}
	cbCtx, cbCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cbCancel()
	if _, err := sess.WaitAndExchange(cbCtx); err == nil || !strings.Contains(err.Error(), "Autorisierungscode") {
		t.Fatalf("waitAndExchange hätte fehlenden code sofort melden müssen, bekam: %v", err)
	}

	// 10. Login-Timeout liefert verständliche deutsche Meldung statt "context deadline exceeded".
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = cfg.SetEnv(EnvRefreshToken, "")
	_ = cfg.SetEnv(EnvExpiresAt, "")
	_ = os.Unsetenv(EnvAccessToken)
	_ = os.Unsetenv(EnvRefreshToken)
	_ = os.Unsetenv(EnvExpiresAt)
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		<-c.Context.Done()
		return c.Context.Err()
	})
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer timeoutCancel()
	_, err = hooks.InvokeContext(timeoutCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return OAuthPresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err == nil || !strings.Contains(err.Error(), "Zeitüberschreitung beim Warten auf die Browser-Anmeldung") {
		t.Fatalf("Login-Timeout hätte verständliche deutsche Meldung liefern müssen, bekam: %v", err)
	}
}

func TestGeminiOAuthConfigConsistencyWithoutInjectedConfig(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var refreshHits atomic.Int32
	var gotAuth atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			n := refreshHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.localdir-" + strconv.Itoa(int(n)),
				"refresh_token": "1//localdir-rt-" + strconv.Itoa(int(n)),
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			gotAuth.Store(r.Header.Get("Authorization"))
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	home := filepath.Join(t.TempDir(), "s0home")
	localDir := filepath.Join(t.TempDir(), "custom-local")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	t.Setenv(EnvExpiresAt, "")
	t.Setenv(EnvClientID, "")
	t.Setenv(EnvClientSecret, "")
	t.Setenv(EnvScopes, "")
	t.Cleanup(func() {
		_ = os.Unsetenv("GEMINI_API_KEY")
		_ = os.Unsetenv(EnvAccessToken)
		_ = os.Unsetenv(EnvRefreshToken)
		_ = os.Unsetenv(EnvExpiresAt)
		_ = os.Unsetenv(EnvClientID)
		_ = os.Unsetenv(EnvClientSecret)
		_ = os.Unsetenv(EnvScopes)
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), localDir, hooks)
	if err != nil {
		t.Fatal(err)
	}

	// Adapter.Config bleibt bewusst nil (Produktionsmodus): onConfigLoad/onChooseProvider und onLLMAuth
	// müssen dieselbe *core.Config (mit localDir/.env) verwenden.
	adapter := NewAdapter()
	adapter.TokenURL = srv.URL + "/token"
	adapter.ClientID = "prod-client"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	k := core.NewKernel(cfg, hooks, cmds, plugins, nil)
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}

	if err := cfg.SetEnv(EnvAccessToken, "ya29.expiring-local"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "1//rt-local"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(20*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	oauthProv, _ := llm.ProviderFromConfig(cfg, OAuthPresetName)
	oauthProv.URL = srv.URL
	client := llm.NewClient(cfg, hooks, srv.Client())
	if _, err := client.Models(context.Background(), oauthProv); err != nil {
		t.Fatalf("Models im Produktionsmodus (Adapter.Config == nil) Fehler: %v", err)
	}
	if gotAuth.Load() != "Bearer ya29.localdir-1" {
		t.Fatalf("Authorization Header unerwartet: %v", gotAuth.Load())
	}
	if _, err := os.Stat(filepath.Join(localDir, ".env")); err != nil {
		t.Fatalf("Rotierte Tokens hätten in localDir/.env geschrieben werden müssen: %v", err)
	}
	if envMap := cfg.Env(); envMap[EnvRefreshToken] != "1//localdir-rt-1" {
		t.Fatalf("Rotiertes Refresh-Token fehlt in localDir/.env: %#v", envMap)
	}
}

func TestGeminiCheckAuthReadyOAuthAndPrecedenceScenarios(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupGeminiOAuthTestPlugin(t, adapter)

	failHTTP := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf auslösen")
			return nil, nil
		}),
	}
	client := llm.NewClient(cfg, hooks, failHTTP)

	apiProv, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("gemini Preset fehlt")
	}
	oauthProv, ok := llm.ProviderFromConfig(cfg, OAuthPresetName)
	if !ok {
		t.Fatal("gemini-oauth Preset fehlt")
	}

	// 1. API-Key hat Vorrang vor OAuth bei gemini-Preset ohne explizites extras.auth.
	const secretOAuth = "ya29.secret-oauth-token"
	const secretRefresh = "1//secret-refresh-token"
	const secretAPIKey = "AIza-secret-api-key"
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, secretRefresh); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", secretAPIKey)

	apiWins := client.CheckAuthReady(context.Background(), apiProv)
	if apiWins.Status != llm.AuthStatusAvailable || apiWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("API-Key-Vorrang vor OAuth unerwartet: %+v", apiWins)
	}
	if strings.Contains(apiWins.AuthContextHash, secretAPIKey) || strings.Contains(apiWins.Reason, secretAPIKey) {
		t.Fatal("API-Key Secret darf nicht in AuthReadiness stehen")
	}

	// Expliziter x-goog-api-key Header hat ebenfalls Vorrang vor OAuth.
	t.Setenv("GEMINI_API_KEY", "")
	hdrProv := apiProv.Clone()
	hdrProv.Headers = map[string]string{"x-goog-api-key": "AIza-hdr-secret"}
	hdrWins := client.CheckAuthReady(context.Background(), hdrProv)
	if hdrWins.Status != llm.AuthStatusAvailable || hdrWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("x-goog-api-key Header-Vorrang vor OAuth unerwartet: %+v", hdrWins)
	}

	// 2. Gültiges OAuth-Access-Token (exp > now + RefreshSkew) -> available (oauth).
	oauthValid := client.CheckAuthReady(context.Background(), oauthProv)
	if oauthValid.Status != llm.AuthStatusAvailable || oauthValid.Mode != llm.AuthModeOAuth || len(oauthValid.AuthContextHash) != 64 {
		t.Fatalf("Gültiges OAuth-Token unerwartet: %+v", oauthValid)
	}
	if strings.Contains(oauthValid.AuthContextHash, secretOAuth) || strings.Contains(oauthValid.AuthContextHash, secretRefresh) {
		t.Fatal("OAuth-Tokens dürfen nicht im AuthContextHash stehen")
	}

	// 3. Abgelaufenes Token + Refresh-Token -> unknown.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredWithRT := client.CheckAuthReady(context.Background(), oauthProv)
	if expiredWithRT.Status != llm.AuthStatusUnknown || expiredWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token + Refresh-Token muss unknown liefern: %+v", expiredWithRT)
	}

	// 4. Baldig ablaufendes Token (< RefreshSkew) + Refresh-Token -> unknown.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(30*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiringWithRT := client.CheckAuthReady(context.Background(), oauthProv)
	if expiringWithRT.Status != llm.AuthStatusUnknown || expiringWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Baldig ablaufendes Token + Refresh-Token muss unknown liefern: %+v", expiringWithRT)
	}

	// 5. Fehlendes Access-Token + Refresh-Token -> unknown.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = os.Unsetenv(EnvAccessToken)
	missingAT := client.CheckAuthReady(context.Background(), oauthProv)
	if missingAT.Status != llm.AuthStatusUnknown || missingAT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlendes Access-Token + Refresh-Token muss unknown liefern: %+v", missingAT)
	}

	// 6. Unbekannte Ablaufzeit -> unknown.
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	_ = cfg.SetEnv(EnvExpiresAt, "")
	_ = os.Unsetenv(EnvExpiresAt)
	unknownExp := client.CheckAuthReady(context.Background(), oauthProv)
	if unknownExp.Status != llm.AuthStatusUnknown || unknownExp.Mode != llm.AuthModeOAuth {
		t.Fatalf("Unbekannte Ablaufzeit muss unknown liefern: %+v", unknownExp)
	}

	// 7. Abgelaufenes Token ohne Refresh-Token -> excluded.
	_ = cfg.SetEnv(EnvRefreshToken, "")
	_ = os.Unsetenv(EnvRefreshToken)
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredNoRT := client.CheckAuthReady(context.Background(), oauthProv)
	if expiredNoRT.Status != llm.AuthStatusExcluded || expiredNoRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token ohne Refresh-Token muss excluded liefern: %+v", expiredNoRT)
	}

	// 8. Fehlende Credentials -> excluded.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = os.Unsetenv(EnvAccessToken)
	missingCreds := client.CheckAuthReady(context.Background(), oauthProv)
	if missingCreds.Status != llm.AuthStatusExcluded || missingCreds.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlende OAuth-Credentials müssen excluded liefern: %+v", missingCreds)
	}

	// 9. Ungültige OAuth-URL -> excluded.
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	for _, badURL := range []string{"", "ftp://bad.example/v1beta"} {
		badOAuth := oauthProv.Clone()
		badOAuth.URL = badURL
		badRes := client.CheckAuthReady(context.Background(), badOAuth)
		if badRes.Status != llm.AuthStatusExcluded || badRes.Mode != llm.AuthModeOAuth {
			t.Fatalf("Ungültige OAuth-URL %q muss excluded liefern: %+v", badURL, badRes)
		}
	}

	// 10. *handled == true wird respektiert.
	hooks.Before("llm.auth_ready", -10, func(c *core.Call) error {
		if h, ok := c.Args[1].(*bool); ok && h != nil {
			*h = true
		}
		if out, ok := c.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = llm.AuthReadiness{Status: llm.AuthStatusExcluded, Mode: llm.AuthModeNone, Reason: "preempted"}
		}
		return nil
	})
	preempted := client.CheckAuthReady(context.Background(), oauthProv)
	if preempted.Status != llm.AuthStatusExcluded || preempted.Reason != "preempted" {
		t.Fatalf("*handled == true wurde nicht respektiert: %+v", preempted)
	}
}
