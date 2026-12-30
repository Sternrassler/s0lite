package gemini

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func setupUltraTestPlugin(t *testing.T, adapter *geminiAdapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry) {
	t.Helper()
	t.Setenv(EnvUltraClientID, "")
	t.Setenv(EnvUltraClientSecret, "")
	t.Setenv(EnvUltraScopes, "")
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvUltraClientID)
		_ = os.Unsetenv(EnvUltraClientSecret)
		_ = os.Unsetenv(EnvUltraScopes)
	})
	return setupGeminiOAuthTestPlugin(t, adapter)
}

func makeUltraIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	pay, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("sig-bytes"))
}

func verifyUltraDPoPHeader(t *testing.T, proof string) (jwkX, jwkY string, claims map[string]any) {
	t.Helper()
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		t.Fatalf("DPoP Header hat %d Teile, erwartet 3", len(parts))
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("DPoP Header Base64URL: %v", err)
	}
	var hdr map[string]any
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
		t.Fatalf("DPoP Header JSON: %v", err)
	}
	if hdr["typ"] != "dpop+jwt" || hdr["alg"] != "ES256" {
		t.Fatalf("DPoP Header typ/alg unerwartet: %#v", hdr)
	}
	jwkMap, ok := hdr["jwk"].(map[string]any)
	if !ok {
		t.Fatalf("DPoP jwk fehlt: %#v", hdr)
	}
	if _, hasD := jwkMap["d"]; hasD {
		t.Fatalf("DPoP Public-JWK darf kein d-Feld enthalten: %#v", jwkMap)
	}
	xRaw, err := base64.RawURLEncoding.DecodeString(jwkMap["x"].(string))
	if err != nil || len(xRaw) != 32 {
		t.Fatalf("DPoP jwk.x ungültig: len=%d err=%v", len(xRaw), err)
	}
	yRaw, err := base64.RawURLEncoding.DecodeString(jwkMap["y"].(string))
	if err != nil || len(yRaw) != 32 {
		t.Fatalf("DPoP jwk.y ungültig: len=%d err=%v", len(yRaw), err)
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("DPoP Claims Base64URL: %v", err)
	}
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		t.Fatalf("DPoP Claims JSON: %v", err)
	}
	sigRaw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigRaw) != 64 {
		t.Fatalf("DPoP Signatur ungültig: len=%d err=%v", len(sigRaw), err)
	}
	uncompressed := make([]byte, 1+len(xRaw)+len(yRaw))
	uncompressed[0] = 0x04
	copy(uncompressed[1:], xRaw)
	copy(uncompressed[1+len(xRaw):], yRaw)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
	if err != nil {
		t.Fatalf("DPoP Public-Key ungültig: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sigRaw[:32]), new(big.Int).SetBytes(sigRaw[32:])) {
		t.Fatal("DPoP ES256 Signatur ungültig")
	}
	return jwkMap["x"].(string), jwkMap["y"].(string), claims
}

func TestUltraPresetScopesAndClientResolution(t *testing.T) {
	adapter := newAdapter()
	cfg, _, _ := setupUltraTestPlugin(t, adapter)

	// Alle drei Presets abwärtskompatibel registriert.
	for _, name := range []string{PresetName, OAuthPresetName, UltraPresetName} {
		if _, ok := llm.ProviderFromConfig(cfg, name); !ok {
			t.Fatalf("Preset %q fehlt nach core.config.load", name)
		}
	}
	ultraProv, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	if ultraProv.URL != DefaultURL || !ultraProv.HasKey || ultraProv.Key != "" || ultraProv.EffectiveAPI() != InteractionsAPI {
		t.Fatalf("google-ai-ultra Preset unerwartet: %#v", ultraProv)
	}
	if ultraProv.Extras["auth"] != "oauth" || ultraProv.Extras["dpop"] != true {
		t.Fatalf("google-ai-ultra Extras unerwartet: %#v", ultraProv.Extras)
	}

	// Client-ID/Secret Fallback (GOOGLE_OAUTH_*) vs Override (GOOGLE_AI_ULTRA_*).
	t.Setenv(EnvClientID, "oauth-cid")
	t.Setenv(EnvClientSecret, "oauth-csec")
	if got := adapter.ultraClientID(cfg); got != "oauth-cid" {
		t.Fatalf("ultraClientID Fallback = %q, erwartet oauth-cid", got)
	}
	if got := adapter.ultraClientSecret(cfg); got != "oauth-csec" {
		t.Fatalf("ultraClientSecret Fallback = %q, erwartet oauth-csec", got)
	}

	t.Setenv(EnvUltraClientID, "ultra-cid")
	t.Setenv(EnvUltraClientSecret, "ultra-csec")
	if got := adapter.ultraClientID(cfg); got != "ultra-cid" {
		t.Fatalf("ultraClientID Override = %q, erwartet ultra-cid", got)
	}
	if got := adapter.ultraClientSecret(cfg); got != "ultra-csec" {
		t.Fatalf("ultraClientSecret Override = %q, erwartet ultra-csec", got)
	}

	// Auth-URL enthält peruserquota-Scope, PKCE S256, state, nonce, access_type=offline, prompt=consent.
	sess, _, err := adapter.startUltraPKCELoginSession(cfg, true)
	if err != nil {
		t.Fatalf("startUltraPKCELogin: %v", err)
	}
	defer sess.Close()
	u, err := url.Parse(sess.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	wantScope := "openid email profile https://www.googleapis.com/auth/generative-language.peruserquota"
	if q.Get("scope") != wantScope ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" ||
		q.Get("state") == "" ||
		q.Get("nonce") == "" ||
		q.Get("access_type") != "offline" ||
		q.Get("prompt") != "consent" {
		t.Fatalf("Ultra Auth-URL Parameter unerwartet: %v", q)
	}

	// Fehlende Client-ID bricht vor Listener-Start ab.
	t.Setenv(EnvUltraClientID, "")
	t.Setenv(EnvClientID, "")
	if _, _, err := adapter.startUltraPKCELoginSession(cfg, true); err == nil || !strings.Contains(err.Error(), EnvUltraClientID) {
		t.Fatalf("Fehlende Client-ID hätte Fehler mit %s liefern müssen, bekam: %v", EnvUltraClientID, err)
	}
}

func TestUltraExchangeDPoPIDTokenAndPersistenceIsolation(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	serverNow := fakeNow.Add(30 * time.Minute)

	// 1. ID-Token-Fehlerfälle prüfen: keiner darf Tokens persistieren (auch über vollständigen Login-Session-Pfad).
	errCfg, _, _ := setupUltraTestPlugin(t, newAdapter())
	idErrorPayloads := []struct {
		name    string
		idToken string
	}{
		{"fehlend", ""},
		{"malformiert", "a.b"},
		{"iss", makeUltraIDToken(t, map[string]any{"iss": "https://evil.example", "aud": "ultra-client-1", "nonce": "n", "exp": fakeNow.Add(time.Hour).Unix()})},
		{"aud", makeUltraIDToken(t, map[string]any{"iss": "https://accounts.google.com", "aud": "wrong-cid", "nonce": "n", "exp": fakeNow.Add(time.Hour).Unix()})},
		{"nonce", makeUltraIDToken(t, map[string]any{"iss": "https://accounts.google.com", "aud": "ultra-client-1", "nonce": "wrong-n", "exp": fakeNow.Add(time.Hour).Unix()})},
		{"exp", makeUltraIDToken(t, map[string]any{"iss": "https://accounts.google.com", "aud": "ultra-client-1", "nonce": "n", "exp": fakeNow.Add(-time.Minute).Unix()})},
	}
	for _, tc := range idErrorPayloads {
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.should-not-persist",
				"refresh_token": "1//should-not-persist",
				"id_token":      tc.idToken,
				"expires_in":    3600,
			})
		}))
		badAdapter := newAdapter()
		badAdapter.AuthURL = "https://accounts.example/o/oauth2/v2/auth"
		badAdapter.TokenURL = badSrv.URL
		badAdapter.ClientID = "ultra-client-1"
		badAdapter.HTTPClient = badSrv.Client()
		badAdapter.Now = func() time.Time { return fakeNow }
		sess, _, sessErr := badAdapter.startUltraPKCELoginSession(errCfg, true)
		if sessErr != nil {
			badSrv.Close()
			t.Fatalf("startUltraPKCELogin (%s): %v", tc.name, sessErr)
		}
		parsedAuth, _ := url.Parse(sess.AuthURL)
		cbURL, _ := url.Parse(parsedAuth.Query().Get("redirect_uri"))
		cq := cbURL.Query()
		cq.Set("code", "code-err")
		cq.Set("state", parsedAuth.Query().Get("state"))
		cbURL.RawQuery = cq.Encode()
		cbResp, cbGetErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbURL.String())
		if cbGetErr == nil {
			_ = cbResp.Body.Close()
		}
		_, err := sess.WaitAndExchange(context.Background())
		sess.Close()
		badSrv.Close()
		if err == nil {
			t.Fatalf("ID-Token-Fehlerfall %q hätte fehlschlagen müssen", tc.name)
		}
		if _, found, loadErr := badAdapter.ultraStore(errCfg).Load(context.Background(), UltraPresetName); loadErr != nil || found {
			t.Fatalf("ID-Token-Fehlerfall %q darf keine Tokens persistieren: found=%v err=%v", tc.name, found, loadErr)
		}
	}

	// 2. Vollständiger interaktiver Ultra-Login via /provider + CLI-Schutz + DPoP-Retries + 0600-Persistenz.
	var tokenAttempts atomic.Int32
	var capturedNonce atomic.Value
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := tokenAttempts.Add(1)
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		_, _, claims := verifyUltraDPoPHeader(t, r.Header.Get("DPoP"))
		if claims["jti"] != auth.DPoPJTIForCode(form.Get("code")) {
			t.Fatalf("jti != sha256(code)")
		}
		switch n {
		case 1:
			w.Header().Set("Date", serverNow.UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
		case 2:
			if int64(claims["iat"].(float64)) != serverNow.Unix() {
				t.Fatalf("Clock-Skew nicht korrigiert: got=%v want=%d", claims["iat"], serverNow.Unix())
			}
			w.Header().Set("DPoP-Nonce", "ultra-nonce-2")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
		default:
			if claims["nonce"] != "ultra-nonce-2" {
				t.Fatalf("erwartete DPoP nonce=ultra-nonce-2, bekam %v", claims["nonce"])
			}
			w.Header().Set("DPoP-Nonce", "ultra-nonce-persisted")
			nonceVal, _ := capturedNonce.Load().(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.ultra-access",
				"refresh_token": "1//ultra-refresh",
				"id_token": makeUltraIDToken(t, map[string]any{
					"iss":   "https://accounts.google.com",
					"aud":   "ultra-client-1",
					"nonce": nonceVal,
					"exp":   fakeNow.Add(1 * time.Hour).Unix(),
				}),
				"expires_in": 3600,
				"token_type": "DPoP",
			})
		}
	}))
	defer srv2.Close()

	adapter := newAdapter()
	adapter.AuthURL = "https://accounts.example/o/oauth2/v2/auth"
	adapter.TokenURL = srv2.URL + "/token"
	adapter.ClientID = "ultra-client-1"
	adapter.HTTPClient = srv2.Client()
	adapter.Now = func() time.Time { return fakeNow }

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	cfg2, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	adapter.Config = cfg2
	k := core.NewKernel(cfg2, hooks, cmds, plugins, nil)
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg2.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := cfg2.SetEnv(EnvAccessToken, "ya29.legacy-oauth"); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg2, hooks, llm.NewClient(cfg2, hooks, srv2.Client()), ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// CLI `/provider google-ai-ultra` startet KEINEN Login.
	if code, err := cmds.Run(context.Background(), "/provider "+UltraPresetName); err != nil || code != 0 {
		t.Fatalf("CLI /provider %s Fehler (%d, %v)", UltraPresetName, code, err)
	}
	if tokenAttempts.Load() != 0 {
		t.Fatalf("CLI /provider darf keinen Login starten (attempts=%d)", tokenAttempts.Load())
	}

	// Interaktives /provider -> google-ai-ultra -> Loopback + DPoP + ID-Token + 0600-Persistenz.
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var cbErr atomic.Value
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, _, note, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(UltraPresetName)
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
			u, _ := url.Parse(authURLStr)
			capturedNonce.Store(u.Query().Get("nonce"))
			go func(parsed *url.URL) {
				cbURL, _ := url.Parse(parsed.Query().Get("redirect_uri"))
				cq := cbURL.Query()
				cq.Set("code", "ultra-auth-code")
				cq.Set("state", parsed.Query().Get("state"))
				cbURL.RawQuery = cq.Encode()
				resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbURL.String())
				if getErr != nil {
					cbErr.Store(getErr.Error())
					return
				}
				_ = resp.Body.Close()
			}(u)
		}
		<-c.Context.Done()
		return c.Context.Err()
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider %s Fehler (%d, %v)", UltraPresetName, code, err)
	}
	if v := cbErr.Load(); v != nil {
		t.Fatalf("Callback Fehler: %v", v)
	}

	// 0600-Persistenz prüfen + Trennung von gemini-oauth.
	storePath := filepath.Join(home, "auth", "google-ai-ultra.json")
	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", storePath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("Ultra Token-Datei Mode = %o, erwartet 0600", info.Mode().Perm())
	}
	saved, ok, err := adapter.ultraStore(cfg2).Load(context.Background(), UltraPresetName)
	if err != nil || !ok {
		t.Fatalf("ultraStore Load: ok=%v err=%v", ok, err)
	}
	if saved.AccessToken != "ya29.ultra-access" || saved.RefreshToken != "1//ultra-refresh" ||
		saved.DPoPNonce != "ultra-nonce-persisted" || saved.DPoPKey == "" {
		t.Fatalf("gespeichertes Ultra TokenSet unerwartet: %+v", saved)
	}
	if cfg2.Env()[EnvAccessToken] != "ya29.legacy-oauth" {
		t.Fatalf("gemini-oauth .env wurde überschrieben: %q", cfg2.Env()[EnvAccessToken])
	}
	// Keine Secrets in UI-Ausgabe.
	if strings.Contains(stdout.String(), saved.DPoPKey) || strings.Contains(stdout.String(), saved.AccessToken) {
		t.Fatal("UI-Ausgabe darf keine Secrets enthalten")
	}

	// 3. Vorhandener Ultra-Login -> keep behält Tokens; Esc bricht ohne Provider-Wechsel ab; WithAskingSuppressed unterdrückt Dialog.
	hitsBeforeKeep := tokenAttempts.Load()
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(UltraPresetName)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider keep Fehler (%d, %v)", code, err)
	}
	if tokenAttempts.Load() != hitsBeforeKeep {
		t.Fatalf("keep darf keinen neuen Exchange starten (before=%d after=%d)", hitsBeforeKeep, tokenAttempts.Load())
	}

	if err := cfg2.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, _, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(UltraPresetName)
			return nil
		}
		return core.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc im keep/new-Dialog Fehler (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc darf Provider nicht wechseln: %q", prov)
	}

	var suppressedDialog atomic.Bool
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(_ *core.Call) error {
		suppressedDialog.Store(true)
		return core.ErrDialogCancelled
	})
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	res, err := hooks.InvokeContext(suppressedCtx, core.HookModelChooseProvider, func(_ context.Context, _ *core.Call) (any, error) {
		return UltraPresetName, nil
	}, llm.ListProviders(cfg2), cfg2, hooks, ui)
	if err != nil || res != UltraPresetName || suppressedDialog.Load() {
		t.Fatalf("WithAskingSuppressed hätte Ultra-Dialog unterdrücken müssen: res=%v err=%v ran=%v", res, err, suppressedDialog.Load())
	}
}

func TestUltraRefreshConcurrencyReadinessAndSecretHygiene(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	serverNow := fakeNow.Add(45 * time.Minute)
	key, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	marshaledKey, err := auth.MarshalDPoPKey(key)
	if err != nil {
		t.Fatal(err)
	}
	wantJWK, err := auth.PublicJWKFromDPoPKey(key)
	if err != nil {
		t.Fatal(err)
	}

	var refreshHits atomic.Int32
	var seenMu sync.Mutex
	var seenRefreshJTIs []string
	var seenBearer atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			n := refreshHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(raw))
			if form.Get("grant_type") != "refresh_token" {
				t.Fatalf("grant_type = %q", form.Get("grant_type"))
			}
			jx, jy, claims := verifyUltraDPoPHeader(t, r.Header.Get("DPoP"))
			if jx != wantJWK.X || jy != wantJWK.Y {
				t.Fatal("Refresh nutzt nicht den persistierten DPoP-Key")
			}
			seenMu.Lock()
			seenRefreshJTIs = append(seenRefreshJTIs, claims["jti"].(string))
			seenMu.Unlock()

			switch n {
			case 1:
				if claims["nonce"] != "initial-nonce" {
					t.Fatalf("initialer Refresh-Nonce = %v, erwartet initial-nonce", claims["nonce"])
				}
				w.Header().Set("DPoP-Nonce", "rotated-nonce-1")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
			case 2:
				if claims["nonce"] != "rotated-nonce-1" {
					t.Fatalf("Retry-Nonce = %v, erwartet rotated-nonce-1", claims["nonce"])
				}
				w.Header().Set("Date", serverNow.UTC().Format(http.TimeFormat))
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
			default:
				if int64(claims["iat"].(float64)) != serverNow.Unix() {
					t.Fatalf("Refresh Clock-Skew nicht korrigiert: got=%v want=%d", claims["iat"], serverNow.Unix())
				}
				time.Sleep(15 * time.Millisecond)
				w.Header().Set("DPoP-Nonce", "rotated-nonce-final")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "ya29.ultra-refreshed",
					"refresh_token": "1//ultra-rt-rotated",
					"expires_in":    3600,
				})
			}
		case r.Method == http.MethodGet && (r.URL.Path == "/models" || r.URL.Path == "/v1beta/models"):
			seenBearer.Store(r.Header.Get("Authorization"))
			if r.Header.Get("x-goog-api-key") != "" {
				t.Fatal("x-goog-api-key darf bei Ultra OAuth nicht gesendet werden")
			}
			_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.TokenURL = srv.URL + "/token"
	adapter.ClientID = "ultra-cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _ := setupUltraTestPlugin(t, adapter)

	// Persistiere ablaufendes Ultra-Token mit DPoP-Key und Nonce.
	if err := adapter.ultraStore(cfg).Save(context.Background(), UltraPresetName, auth.TokenSet{
		AccessToken:  "ya29.ultra-expiring",
		RefreshToken: "1//ultra-rt-init",
		TokenType:    "DPoP",
		ExpiresAt:    fakeNow.Add(15 * time.Second),
		Scopes:       slices.Clone(DefaultUltraScopes),
		DPoPKey:      marshaledKey,
		DPoPNonce:    "initial-nonce",
	}); err != nil {
		t.Fatal(err)
	}

	// Nebenläufiger Refresh -> genau 1 Refresh-Sequenz (3 HTTP-Calls inkl. der 2 Retries).
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Go(func() {
			tok, err := adapter.ensureFreshUltraToken(context.Background(), cfg)
			if err != nil {
				errs <- err
				return
			}
			if tok != "ya29.ultra-refreshed" {
				errs <- context.DeadlineExceeded
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Nebenläufiger Ultra-Refresh Fehler: %v", err)
	}
	if refreshHits.Load() != 3 {
		t.Fatalf("erwartete 3 /token Calls (1 + 2 Retries), bekam %d", refreshHits.Load())
	}
	seenMu.Lock()
	jtis := slices.Clone(seenRefreshJTIs)
	seenMu.Unlock()
	if len(jtis) != 3 || jtis[0] == jtis[1] || jtis[1] == jtis[2] || jtis[0] == jtis[2] {
		t.Fatalf("Refresh muss zufällige eindeutige jtis verwenden: %v", jtis)
	}

	// Persistierte Rotation + 0600 prüfen.
	persisted, ok, err := adapter.ultraStore(cfg).Load(context.Background(), UltraPresetName)
	if err != nil || !ok {
		t.Fatalf("Load nach Refresh: ok=%v err=%v", ok, err)
	}
	if persisted.AccessToken != "ya29.ultra-refreshed" ||
		persisted.RefreshToken != "1//ultra-rt-rotated" ||
		persisted.DPoPNonce != "rotated-nonce-final" ||
		persisted.DPoPKey != marshaledKey {
		t.Fatalf("rotierte Ultra-Tokens unerwartet: %+v", persisted)
	}

	// LLM Models nutzt Bearer-Token auf *.googleapis.com (und entfernt x-goog-api-key).
	ultraProv, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	ultraProv.Headers = map[string]string{"x-goog-api-key": "strip-me"}
	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	googleHTTP := &http.Client{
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
	client := llm.NewClient(cfg, hooks, googleHTTP)
	if _, err := client.Models(context.Background(), ultraProv); err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if seenBearer.Load() != "Bearer ya29.ultra-refreshed" {
		t.Fatalf("Authorization Header = %v", seenBearer.Load())
	}

	// Ungültige / Nicht-Google-Ziel-URLs müssen Ultra-Token-Versand und CheckAuthReady abweisen.
	for _, badURL := range []string{"http://generativelanguage.googleapis.com/v1beta", "https://evil.example/v1beta", ""} {
		badProv := ultraProv.Clone()
		badProv.URL = badURL
		if _, err := client.Models(context.Background(), badProv); err == nil {
			t.Fatalf("Ungültige Ultra-Ziel-URL %q hätte abgelehnt werden müssen", badURL)
		}
		badURLReady := client.CheckAuthReady(context.Background(), badProv)
		if badURLReady.Status != llm.AuthStatusExcluded || badURLReady.Mode != llm.AuthModeOAuth {
			t.Fatalf("Ungültige Ultra-Ziel-URL %q muss Excluded liefern: %+v", badURL, badURLReady)
		}
	}

	// Netzwerkfreies CheckAuthReady + Secret-Hygiene.
	noNetClient := llm.NewClient(cfg, hooks, &http.Client{
		Transport: testutil.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf machen")
			return nil, nil
		}),
	})
	ready := noNetClient.CheckAuthReady(context.Background(), ultraProv)
	if ready.Status != llm.AuthStatusAvailable || ready.Mode != llm.AuthModeOAuth || len(ready.AuthContextHash) != 64 {
		t.Fatalf("CheckAuthReady valid unerwartet: %+v", ready)
	}
	for _, secret := range []string{persisted.AccessToken, persisted.RefreshToken, persisted.DPoPKey, persisted.DPoPNonce} {
		if strings.Contains(ready.AuthContextHash, secret) || strings.Contains(ready.Reason, secret) {
			t.Fatal("Secret im AuthReadiness geleakt")
		}
	}

	// Ungültiger DPoP-Key -> Excluded.
	badKeySet := persisted
	badKeySet.DPoPKey = "corrupt"
	_ = adapter.ultraStore(cfg).Save(context.Background(), UltraPresetName, badKeySet)
	badReady := noNetClient.CheckAuthReady(context.Background(), ultraProv)
	if badReady.Status != llm.AuthStatusExcluded {
		t.Fatalf("Korrupter DPoPKey muss Excluded liefern: %+v", badReady)
	}

	// Fehlende Credentials -> Excluded.
	_ = adapter.ultraStore(cfg).Delete(context.Background(), UltraPresetName)
	missingReady := noNetClient.CheckAuthReady(context.Background(), ultraProv)
	if missingReady.Status != llm.AuthStatusExcluded || missingReady.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlende Ultra-Credentials müssen Excluded liefern: %+v", missingReady)
	}
}

func TestUltraIsolatedLocalDirFallbackAndSourceWriteback(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	globalKey, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	globalKeyStr, err := auth.MarshalDPoPKey(globalKey)
	if err != nil {
		t.Fatal(err)
	}
	localKey, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	localKeyStr, err := auth.MarshalDPoPKey(localKey)
	if err != nil {
		t.Fatal(err)
	}

	var refreshSeq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := refreshSeq.Add(1)
		verifyUltraDPoPHeader(t, r.Header.Get("DPoP"))
		w.Header().Set("DPoP-Nonce", "nonce-after-refresh")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.global-refreshed",
				"refresh_token": "1//global-rt-rotated",
				"expires_in":    3600,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.local-refreshed",
			"refresh_token": "1//local-rt-rotated",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.TokenURL = srv.URL + "/token"
	adapter.ClientID = "ultra-cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _ := setupUltraTestPlugin(t, adapter)

	// 1. Globaler Login in core.Home().
	homeStore := auth.NewFileTokenStore(core.Home())
	if err := homeStore.Save(context.Background(), UltraPresetName, auth.TokenSet{
		AccessToken:  "ya29.global-expiring",
		RefreshToken: "1//global-rt-init",
		TokenType:    "DPoP",
		ExpiresAt:    fakeNow.Add(15 * time.Second),
		DPoPKey:      globalKeyStr,
		DPoPNonce:    "global-nonce",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Isolierter Chat setzt cfg.LocalDir auf eigenes Chat-Verzeichnis.
	isolatedDir := filepath.Join(core.Home(), "chats", "isolated-chat-1")
	if err := os.MkdirAll(isolatedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.LocalDir = isolatedDir

	ultraProv, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	noNetClient := llm.NewClient(cfg, hooks, &http.Client{
		Transport: testutil.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf machen")
			return nil, nil
		}),
	})
	// Ablaufendes Token mit Refresh-Token aus globalem Store -> Unknown (nicht Excluded!).
	ready := noNetClient.CheckAuthReady(context.Background(), ultraProv)
	if ready.Status != llm.AuthStatusUnknown || ready.Mode != llm.AuthModeOAuth {
		t.Fatalf("Isolierter Chat mit globalem Ultra-Login erwartet Unknown (Refresh möglich), bekam: %+v", ready)
	}
	if !adapter.hasExistingLogin(context.Background(), cfg, true) {
		t.Fatal("hasExistingLogin muss globalen Ultra-Login im isolierten Chat erkennen")
	}

	// Refresh lädt aus Home-Store und schreibt rotierte Tokens zurück in Home-Store (nicht LocalDir).
	tok, err := adapter.ensureFreshUltraToken(context.Background(), cfg)
	if err != nil {
		t.Fatalf("ensureFreshUltraToken im isolierten Chat fehlgeschlagen: %v", err)
	}
	if tok != "ya29.global-refreshed" {
		t.Fatalf("AccessToken = %q, erwartet ya29.global-refreshed", tok)
	}
	homeAfter, ok, err := homeStore.Load(context.Background(), UltraPresetName)
	if err != nil || !ok || homeAfter.RefreshToken != "1//global-rt-rotated" || homeAfter.AccessToken != "ya29.global-refreshed" {
		t.Fatalf("Home-Store wurde nicht aktualisiert: ok=%v err=%v toks=%+v", ok, err, homeAfter)
	}
	if _, statErr := os.Stat(filepath.Join(isolatedDir, "auth", "google-ai-ultra.json")); !os.IsNotExist(statErr) {
		t.Fatalf("Isolierter Refresh aus Home-Store darf keine Datei in LocalDir anlegen: %v", statErr)
	}
	readyAfter := noNetClient.CheckAuthReady(context.Background(), ultraProv)
	if readyAfter.Status != llm.AuthStatusAvailable || readyAfter.Mode != llm.AuthModeOAuth {
		t.Fatalf("Isolierter Chat nach globalem Refresh erwartet Available, bekam: %+v", readyAfter)
	}

	// 3. Expliziter lokaler Override in LocalDir hat Vorrang und schreibt zurück nach LocalDir.
	localStore := auth.NewFileTokenStore(isolatedDir)
	if err := localStore.Save(context.Background(), UltraPresetName, auth.TokenSet{
		AccessToken:  "ya29.local-expiring",
		RefreshToken: "1//local-rt-init",
		TokenType:    "DPoP",
		ExpiresAt:    fakeNow.Add(10 * time.Second),
		DPoPKey:      localKeyStr,
		DPoPNonce:    "local-nonce",
	}); err != nil {
		t.Fatal(err)
	}
	tokLocal, err := adapter.ensureFreshUltraToken(context.Background(), cfg)
	if err != nil || tokLocal != "ya29.local-refreshed" {
		t.Fatalf("Lokaler Override Refresh unerwartet: tok=%q err=%v", tokLocal, err)
	}
	localAfter, ok, err := localStore.Load(context.Background(), UltraPresetName)
	if err != nil || !ok || localAfter.RefreshToken != "1//local-rt-rotated" {
		t.Fatalf("LocalDir-Store nicht aktualisiert: ok=%v err=%v toks=%+v", ok, err, localAfter)
	}
	homeStill, ok, err := homeStore.Load(context.Background(), UltraPresetName)
	if err != nil || !ok || homeStill.RefreshToken != "1//global-rt-rotated" {
		t.Fatalf("Home-Store darf durch lokalen Refresh nicht überschrieben werden: %+v", homeStill)
	}
}

func TestUltraConfigLoadCustomAPIKeyBackwardCompat(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var gotAPIKey atomic.Value
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey.Store(r.Header.Get("x-goog-api-key"))
		gotAuth.Store(r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]}]}`)
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _ := setupUltraTestPlugin(t, adapter)

	// 1. Echte config.json mit manuellem google-ai-ultra-Eintrag + $GEMINI_API_KEY ohne extras.
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			UltraPresetName: map[string]any{
				"api": "gemini",
				"key": "$GEMINI_API_KEY",
				"url": srv.URL,
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "AIza-legacy-ultra-key")

	prov, ok := llm.ProviderFromConfig(cfg, UltraPresetName)
	if !ok {
		t.Fatal("google-ai-ultra fehlt nach Reload")
	}
	if isUltraMode(prov) {
		t.Fatalf("Manueller google-ai-ultra mit $GEMINI_API_KEY darf nicht im Ultra-DPoP-Modus landen: %#v", prov)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	ready := client.CheckAuthReady(context.Background(), prov)
	if ready.Status != llm.AuthStatusAvailable || ready.Mode != llm.AuthModeAPIKey {
		t.Fatalf("CheckAuthReady für manuellen API-Key-Provider unerwartet: %+v", ready)
	}
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("Models für manuellen API-Key-Provider fehlgeschlagen: %v", err)
	}
	if gotAPIKey.Load() != "AIza-legacy-ultra-key" || gotAuth.Load() != "" {
		t.Fatalf("Header unerwartet: x-goog-api-key=%v Authorization=%v", gotAPIKey.Load(), gotAuth.Load())
	}

	// 2. Echte config.json mit $GEMINI_API_KEY + extras.auth="oauth" (ohne dpop) nutzt weiterhin gemini-oauth.
	if err := cfg.SetEnv(EnvAccessToken, "ya29.legacy-oauth-via-cfg"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, "1750003600"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			UltraPresetName: map[string]any{
				"api":    "gemini",
				"key":    "$GEMINI_API_KEY",
				"url":    srv.URL,
				"extras": map[string]any{"auth": "oauth"},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	provOAuth, _ := llm.ProviderFromConfig(cfg, UltraPresetName)
	if isUltraMode(provOAuth) {
		t.Fatalf("Manueller google-ai-ultra mit extras.auth=oauth ohne dpop darf nicht im Ultra-DPoP-Modus landen: %#v", provOAuth)
	}
	if _, err := client.Models(context.Background(), provOAuth); err != nil {
		t.Fatalf("Models für legacy extras.auth=oauth fehlgeschlagen: %v", err)
	}
	if gotAuth.Load() != "Bearer ya29.legacy-oauth-via-cfg" {
		t.Fatalf("Legacy OAuth Bearer unerwartet: %v", gotAuth.Load())
	}
}

func TestUltraInteractiveChooseProviderCustomAPIKeyBackwardCompat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected token endpoint call", http.StatusInternalServerError)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name     string
		clientID string
		provCfg  map[string]any
		expect   string
	}{
		{
			name:     "custom_key_without_client_id",
			clientID: "",
			provCfg: map[string]any{
				"api": "gemini",
				"key": "$GEMINI_API_KEY",
			},
			expect: "API Key ($GEMINI_API_KEY)",
		},
		{
			name:     "custom_key_with_client_id",
			clientID: "ultra-cid-unused",
			provCfg: map[string]any{
				"api": "gemini",
				"key": "$GEMINI_API_KEY",
			},
			expect: "API Key ($GEMINI_API_KEY)",
		},
		{
			name:     "explicit_auth_api_key",
			clientID: "ultra-cid-unused",
			provCfg: map[string]any{
				"extras": map[string]any{"auth": "api-key"},
			},
			expect: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newAdapter()
			adapter.TokenURL = srv.URL + "/token"
			adapter.ClientID = tc.clientID
			adapter.HTTPClient = srv.Client()
			cfg, hooks, cmds := setupUltraTestPlugin(t, adapter)
			t.Setenv("GEMINI_API_KEY", "AIza-legacy-ultra-key")

			if err := cfg.Save(map[string]any{
				"provider": "openai",
				"providers": map[string]any{
					UltraPresetName: tc.provCfg,
				},
			}, true); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Reload(); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
			modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, srv.Client()), ui)
			testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

			hooks.After("input.asking", 0, func(c *core.Call) error {
				c.Result = true
				return nil
			})
			var dialogLabels []string
			hooks.Before("input.run", 0, func(c *core.Call) error {
				label, _, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
				if !ok {
					return core.ErrDialogCancelled
				}
				dialogLabels = append(dialogLabels, label)
				switch label {
				case "Provider":
					c.SetResult(UltraPresetName)
					return nil
				case "API Key ($GEMINI_API_KEY)":
					c.SetResult("use")
					return nil
				default:
					t.Fatalf("Unerwarteter Dialog (Ultra OAuth Login darf nicht starten): %q", label)
					return core.ErrDialogCancelled
				}
			})

			if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
				t.Fatalf("Interaktives /provider %s fehlgeschlagen (%d, %v)", UltraPresetName, code, err)
			}
			if prov, _ := modelExt.ActiveSelection(); prov != UltraPresetName {
				t.Fatalf("Aktiver Provider = %q, erwartet %q", prov, UltraPresetName)
			}
			if tc.expect != "" && !slices.Contains(dialogLabels, tc.expect) {
				t.Fatalf("Erwarteter Dialog %q fehlte in %v", tc.expect, dialogLabels)
			}
			if _, found, err := adapter.ultraStore(cfg).Load(context.Background(), UltraPresetName); err != nil || found {
				t.Fatalf("Es dürfen keine Ultra-OAuth-Tokens angelegt werden: found=%v err=%v", found, err)
			}
		})
	}
}

func TestUltraIDTokenValidationWithFastLocalClockSkew(t *testing.T) {
	localNow := time.Unix(1_750_000_000, 0)
	serverNow := localNow.Add(-2 * time.Hour) // Lokale Uhr geht 2h vor.
	key, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}

	makeExchangeServer := func(idExp time.Time) *httptest.Server {
		var attempts atomic.Int32
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			_, _, claims := verifyUltraDPoPHeader(t, r.Header.Get("DPoP"))
			if n == 1 {
				w.Header().Set("Date", serverNow.UTC().Format(http.TimeFormat))
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
				return
			}
			if int64(claims["iat"].(float64)) != serverNow.Unix() {
				t.Fatalf("Clock-Skew nicht korrigiert: got=%v want=%d", claims["iat"], serverNow.Unix())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.fast-clock",
				"refresh_token": "1//fast-clock-rt",
				"id_token": makeUltraIDToken(t, map[string]any{
					"iss":   "https://accounts.google.com",
					"aud":   "ultra-client-skew",
					"nonce": "session-nonce-1",
					"exp":   idExp.Unix(),
				}),
				"expires_in": 3600,
			})
		}))
	}

	// Gültiges ID-Token (serverNow + 1h, also 1h vor localNow) muss nach Skew-Korrektur gelingen.
	okSrv := makeExchangeServer(serverNow.Add(1 * time.Hour))
	defer okSrv.Close()

	adapter := newAdapter()
	adapter.TokenURL = okSrv.URL + "/token"
	adapter.ClientID = "ultra-client-skew"
	adapter.HTTPClient = okSrv.Client()
	adapter.Now = func() time.Time { return localNow }
	cfg, _, _ := setupUltraTestPlugin(t, adapter)

	res, err := adapter.exchangeUltraAuthCode(context.Background(), cfg, "code-1", "http://127.0.0.1:1234/cb", "ver", "session-nonce-1", key)
	if err != nil {
		t.Fatalf("exchangeUltraAuthCode bei 2h vorgehender lokaler Uhr fehlgeschlagen: %v", err)
	}
	if res.Token.AccessToken != "ya29.fast-clock" || res.ClockSkew != -2*time.Hour {
		t.Fatalf("unerwartetes Exchange-Ergebnis: %+v", res)
	}

	// Auf dem Server tatsächlich abgelaufenes ID-Token (serverNow - 1m) muss weiterhin scheitern.
	expSrv := makeExchangeServer(serverNow.Add(-1 * time.Minute))
	defer expSrv.Close()
	adapter.TokenURL = expSrv.URL + "/token"
	adapter.HTTPClient = expSrv.Client()
	if _, err := adapter.exchangeUltraAuthCode(context.Background(), cfg, "code-2", "http://127.0.0.1:1234/cb", "ver", "session-nonce-1", key); err == nil || !strings.Contains(err.Error(), "abgelaufen") {
		t.Fatalf("Abgelaufenes ID-Token relativ zur Serverzeit hätte fehlschlagen müssen, bekam: %v", err)
	}
}

func TestUltraRefreshDoesNotOverwriteConcurrentNewLogin(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	oldKey, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	oldKeyStr, err := auth.MarshalDPoPKey(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	newKey, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	newKeyStr, err := auth.MarshalDPoPKey(newKey)
	if err != nil {
		t.Fatal(err)
	}

	var cfg *core.Config
	var adapter *geminiAdapter

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verifyUltraDPoPHeader(t, r.Header.Get("DPoP"))
		// Simuliere nebenläufigen Neu-Login (z. B. anderer Prozess) während Refresh läuft.
		if saveErr := adapter.ultraStore(cfg).Save(context.Background(), UltraPresetName, auth.TokenSet{
			AccessToken:  "ya29.brand-new-login",
			RefreshToken: "1//brand-new-rt",
			TokenType:    "DPoP",
			ExpiresAt:    fakeNow.Add(1 * time.Hour),
			DPoPKey:      newKeyStr,
			DPoPNonce:    "brand-new-nonce",
		}); saveErr != nil {
			t.Errorf("concurrent login Save failed: %v", saveErr)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.stale-refresh",
			"refresh_token": "1//stale-rotated-rt",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	adapter = newAdapter()
	adapter.TokenURL = srv.URL + "/token"
	adapter.ClientID = "ultra-cid"
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, _, _ = setupUltraTestPlugin(t, adapter)

	if err := adapter.ultraStore(cfg).Save(context.Background(), UltraPresetName, auth.TokenSet{
		AccessToken:  "ya29.old-expiring",
		RefreshToken: "1//old-rt",
		TokenType:    "DPoP",
		ExpiresAt:    fakeNow.Add(10 * time.Second),
		DPoPKey:      oldKeyStr,
		DPoPNonce:    "old-nonce",
	}); err != nil {
		t.Fatal(err)
	}

	tok, err := adapter.ensureFreshUltraToken(context.Background(), cfg)
	if err != nil {
		t.Fatalf("ensureFreshUltraToken Fehler: %v", err)
	}
	if tok != "ya29.brand-new-login" {
		t.Fatalf("erwartete AccessToken des neuen Logins, bekam %q", tok)
	}
	persisted, ok, err := adapter.ultraStore(cfg).Load(context.Background(), UltraPresetName)
	if err != nil || !ok {
		t.Fatalf("Load Fehler: ok=%v err=%v", ok, err)
	}
	if persisted.AccessToken != "ya29.brand-new-login" || persisted.RefreshToken != "1//brand-new-rt" || persisted.DPoPKey != newKeyStr {
		t.Fatalf("Refresh hat neuen Login überschrieben: %+v", persisted)
	}
}
