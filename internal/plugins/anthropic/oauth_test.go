package anthropic

import (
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
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func newAnthropicTestClient(t *testing.T, cfg *core.Config, hooks *core.HookRegistry, srv *httptest.Server) *llm.Client {
	t.Helper()
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{
		Transport: testutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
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
	return llm.NewClient(cfg, hooks, httpClient)
}

func setupAnthropicOAuthTestPlugin(t *testing.T, adapter *anthropicAdapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	t.Setenv(EnvExpiresAt, "")
	t.Setenv(EnvClientID, "")
	t.Setenv(EnvScopes, "")
	t.Cleanup(func() {
		_ = os.Unsetenv("ANTHROPIC_API_KEY")
		_ = os.Unsetenv(EnvAccessToken)
		_ = os.Unsetenv(EnvRefreshToken)
		_ = os.Unsetenv(EnvExpiresAt)
		_ = os.Unsetenv(EnvClientID)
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
		adapter = newAdapter()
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
	return cfg, hooks, cmds
}

func TestAnthropicOAuthPresetBackwardCompatibility(t *testing.T) {
	cfg, _, _ := setupAnthropicOAuthTestPlugin(t, nil)

	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("anthropic-Preset fehlt nach core.config.load")
	}
	if prov.Title != "Anthropic API" ||
		prov.URL != DefaultURL ||
		prov.Key != "$ANTHROPIC_API_KEY" ||
		prov.EffectiveAPI() != "anthropic" ||
		prov.Headers["anthropic-version"] != DefaultVersion {
		t.Fatalf("anthropic-Preset unerwartet: %#v", prov)
	}
}

func TestAnthropicOAuthPKCELoopbackStateAndEnvPersistence(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var tokenHits atomic.Int32
	var bodyMu sync.Mutex
	var gotPayload map[string]any

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/oauth/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		tokenHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		bodyMu.Lock()
		gotPayload = payload
		bodyMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "sk-ant-oat01-pkce-access",
			"refresh_token": "sk-ant-ort01-pkce-refresh",
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	defer tokenSrv.Close()

	adapter := newAdapter()
	adapter.AuthURL = "https://claude.example/oauth/authorize"
	adapter.TokenURL = tokenSrv.URL + "/v1/oauth/token"
	adapter.ClientID = "test-anthropic-client-id"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, _, _ := setupAnthropicOAuthTestPlugin(t, adapter)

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
		q.Get("client_id") != "test-anthropic-client-id" ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" ||
		q.Get("state") == "" ||
		q.Get("scope") == "" ||
		!strings.HasPrefix(q.Get("redirect_uri"), "http://localhost:") {
		t.Fatalf("PKCE Auth-URL Parameter unvollständig: %v", q)
	}

	httpClient := &http.Client{Timeout: 5 * time.Second}

	// 1. Nicht-GET-Callback muss abgelehnt werden.
	postResp, err := httpClient.Post(q.Get("redirect_uri"), "text/plain", nil)
	if err != nil {
		t.Fatalf("POST Callback Fehler: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST Callback HTTP-Status = %d, erwartet 405", postResp.StatusCode)
	}

	// 2. Ungültiger State muss mit HTTP 400 abgelehnt werden und darf keinen Token-Exchange auslösen.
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

	// 3. Fremder Host- oder Origin-Header wird auch bei gültigem Code/State mit HTTP 403 abgelehnt.
	goodCB, _ := url.Parse(q.Get("redirect_uri"))
	goodQ := goodCB.Query()
	goodQ.Set("code", "auth-code-pkce")
	goodQ.Set("state", q.Get("state"))
	goodCB.RawQuery = goodQ.Encode()

	badHostReq, err := http.NewRequest(http.MethodGet, goodCB.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	badHostReq.Host = "evil.example"
	badHostResp, err := httpClient.Do(badHostReq)
	if err != nil {
		t.Fatalf("Callback mit fremdem Host Fehler: %v", err)
	}
	_ = badHostResp.Body.Close()
	if badHostResp.StatusCode != http.StatusForbidden {
		t.Fatalf("Fremder Host HTTP-Status = %d, erwartet 403", badHostResp.StatusCode)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("Fremder Host darf keinen Token-Exchange auslösen (hits=%d)", tokenHits.Load())
	}

	badOriginReq, err := http.NewRequest(http.MethodGet, goodCB.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badOriginResp, err := httpClient.Do(badOriginReq)
	if err != nil {
		t.Fatalf("Callback mit fremdem Origin Fehler: %v", err)
	}
	_ = badOriginResp.Body.Close()
	if badOriginResp.StatusCode != http.StatusForbidden {
		t.Fatalf("Fremder Origin HTTP-Status = %d, erwartet 403", badOriginResp.StatusCode)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("Fremder Origin darf keinen Token-Exchange auslösen (hits=%d)", tokenHits.Load())
	}

	// 4. Gültiger Callback liefert Code an Loopback-Server -> Exchange mit S256-Verifier.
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
	tok, err := sess.WaitAndExchange(ctx)
	if err != nil {
		t.Fatalf("WaitAndExchange Fehler: %v", err)
	}
	if err := auth.SaveEnvTokens(cfg, tokenSpec, tok.AccessToken, tok.RefreshToken, auth.ComputeExpiresAt(core.Now(adapter.Now), tok.ExpiresIn)); err != nil {
		t.Fatalf("SaveEnvTokens Fehler: %v", err)
	}

	if tokenHits.Load() != 1 {
		t.Fatalf("Token-Endpoint Aufrufe = %d, erwartet 1", tokenHits.Load())
	}
	bodyMu.Lock()
	captured := gotPayload
	bodyMu.Unlock()
	if captured["grant_type"] != "authorization_code" ||
		captured["code"] != "auth-code-pkce" ||
		captured["state"] != q.Get("state") ||
		captured["redirect_uri"] != q.Get("redirect_uri") ||
		captured["client_id"] != "test-anthropic-client-id" {
		t.Fatalf("Token-Exchange Payload unerwartet: %#v", captured)
	}
	verifier, _ := captured["code_verifier"].(string)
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
	if envMap[EnvAccessToken] != "sk-ant-oat01-pkce-access" ||
		envMap[EnvRefreshToken] != "sk-ant-ort01-pkce-refresh" ||
		envMap[EnvExpiresAt] != wantExp {
		t.Fatalf("Gespeicherte OAuth-Tokens in .env unerwartet: %#v", envMap)
	}
}

func TestAnthropicOAuthAutoRefreshSkipMissingAndConcurrency(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var refreshHits atomic.Int32
	type seenHeader struct {
		auth    string
		xAPIKey string
		version string
	}
	var seenHeaders []seenHeader
	var headerMu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/token":
			n := refreshHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			if payload["grant_type"] != "refresh_token" {
				http.Error(w, "bad grant_type", http.StatusBadRequest)
				return
			}
			time.Sleep(15 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "sk-ant-oat01-refreshed-" + strconv.Itoa(int(n)),
				"refresh_token": "sk-ant-ort01-rotated-" + strconv.Itoa(int(n)),
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/models" || r.URL.Path == "/v1/models"):
			headerMu.Lock()
			seenHeaders = append(seenHeaders, seenHeader{
				auth:    r.Header.Get("Authorization"),
				xAPIKey: r.Header.Get("x-api-key"),
				version: r.Header.Get("anthropic-version"),
			})
			headerMu.Unlock()
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-sonnet-4-5"}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.TokenURL = srv.URL + "/v1/oauth/token"
	adapter.ClientID = "cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _ := setupAnthropicOAuthTestPlugin(t, adapter)
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Anthropic"); err != nil {
		t.Fatal(err)
	}
	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("anthropic Preset fehlt")
	}

	// 1. Ablauf in 30s (< 60s) -> Auto-Refresh + Rotation + 0600 Persistenz.
	if err := cfg.SetEnv(EnvAccessToken, "sk-ant-oat01-expiring"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "sk-ant-ort01-initial"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(30*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	client := newAnthropicTestClient(t, cfg, hooks, srv)
	models, err := client.Models(context.Background(), prov)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if !slices.Equal(models, []string{"claude-sonnet-4-5"}) {
		t.Fatalf("Models unerwartet: %v", models)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Auto-Refresh Aufrufe = %d, erwartet 1", refreshHits.Load())
	}
	headerMu.Lock()
	first := seenHeaders[0]
	headerMu.Unlock()
	if first.auth != "Bearer sk-ant-oat01-refreshed-1" || first.xAPIKey != "" || first.version != DefaultVersion {
		t.Fatalf("Header unerwartet: %+v", first)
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
	if envMap[EnvAccessToken] != "sk-ant-oat01-refreshed-1" || envMap[EnvRefreshToken] != "sk-ant-ort01-rotated-1" {
		t.Fatalf("Rotierte Tokens in .env unerwartet: %#v", envMap)
	}

	// 2. Frisches Token (3600s) und exakt 60s Restlaufzeit -> Skip Refresh.
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("2. Models Fehler: %v", err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(60*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("Models bei exakt 60s Fehler: %v", err)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Token mit >=60s Restlaufzeit hätte keinen Refresh auslösen dürfen (hits=%d)", refreshHits.Load())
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

	// 4. Nebenläufige Requests bei ablaufendem Token (< 60s) -> Mutex verhindert doppelten Refresh.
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

func TestAnthropicOAuthBearerVsAPIKeyHeaders(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	type seenReq struct {
		auth    string
		xAPIKey string
		version string
	}
	var seenMu sync.Mutex
	var seen []seenReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		seen = append(seen, seenReq{
			auth:    r.Header.Get("Authorization"),
			xAPIKey: r.Header.Get("x-api-key"),
			version: r.Header.Get("anthropic-version"),
		})
		seenMu.Unlock()
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-sonnet-4-5"}]}`)
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _ := setupAnthropicOAuthTestPlugin(t, adapter)
	if err := cfg.SetEnv(EnvAccessToken, "sk-ant-oat01-sub-token"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "sk-ant-ort01-sub-refresh"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	anthropicClient := newAnthropicTestClient(t, cfg, hooks, srv)

	// 1. Standard anthropic Preset mit ANTHROPIC_API_KEY -> x-api-key (auch wenn OAuth-Tokens in .env stehen).
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api-key")
	apiProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	apiProv.URL = srv.URL
	if _, err := client.Models(context.Background(), apiProv); err != nil {
		t.Fatalf("API-Key Models Fehler: %v", err)
	}

	// 2. Extras["auth"] == "oauth" gegen DefaultURL -> Bearer Token, anthropic-version Default, x-api-key entfernt (auch wenn gesetzt).
	oauthProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	oauthProv.Headers = map[string]string{"x-api-key": "should-be-stripped"}
	oauthProv.Extras = map[string]any{"auth": "oauth"}
	if _, err := anthropicClient.Models(context.Background(), oauthProv); err != nil {
		t.Fatalf("OAuth Models Fehler: %v", err)
	}

	// 3. Persistierter Auth-Modus "oauth" in config.json wirkt auch ohne Extras auf der Kopie.
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Anthropic"); err != nil {
		t.Fatal(err)
	}
	reloadedProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	if _, err := anthropicClient.Models(context.Background(), reloadedProv); err != nil {
		t.Fatalf("Persistierter OAuth-Modus Models Fehler: %v", err)
	}

	// 4. Zurückschalten auf "api-key" nutzt wieder x-api-key, obwohl OAuth-Tokens noch in .env stehen.
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeAPIKey, "Anthropic"); err != nil {
		t.Fatal(err)
	}
	reloadedAPIProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	reloadedAPIProv.URL = srv.URL
	if _, err := client.Models(context.Background(), reloadedAPIProv); err != nil {
		t.Fatalf("Zurückgeschalteter API-Key-Modus Models Fehler: %v", err)
	}

	// 5. anthropic Preset mit DefaultURL (api.anthropic.com) ohne API-Key bei vorhandenen OAuth-Tokens -> Bearer Token.
	if err := cfg.ForgetPath("providers", PresetName, "extras", "auth"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	defaultProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	if _, err := anthropicClient.Models(context.Background(), defaultProv); err != nil {
		t.Fatalf("Leerer API-Key + Anthropic-Host OAuth Models Fehler: %v", err)
	}

	// 6. Fremdhost (nicht *.anthropic.com) mit leerem API-Key darf OAuth-Token NICHT leaken.
	foreignProv := llm.Provider{
		Name:   "local-proxy",
		URL:    srv.URL,
		Key:    "",
		HasKey: true,
		API:    "anthropic",
	}
	if _, err := client.Models(context.Background(), foreignProv); err != nil {
		t.Fatalf("Fremdhost Models Fehler: %v", err)
	}
	if _, err := client.Models(context.Background(), apiProv); err != nil {
		t.Fatalf("anthropic Preset mit überschriebener Nicht-Anthropic-URL Fehler: %v", err)
	}

	// 7. Auch im expliziten OAuth-Modus (extras.auth="oauth") dürfen Fremdhosts oder HTTP-URLs kein Bearer-Token erhalten.
	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "Fremdhost HTTPS", url: "https://evil.example/v1"},
		{name: "Anthropic HTTP", url: "http://api.anthropic.com/v1"},
		{name: "Lokaler Proxy HTTP", url: srv.URL},
	} {
		badOAuthProv := oauthProv.Clone()
		badOAuthProv.URL = tc.url
		badOAuthProv.Extras = map[string]any{"auth": authModeOAuth}
		if _, err := anthropicClient.Models(context.Background(), badOAuthProv); err == nil || !strings.Contains(err.Error(), "*.anthropic.com") {
			t.Fatalf("Expliziter OAuth-Modus auf %s (%s) hätte mit Host-Fehler abbrechen müssen, bekam: %v", tc.name, tc.url, err)
		}
	}

	seenMu.Lock()
	snapshot := append([]seenReq(nil), seen...)
	seenMu.Unlock()

	if len(snapshot) != 7 {
		t.Fatalf("Erwartete 7 Requests, bekam %d", len(snapshot))
	}
	if snapshot[0].xAPIKey != "sk-ant-api-key" || snapshot[0].auth != "" || snapshot[0].version != DefaultVersion {
		t.Fatalf("#1 API-Key Header unerwartet: %+v", snapshot[0])
	}
	if snapshot[1].auth != "Bearer sk-ant-oat01-sub-token" || snapshot[1].xAPIKey != "" || snapshot[1].version != DefaultVersion {
		t.Fatalf("#2 OAuth Header unerwartet: %+v", snapshot[1])
	}
	if snapshot[2].auth != "Bearer sk-ant-oat01-sub-token" || snapshot[2].xAPIKey != "" || snapshot[2].version != DefaultVersion {
		t.Fatalf("#3 Persistierter OAuth Header unerwartet: %+v", snapshot[2])
	}
	if snapshot[3].xAPIKey != "sk-ant-api-key" || snapshot[3].auth != "" || snapshot[3].version != DefaultVersion {
		t.Fatalf("#4 Zurückgeschalteter API-Key Header unerwartet: %+v", snapshot[3])
	}
	if snapshot[4].auth != "Bearer sk-ant-oat01-sub-token" || snapshot[4].xAPIKey != "" || snapshot[4].version != DefaultVersion {
		t.Fatalf("#5 DefaultURL OAuth Header unerwartet: %+v", snapshot[4])
	}
	for i := 5; i <= 6; i++ {
		if snapshot[i].auth != "" || snapshot[i].xAPIKey != "" {
			t.Fatalf("#%d Fremdhost darf keinen Anthropic-OAuth-Token erhalten: %+v", i+1, snapshot[i])
		}
	}
}
