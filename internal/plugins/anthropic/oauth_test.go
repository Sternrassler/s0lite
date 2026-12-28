package anthropic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

func newAnthropicTestClient(t *testing.T, cfg *core.Config, hooks *core.HookRegistry, srv *httptest.Server) *llm.Client {
	t.Helper()
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{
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
	return llm.NewClient(cfg, hooks, httpClient)
}

func setupAnthropicOAuthTestPlugin(t *testing.T, adapter *Adapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.PluginRegistry) {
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

func TestAnthropicOAuthPresetBackwardCompatibility(t *testing.T) {
	cfg, _, _, _ := setupAnthropicOAuthTestPlugin(t, nil)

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

	adapter := NewAdapter()
	adapter.AuthURL = "https://claude.example/oauth/authorize"
	adapter.TokenURL = tokenSrv.URL + "/v1/oauth/token"
	adapter.ClientID = "test-anthropic-client-id"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, _, _, _ := setupAnthropicOAuthTestPlugin(t, adapter)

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

	adapter := NewAdapter()
	adapter.TokenURL = srv.URL + "/v1/oauth/token"
	adapter.ClientID = "cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupAnthropicOAuthTestPlugin(t, adapter)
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

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupAnthropicOAuthTestPlugin(t, adapter)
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

func testAnthropicDialogInfo(t *testing.T, arg any) (label string, choices []core.Choice, note string, secret bool, ok bool) {
	t.Helper()
	switch b := arg.(type) {
	case *core.Box:
		ch, n := b.Snapshot()
		return b.DialogLabel(), ch, n, b.Secret, true
	case *tui.Box:
		ch, n := b.Snapshot()
		return b.DialogLabel(), ch, n, b.Secret, true
	default:
		t.Errorf("unerwarteter Dialog-Typ %T", arg)
		return "", nil, "", false, false
	}
}

func TestAnthropicChooseProviderDialogAPIKeyOAuthKeepNewEscCLINoLoginAndSanitize(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var tokenHits atomic.Int32

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/oauth/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		n := tokenHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "sk-ant-oat01-dialog-" + strconv.Itoa(int(n)),
			"refresh_token": "sk-ant-ort01-dialog-" + strconv.Itoa(int(n)),
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	adapter := NewAdapter()
	// Enthält gezielt Steuersequenzen zur Prüfung von core.SanitizeTerminalText.
	adapter.AuthURL = "https://claude.example/oauth/authorize\x1b]0;evil\x07\x1b[31m"
	adapter.TokenURL = tokenSrv.URL + "/v1/oauth/token"
	adapter.ClientID = "dialog-client"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, cmds, _ := setupAnthropicOAuthTestPlugin(t, adapter)
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, tokenSrv.Client()), ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. CLI `/provider anthropic` startet keinen Dialog und keinen OAuth-Flow.
	if code, err := cmds.Run(context.Background(), "/provider anthropic"); err != nil || code != 0 {
		t.Fatalf("/provider anthropic Fehler (%d, %v)", code, err)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("CLI /provider anthropic darf keinen Login starten (tokenHits=%d)", tokenHits.Load())
	}
	if prov, _ := modelExt.ActiveSelection(); prov != PresetName {
		t.Fatalf("Provider = %q, erwartet %q", prov, PresetName)
	}

	// 2. choose_provider bei input.asking == false startet ebenfalls keinen Dialog/Login.
	callRes, err := hooks.InvokeContext(context.Background(), "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || callRes != PresetName || tokenHits.Load() != 0 {
		t.Fatalf("Nicht-interaktives choose_provider darf keinen Login starten: res=%v err=%v hits=%d", callRes, err, tokenHits.Load())
	}

	// 3. Interaktives /provider -> anthropic -> API-Key (kein vorab blockierender generischer API-Key-Dialog!).
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	// Wichtig: Kein hooks.Clear("input.run") verwenden, da dies den Wrap-Hook des Anthropic-Plugins entfernen würde.
	var onInputRun core.BeforeFunc
	hooks.Before("input.run", 0, func(c *core.Call) error {
		if onInputRun == nil {
			return core.ErrDialogCancelled
		}
		return onInputRun(c)
	})

	var dialogLabels []string
	var sawAuthChoices bool
	onInputRun = func(c *core.Call) error {
		label, choices, _, secret, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		dialogLabels = append(dialogLabels, label)
		switch {
		case label == "Provider":
			c.SetResult(PresetName)
		case label == "Anthropic Auth":
			if len(choices) != 2 || choices[0].Label != "API-Key" || choices[1].Label != "Claude-Subscription-OAuth" {
				t.Errorf("Anthropic Auth Choices unerwartet: %#v", choices)
				return core.ErrDialogCancelled
			}
			sawAuthChoices = true
			c.SetResult(authModeAPIKey)
		case secret && strings.HasPrefix(label, "API Key ("):
			c.SetResult("sk-ant-from-dialog")
		default:
			return core.ErrDialogCancelled
		}
		return nil
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider anthropic -> API-Key Fehler (%d, %v)", code, err)
	}
	if !sawAuthChoices {
		t.Fatal("Anthropic Auth Dialog wurde nicht angezeigt")
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Anthropic Auth", "API Key ($ANTHROPIC_API_KEY)"}) {
		t.Fatalf("Dialog-Reihenfolge unerwartet (generischer API-Key-Dialog darf nicht vorab blockieren): %v", dialogLabels)
	}
	if cfg.Env()["ANTHROPIC_API_KEY"] != "sk-ant-from-dialog" {
		t.Fatalf("ANTHROPIC_API_KEY nicht gespeichert: %#v", cfg.Env())
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeAPIKey {
		t.Fatalf("Auth-Modus = %v, erwartet %q", mode, authModeAPIKey)
	}

	// 4. Interaktives /provider -> anthropic -> API-Key (bestehender Key: use/change -> change).
	dialogLabels = nil
	onInputRun = func(c *core.Call) error {
		label, choices, _, secret, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		dialogLabels = append(dialogLabels, label)
		switch {
		case label == "Provider":
			c.SetResult(PresetName)
		case label == "Anthropic Auth":
			c.SetResult(authModeAPIKey)
		case len(choices) == 2 && choices[0].Value == "use" && choices[1].Value == "change":
			c.SetResult("change")
		case secret && strings.HasPrefix(label, "API Key ("):
			c.SetResult("sk-ant-updated-dialog")
		default:
			return core.ErrDialogCancelled
		}
		return nil
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider anthropic -> API-Key change Fehler (%d, %v)", code, err)
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Anthropic Auth", "API Key ($ANTHROPIC_API_KEY)", "API Key ($ANTHROPIC_API_KEY)"}) {
		t.Fatalf("Dialog-Reihenfolge bei bestehendem API-Key unerwartet: %v", dialogLabels)
	}
	if cfg.Env()["ANTHROPIC_API_KEY"] != "sk-ant-updated-dialog" {
		t.Fatalf("Aktualisierter ANTHROPIC_API_KEY unerwartet: %q", cfg.Env()["ANTHROPIC_API_KEY"])
	}

	// 5. Interaktives /provider -> anthropic -> Claude-Subscription-OAuth -> PKCE-Dialog + SanitizeTerminalText + 0600 .env.
	var noteMu sync.Mutex
	var seenNote string
	var cbErr atomic.Value
	onInputRun = func(c *core.Call) error {
		label, _, note, _, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Anthropic Auth" {
			c.SetResult(authModeOAuth)
			return nil
		}
		if label != "Claude Subscription OAuth Login" {
			return fmt.Errorf("unerwarteter Dialog vor OAuth-Login: %q", label)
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
	}

	loginRunCtx, loginRunCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer loginRunCancel()
	if code, err := cmds.Run(loginRunCtx, "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider anthropic OAuth Fehler (%d, %v)", code, err)
	}
	if v := cbErr.Load(); v != nil {
		t.Fatalf("Loopback-Callback Fehler: %v", v)
	}
	noteMu.Lock()
	capturedNote := seenNote
	noteMu.Unlock()
	if !strings.Contains(capturedNote, "https://claude.example/oauth/authorize") {
		t.Fatalf("Auth-URL fehlt in Dialog-Note: %q", capturedNote)
	}
	if strings.Contains(capturedNote, "\x1b") || strings.Contains(capturedNote, "\x07") {
		t.Fatalf("Dialog-Note enthält unbereinigte Steuerzeichen: %q", capturedNote)
	}
	if !strings.Contains(stdout.String(), "https://claude.example/oauth/authorize") ||
		strings.Contains(stdout.String(), "\x1b") || strings.Contains(stdout.String(), "\x07") {
		t.Fatalf("UI-Ausgabe muss bereinigte Auth-URL enthalten: %q", stdout.String())
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != "sk-ant-oat01-dialog-1" || envMap[EnvRefreshToken] != "sk-ant-ort01-dialog-1" || envMap[EnvExpiresAt] == "" {
		t.Fatalf("Tokens nach Dialog-Login unerwartet: %#v", envMap)
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeOAuth {
		t.Fatalf("Auth-Modus nach OAuth-Login = %v, erwartet %q", mode, authModeOAuth)
	}
	envPath := filepath.Join(cfg.Closest(), ".env")
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}

	// 6. Vorhandene Tokens -> keep/new-Dialog -> "keep" behält Tokens ohne neuen Exchange.
	hitsBeforeKeep := tokenHits.Load()
	var sawKeepChoice atomic.Bool
	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Anthropic Auth" {
			c.SetResult(authModeOAuth)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" && choices[1].Value == "new" {
			sawKeepChoice.Store(true)
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider keep Fehler (%d, %v)", code, err)
	}
	if !sawKeepChoice.Load() || tokenHits.Load() != hitsBeforeKeep {
		t.Fatalf("keep hätte bestehenden Login beibehalten müssen: saw=%v hits=%d->%d", sawKeepChoice.Load(), hitsBeforeKeep, tokenHits.Load())
	}

	// 7. "new" -> Esc während Warten auf Loopback-Callback bricht mit call.SetResult("") ohne Provider-Wechsel ab.
	if err := cfg.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}
	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Anthropic Auth" {
			c.SetResult(authModeOAuth)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("new")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc-Abbruch während Login hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc-Abbruch darf Provider nicht gewechselt werden: %q", prov)
	}
	if envMap := cfg.Env(); envMap[EnvAccessToken] != "sk-ant-oat01-dialog-1" {
		t.Fatalf("Bestehende Tokens hätten bei Esc erhalten bleiben müssen: %#v", envMap)
	}

	// 8. Esc im keep/new-Dialog und im Anthropic-Auth-Dialog bricht ohne Provider-Wechsel ab.
	for _, cancelAt := range []string{"keep/new", "auth-mode"} {
		onInputRun = func(c *core.Call) error {
			label, _, _, _, ok := testAnthropicDialogInfo(t, c.Args[0])
			if !ok {
				return core.ErrDialogCancelled
			}
			if label == "Provider" {
				c.SetResult(PresetName)
				return nil
			}
			if label == "Anthropic Auth" && cancelAt == "keep/new" {
				c.SetResult(authModeOAuth)
				return nil
			}
			return core.ErrDialogCancelled
		}
		if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
			t.Fatalf("Esc bei %s hätte (0, nil) liefern müssen, bekam (%d, %v)", cancelAt, code, err)
		}
		if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
			t.Fatalf("Nach Esc bei %s darf Provider nicht gewechselt werden: %q", cancelAt, prov)
		}
	}

	// 9. Race-Absicherung: Selbst wenn der Callback + Token-Exchange vor dem Esc-Abbruch abschließen,
	// überschreibt ein Esc-Abbruch weder bestehende Tokens noch den Auth-Modus oder Provider.
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeAPIKey, "Anthropic"); err != nil {
		t.Fatal(err)
	}
	var raceCBErr atomic.Value
	onInputRun = func(c *core.Call) error {
		label, choices, note, _, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Anthropic Auth" {
			c.SetResult(authModeOAuth)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("new")
			return nil
		}
		var authURLStr string
		for field := range strings.FieldsSeq(note) {
			if strings.HasPrefix(field, "https://") || strings.HasPrefix(field, "http://") {
				authURLStr = field
				break
			}
		}
		if authURLStr != "" {
			u, parseErr := url.Parse(authURLStr)
			if parseErr != nil {
				raceCBErr.Store(parseErr.Error())
				return core.ErrDialogCancelled
			}
			cbURL, parseErr := url.Parse(u.Query().Get("redirect_uri"))
			if parseErr != nil {
				raceCBErr.Store(parseErr.Error())
				return core.ErrDialogCancelled
			}
			cq := cbURL.Query()
			cq.Set("code", "race-auth-code")
			cq.Set("state", u.Query().Get("state"))
			cbURL.RawQuery = cq.Encode()
			resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbURL.String())
			if getErr != nil {
				raceCBErr.Store(getErr.Error())
				return core.ErrDialogCancelled
			}
			_ = resp.Body.Close()
			// Warten bis der Exchange-Goroutine dialogCancel() auslöst, danach trotzdem Esc melden.
			<-c.Context.Done()
		}
		return core.ErrDialogCancelled
	}
	raceCtx, raceCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer raceCancel()
	if code, err := cmds.Run(raceCtx, "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc-Race-Test hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if v := raceCBErr.Load(); v != nil {
		t.Fatalf("Race-Test Callback Fehler: %v", v)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc-Race darf Provider nicht gewechselt werden: %q", prov)
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeAPIKey {
		t.Fatalf("Nach Esc-Race darf Auth-Modus nicht gewechselt werden: %v", mode)
	}
	if envMap := cfg.Env(); envMap[EnvAccessToken] != "sk-ant-oat01-dialog-1" || envMap[EnvRefreshToken] != "sk-ant-ort01-dialog-1" {
		t.Fatalf("Nach Esc-Race dürfen bestehende Tokens nicht überschrieben werden: %#v", envMap)
	}
}

func TestAnthropicOAuthErrorPathsSuppressionAndConfigConsistency(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)

	// 1. TokenExpiringSoon bei fehlendem/ungültigem EXPIRES_AT -> true.
	if !auth.TokenExpiringSoon("", fakeNow, RefreshSkew) || !auth.TokenExpiringSoon("not-a-timestamp", fakeNow, RefreshSkew) {
		t.Fatal("TokenExpiringSoon muss bei fehlendem oder unparsebarem Ablaufzeitpunkt true liefern")
	}

	var apiHits atomic.Int32
	var refreshHits atomic.Int32
	var failRefresh atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/token":
			refreshHits.Add(1)
			if failRefresh.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_grant",
					"error_description": "Token has been revoked\x1b[31m",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "sk-ant-oat01-recovered",
				"refresh_token": "sk-ant-ort01-recovered",
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/models" || r.URL.Path == "/v1/models"):
			apiHits.Add(1)
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-sonnet-4-5"}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.AuthURL = "https://claude.example/oauth/authorize"
	adapter.TokenURL = srv.URL + "/v1/oauth/token"
	adapter.ClientID = "test-cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupAnthropicOAuthTestPlugin(t, adapter)
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Anthropic"); err != nil {
		t.Fatal(err)
	}
	client := newAnthropicTestClient(t, cfg, hooks, srv)
	oauthProv, _ := llm.ProviderFromConfig(cfg, PresetName)

	// 2. Aktive Subscription-Auth ohne Tokens -> klarer Fehler mit /provider, kein anonymer Request.
	_, err := client.Models(context.Background(), oauthProv)
	if err == nil || !strings.Contains(err.Error(), "/provider") {
		t.Fatalf("Fehlende Tokens hätten klaren Login-Fehler liefern müssen, bekam: %v", err)
	}
	if apiHits.Load() != 0 {
		t.Fatalf("Ohne Tokens darf kein API-Request rausgehen (apiHits=%d)", apiHits.Load())
	}

	// 3. Abgelaufenes Access-Token ohne Refresh-Token -> klarer Fehler statt stiller Weiterverwendung.
	if err := cfg.SetEnv(EnvAccessToken, "sk-ant-oat01-expired-only"); err != nil {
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

	// 4. Fehlendes EXPIRES_AT bei vorhandenem Refresh-Token -> automatischer Refresh.
	if err := cfg.SetEnv(EnvAccessToken, "sk-ant-oat01-manual-no-exp"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "sk-ant-ort01-manual-rt"); err != nil {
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

	// 5. Fehlgeschlagener Refresh (invalid_grant) liefert bereinigte Ursache und Re-Login-Hinweis.
	failRefresh.Store(true)
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(10*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	_, err = client.Models(context.Background(), oauthProv)
	if err == nil || !strings.Contains(err.Error(), "Token has been revoked") || !strings.Contains(err.Error(), "/provider") || strings.Contains(err.Error(), "\x1b") {
		t.Fatalf("Refresh-Fehler hätte bereinigte Ursache und Re-Login-Hinweis enthalten müssen, bekam: %v", err)
	}

	// 6. WithAskingSuppressed unterdrückt interaktiven Dialog.
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var onInputRun core.BeforeFunc
	hooks.Before("input.run", 0, func(c *core.Call) error {
		if onInputRun == nil {
			return core.ErrDialogCancelled
		}
		return onInputRun(c)
	})
	var dialogRan atomic.Bool
	onInputRun = func(_ *core.Call) error {
		dialogRan.Store(true)
		return core.ErrDialogCancelled
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	res, err := hooks.InvokeContext(suppressedCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || res != PresetName || dialogRan.Load() {
		t.Fatalf("WithAskingSuppressed hätte Dialog unterdrücken müssen: res=%v err=%v dialogRan=%v", res, err, dialogRan.Load())
	}

	// 7. Callback mit gültigem State aber fehlendem code beendet waitAndExchange sofort.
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

	// 8. Callback mit OAuth-Fehler bereinigt error_description mittels SanitizeTerminalText.
	errSess, err := adapter.startPKCELogin(cfg)
	if err != nil {
		t.Fatalf("startPKCELogin Fehler: %v", err)
	}
	defer errSess.Close()
	errParsed, _ := url.Parse(errSess.AuthURL)
	errCB, _ := url.Parse(errParsed.Query().Get("redirect_uri"))
	ecq := errCB.Query()
	ecq.Set("state", errParsed.Query().Get("state"))
	ecq.Set("error", "access_denied")
	ecq.Set("error_description", "Abgelehnt\x1b[31m\x07")
	errCB.RawQuery = ecq.Encode()
	errResp, err := (&http.Client{Timeout: 5 * time.Second}).Get(errCB.String())
	if err != nil {
		t.Fatalf("Error Callback Fehler: %v", err)
	}
	_ = errResp.Body.Close()
	errCtx, errCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer errCancel()
	_, cbErr := errSess.WaitAndExchange(errCtx)
	if cbErr == nil || !strings.Contains(cbErr.Error(), "access_denied") || strings.Contains(cbErr.Error(), "\x1b") || strings.Contains(cbErr.Error(), "\x07") {
		t.Fatalf("Callback-Fehler hätte bereinigt werden müssen, bekam: %v", cbErr)
	}

	// 9. Login-Timeout (startet erst ab dem OAuth-Login-Dialog) liefert verständliche deutsche Meldung.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = cfg.SetEnv(EnvRefreshToken, "")
	_ = cfg.SetEnv(EnvExpiresAt, "")
	_ = os.Unsetenv(EnvAccessToken)
	_ = os.Unsetenv(EnvRefreshToken)
	_ = os.Unsetenv(EnvExpiresAt)
	onInputRun = func(c *core.Call) error {
		label, _, _, _, ok := testAnthropicDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Anthropic Auth" {
			c.SetResult(authModeOAuth)
			return nil
		}
		<-c.Context.Done()
		return c.Context.Err()
	}
	adapter.loginTimeout = 25 * time.Millisecond
	defer func() { adapter.loginTimeout = 0 }()
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer timeoutCancel()
	_, err = hooks.InvokeContext(timeoutCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err == nil || !strings.Contains(err.Error(), "Zeitüberschreitung beim Warten auf die Browser-Anmeldung") {
		t.Fatalf("Login-Timeout hätte verständliche deutsche Meldung liefern müssen, bekam: %v", err)
	}

	// 10. Lange Token-Endpoint-Fehlerbodies werden bereinigt und auf auth.DefaultOAuthErrorMaxRunes gekürzt.
	longRaw := []byte("<html>" + strings.Repeat("A", 1024) + "\x1b[31m</html>")
	truncated := auth.ParseOAuthErrorMessage(nil, "", longRaw)
	if strings.Contains(truncated, "\x1b") || !strings.HasSuffix(truncated, "…") || len([]rune(truncated)) != auth.DefaultOAuthErrorMaxRunes+1 {
		t.Fatalf("parseOAuthErrorMessage hätte langen Body bereinigen und kürzen müssen: len=%d val=%q", len([]rune(truncated)), truncated)
	}
}

func TestAnthropicOAuthConfigConsistencyWithoutInjectedConfig(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var refreshHits atomic.Int32
	var gotAuth atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/token":
			n := refreshHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "sk-ant-oat01-localdir-" + strconv.Itoa(int(n)),
				"refresh_token": "sk-ant-ort01-localdir-" + strconv.Itoa(int(n)),
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/models" || r.URL.Path == "/v1/models"):
			gotAuth.Store(r.Header.Get("Authorization"))
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-sonnet-4-5"}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	home := filepath.Join(t.TempDir(), "s0home")
	localDir := filepath.Join(t.TempDir(), "custom-local")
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
	cfg, err := core.NewConfigWithHooks(t.TempDir(), localDir, hooks)
	if err != nil {
		t.Fatal(err)
	}

	// Adapter.Config bleibt bewusst nil (Produktionsmodus): onConfigLoad und onLLMAuth
	// müssen dieselbe *core.Config (mit localDir/.env) verwenden.
	adapter := NewAdapter()
	adapter.TokenURL = srv.URL + "/v1/oauth/token"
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
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Anthropic"); err != nil {
		t.Fatal(err)
	}

	if err := cfg.SetEnv(EnvAccessToken, "sk-ant-oat01-expiring-local"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "sk-ant-ort01-local"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(20*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	prov, _ := llm.ProviderFromConfig(cfg, PresetName)
	client := newAnthropicTestClient(t, cfg, hooks, srv)
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("Models im Produktionsmodus (Adapter.Config == nil) Fehler: %v", err)
	}
	if gotAuth.Load() != "Bearer sk-ant-oat01-localdir-1" {
		t.Fatalf("Authorization Header unerwartet: %v", gotAuth.Load())
	}
	if _, err := os.Stat(filepath.Join(localDir, ".env")); err != nil {
		t.Fatalf("Rotierte Tokens hätten in localDir/.env geschrieben werden müssen: %v", err)
	}
	if envMap := cfg.Env(); envMap[EnvRefreshToken] != "sk-ant-ort01-localdir-1" {
		t.Fatalf("Rotiertes Refresh-Token fehlt in localDir/.env: %#v", envMap)
	}
}

func TestAnthropicCheckAuthReadyScenarios(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupAnthropicOAuthTestPlugin(t, adapter)

	failHTTP := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf auslösen")
			return nil, nil
		}),
	}
	client := llm.NewClient(cfg, hooks, failHTTP)

	baseProv, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("anthropic Preset fehlt")
	}

	// 1. Fehlender API-Key und keine OAuth-Tokens -> excluded (api-key).
	res := client.CheckAuthReady(context.Background(), baseProv)
	if res.Status != llm.AuthStatusExcluded || res.Mode != llm.AuthModeAPIKey || len(res.AuthContextHash) != 64 {
		t.Fatalf("Ohne Credentials unerwartet: %+v", res)
	}

	// 2. API-Key hat Vorrang vor OAuth, wenn beide vorhanden sind und kein expliziter OAuth-Modus gewählt wurde.
	const secretOAuth = "sk-ant-oat01-secret-token"
	const secretRefresh = "sk-ant-ort01-secret-refresh"
	const secretAPIKey = "sk-ant-api-secret-key"
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, secretRefresh); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", secretAPIKey)

	apiWins := client.CheckAuthReady(context.Background(), baseProv)
	if apiWins.Status != llm.AuthStatusAvailable || apiWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("API-Key-Vorrang vor OAuth unerwartet: %+v", apiWins)
	}
	if strings.Contains(apiWins.AuthContextHash, secretAPIKey) || strings.Contains(apiWins.Reason, secretAPIKey) {
		t.Fatalf("API-Key Secret darf nicht im Hash/Reason stehen: %+v", apiWins)
	}

	// Expliziter x-api-key-Header hat ebenfalls Vorrang vor OAuth.
	t.Setenv("ANTHROPIC_API_KEY", "")
	hdrProv := baseProv.Clone()
	hdrProv.Headers = map[string]string{"x-api-key": "sk-ant-hdr-secret"}
	hdrWins := client.CheckAuthReady(context.Background(), hdrProv)
	if hdrWins.Status != llm.AuthStatusAvailable || hdrWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("x-api-key Header-Vorrang vor OAuth unerwartet: %+v", hdrWins)
	}

	// 3. Gültiges OAuth-Access-Token (exp > now + RefreshSkew) -> available (oauth).
	oauthValid := client.CheckAuthReady(context.Background(), baseProv)
	if oauthValid.Status != llm.AuthStatusAvailable || oauthValid.Mode != llm.AuthModeOAuth || len(oauthValid.AuthContextHash) != 64 {
		t.Fatalf("Gültiges OAuth-Token unerwartet: %+v", oauthValid)
	}
	if strings.Contains(oauthValid.AuthContextHash, secretOAuth) || strings.Contains(oauthValid.AuthContextHash, secretRefresh) {
		t.Fatal("OAuth-Tokens dürfen nicht im AuthContextHash stehen")
	}

	// 4. Baldig ablaufendes Token (< RefreshSkew) mit Refresh-Token -> unknown.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(30*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiringRes := client.CheckAuthReady(context.Background(), baseProv)
	if expiringRes.Status != llm.AuthStatusUnknown || expiringRes.Mode != llm.AuthModeOAuth {
		t.Fatalf("Baldig ablaufendes Token + Refresh-Token muss unknown liefern: %+v", expiringRes)
	}

	// 5. Abgelaufenes Token mit lokalem Refresh-Token -> unknown.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredWithRT := client.CheckAuthReady(context.Background(), baseProv)
	if expiredWithRT.Status != llm.AuthStatusUnknown || expiredWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token + Refresh-Token muss unknown liefern: %+v", expiredWithRT)
	}

	// 6. Fehlendes Access-Token mit Refresh-Token -> unknown.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = os.Unsetenv(EnvAccessToken)
	missingAT := client.CheckAuthReady(context.Background(), baseProv)
	if missingAT.Status != llm.AuthStatusUnknown || missingAT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlendes Access-Token + Refresh-Token muss unknown liefern: %+v", missingAT)
	}

	// 7. Unbekannte Ablaufzeit -> unknown.
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	_ = cfg.SetEnv(EnvExpiresAt, "")
	_ = os.Unsetenv(EnvExpiresAt)
	unknownExp := client.CheckAuthReady(context.Background(), baseProv)
	if unknownExp.Status != llm.AuthStatusUnknown || unknownExp.Mode != llm.AuthModeOAuth {
		t.Fatalf("Unbekannte Ablaufzeit muss unknown liefern: %+v", unknownExp)
	}

	// 8. Abgelaufenes Token ohne Refresh-Token -> excluded.
	_ = cfg.SetEnv(EnvRefreshToken, "")
	_ = os.Unsetenv(EnvRefreshToken)
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredNoRT := client.CheckAuthReady(context.Background(), baseProv)
	if expiredNoRT.Status != llm.AuthStatusExcluded || expiredNoRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token ohne Refresh-Token muss excluded liefern: %+v", expiredNoRT)
	}

	// 9. Fehlende Credentials im expliziten OAuth-Modus -> excluded.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = os.Unsetenv(EnvAccessToken)
	explicitOAuth := baseProv.Clone()
	explicitOAuth.Extras = map[string]any{"auth": authModeOAuth}
	missingCreds := client.CheckAuthReady(context.Background(), explicitOAuth)
	if missingCreds.Status != llm.AuthStatusExcluded || missingCreds.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlende OAuth-Credentials müssen excluded liefern: %+v", missingCreds)
	}

	// 10. Ungültige OAuth-URL -> excluded.
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	for _, badURL := range []string{"https://evil.example/v1", "http://api.anthropic.com/v1", ""} {
		badOAuth := explicitOAuth.Clone()
		badOAuth.URL = badURL
		badRes := client.CheckAuthReady(context.Background(), badOAuth)
		if badRes.Status != llm.AuthStatusExcluded || badRes.Mode != llm.AuthModeOAuth {
			t.Fatalf("Ungültige OAuth-URL %q muss excluded liefern: %+v", badURL, badRes)
		}
	}

	// 11. *handled == true wird respektiert.
	hooks.Before("llm.auth_ready", -10, func(c *core.Call) error {
		if h, ok := c.Args[1].(*bool); ok && h != nil {
			*h = true
		}
		if out, ok := c.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = llm.AuthReadiness{Status: llm.AuthStatusExcluded, Mode: llm.AuthModeNone, Reason: "preempted"}
		}
		return nil
	})
	preempted := client.CheckAuthReady(context.Background(), baseProv)
	if preempted.Status != llm.AuthStatusExcluded || preempted.Reason != "preempted" {
		t.Fatalf("*handled == true wurde nicht respektiert: %+v", preempted)
	}
}
