package kimi

import (
	"bytes"
	"context"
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
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newKimiTestClient(t *testing.T, cfg *core.Config, hooks *core.HookRegistry, srv *httptest.Server) *llm.Client {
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

type dialogBoxView struct {
	label    string
	secret   bool
	choices  []core.Choice
	snapshot func() ([]core.Choice, string)
}

func inspectDialogBox(arg any) (dialogBoxView, error) {
	switch b := arg.(type) {
	case *extensions.Box:
		if b == nil {
			return dialogBoxView{}, fmt.Errorf("nil *extensions.Box")
		}
		return dialogBoxView{
			label:    b.Label,
			secret:   b.Secret,
			choices:  b.Choices,
			snapshot: b.Snapshot,
		}, nil
	case *core.DialogBox:
		if b == nil {
			return dialogBoxView{}, fmt.Errorf("nil *core.DialogBox")
		}
		return dialogBoxView{
			label:    b.Label,
			secret:   b.Secret,
			choices:  b.Choices,
			snapshot: b.Snapshot,
		}, nil
	default:
		return dialogBoxView{}, fmt.Errorf("unerwarteter Dialog-Typ %T", arg)
	}
}

func clearKimiTestEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"KIMI_API_KEY",
		EnvAccessToken,
		EnvRefreshToken,
		EnvExpiresAt,
		EnvClientID,
		EnvScopes,
	} {
		t.Setenv(key, "")
	}
	t.Cleanup(func() {
		for _, key := range []string{
			"KIMI_API_KEY",
			EnvAccessToken,
			EnvRefreshToken,
			EnvExpiresAt,
			EnvClientID,
			EnvScopes,
		} {
			_ = os.Unsetenv(key)
		}
	})
}

func setupKimiTestPlugin(t *testing.T, adapter *Adapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.PluginRegistry) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	clearKimiTestEnv(t)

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

func TestKimiPresetPluginAndConfigOverrides(t *testing.T) {
	p := Preset()
	if PluginName != "s0lite/kimi" || PresetName != "kimi" {
		t.Fatalf("Konstanten unerwartet: PluginName=%q PresetName=%q", PluginName, PresetName)
	}
	if p.Name != "kimi" || p.Key != "$KIMI_API_KEY" || !p.HasKey || p.EffectiveAPI() != "chat" || p.URL != DefaultURL {
		t.Fatalf("Preset() unerwartet: %#v", p)
	}
	regPreset, ok := llm.Presets.Get("kimi")
	if !ok || regPreset.Key != "$KIMI_API_KEY" || regPreset.EffectiveAPI() != "chat" {
		t.Fatalf("llm.Presets.Get(kimi) unerwartet: ok=%v preset=%#v", ok, regPreset)
	}

	cfg, _, _, plugins := setupKimiTestPlugin(t, nil)
	loaded := false
	for _, pl := range plugins.Loaded() {
		if pl.Name == PluginName {
			loaded = true
			break
		}
	}
	if !loaded {
		t.Fatalf("Plugin %q wurde nicht geladen: %#v", PluginName, plugins.Loaded())
	}

	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("kimi-Preset fehlt nach core.config.load")
	}
	if prov.URL != DefaultURL || prov.Key != "$KIMI_API_KEY" || !prov.HasKey || prov.EffectiveAPI() != "chat" {
		t.Fatalf("Geladenes kimi-Preset unerwartet: %#v", prov)
	}

	// Nutzerseitige config.json-Overrides müssen Vorrang vor dem Preset behalten.
	globalRoot := core.Personal("/")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	overrideJSON := `{"providers":{"kimi":{"url":"https://api.moonshot.ai/v1","body":{"temperature":0.25}}}}`
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), []byte(overrideJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	overridden, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("kimi-Preset fehlt nach Reload mit config.json-Override")
	}
	if overridden.URL != "https://api.moonshot.ai/v1" {
		t.Fatalf("config.json URL-Override fehlgeschlagen: got %q", overridden.URL)
	}
	if overridden.Body["temperature"] != 0.25 {
		t.Fatalf("config.json Body-Override fehlgeschlagen: %#v", overridden.Body)
	}
	if overridden.Key != "$KIMI_API_KEY" || overridden.EffectiveAPI() != "chat" {
		t.Fatalf("Preset-Basisfelder nach Override verloren: %#v", overridden)
	}
}

func TestKimiDeviceCodeLoginKeepNewEscSanitizeAndAPIKey(t *testing.T) {
	fakeNow := time.Unix(1_760_000_000, 0)

	var deviceHits atomic.Int32
	var pollHits atomic.Int32
	var cancelAfterPoll atomic.Bool
	var instantToken atomic.Bool

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/oauth/device_authorization":
			deviceHits.Add(1)
			if form.Get("client_id") == "" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusBadRequest)
				return
			}
			// Steuerzeichen zur Prüfung von core.SanitizeTerminalText.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_code":      "dev-code-1",
				"user_code":        "\x1b[31mKIMI-9876\x1b[0m",
				"verification_uri": "https://auth.example/activate\x1b]0;evil\x07",
				"interval":         "1",
				"expires_in":       900,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/oauth/token":
			n := pollHits.Add(1)
			if form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || form.Get("device_code") != "dev-code-1" {
				http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
				return
			}
			if instantToken.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "kimi-oat-race",
					"refresh_token": "kimi-ort-race",
					"expires_in":    3600,
				})
				return
			}
			if cancelAfterPoll.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "authorization_pending"})
				return
			}
			if n == 2 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "slow_down", "error_description": "Please slow down"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "kimi-oat-login-1",
				"refresh_token": "kimi-ort-login-1",
				"expires_in":    3600,
				"token_type":    "Bearer",
			})

		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer authSrv.Close()

	var sleepMu sync.Mutex
	var sleepDurations []time.Duration

	adapter := NewAdapter()
	adapter.AuthBaseURL = authSrv.URL
	adapter.HTTPClient = authSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }
	adapter.Sleep = func(ctx context.Context, d time.Duration) error {
		sleepMu.Lock()
		sleepDurations = append(sleepDurations, d)
		sleepMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Millisecond):
			return nil
		}
	}

	cfg, hooks, cmds, _ := setupKimiTestPlugin(t, adapter)
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, authSrv.Client()), ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. Nicht-interaktives CLI `/provider kimi` startet keinen OAuth-Flow.
	if code, err := cmds.Run(context.Background(), "/provider kimi"); err != nil || code != 0 {
		t.Fatalf("/provider kimi Fehler (%d, %v)", code, err)
	}
	if deviceHits.Load() != 0 {
		t.Fatalf("CLI /provider kimi darf keinen Login starten (deviceHits=%d)", deviceHits.Load())
	}
	if prov, _ := modelExt.ActiveSelection(); prov != PresetName {
		t.Fatalf("Provider = %q, erwartet %q", prov, PresetName)
	}

	// 2. choose_provider mit input.asking == false startet ebenfalls keinen Dialog.
	callRes, err := hooks.InvokeContext(context.Background(), "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || callRes != PresetName || deviceHits.Load() != 0 {
		t.Fatalf("Nicht-interaktives choose_provider darf keinen Login starten: res=%v err=%v hits=%d", callRes, err, deviceHits.Load())
	}

	// 3. WithAskingSuppressed unterdrückt den interaktiven Dialog auch bei input.asking == true.
	var askActive atomic.Bool
	askActive.Store(true)
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = askActive.Load()
		return nil
	})
	var onInputRun core.BeforeFunc
	hooks.Before("input.run", 0, func(c *core.Call) error {
		if onInputRun == nil {
			return extensions.ErrDialogCancelled
		}
		return onInputRun(c)
	})

	var dialogRan atomic.Bool
	onInputRun = func(_ *core.Call) error {
		dialogRan.Store(true)
		return extensions.ErrDialogCancelled
	}
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	res, err := hooks.InvokeContext(suppressedCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || res != PresetName || dialogRan.Load() || deviceHits.Load() != 0 {
		t.Fatalf("WithAskingSuppressed hätte Dialog unterdrücken müssen: res=%v err=%v dialogRan=%v", res, err, dialogRan.Load())
	}

	// 4. Interaktives /provider -> kimi -> API-Key.
	var dialogLabels []string
	onInputRun = func(c *core.Call) error {
		box, err := inspectDialogBox(c.Args[0])
		if err != nil {
			return err
		}
		dialogLabels = append(dialogLabels, box.label)
		switch {
		case box.label == "Provider":
			c.SetResult(PresetName)
		case box.label == "Kimi Auth":
			c.SetResult(authModeAPIKey)
		case box.secret && strings.HasPrefix(box.label, "API Key ("):
			c.SetResult("sk-kimi-from-dialog")
		default:
			return extensions.ErrDialogCancelled
		}
		return nil
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider kimi -> API-Key Fehler (%d, %v)", code, err)
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Kimi Auth", "API Key ($KIMI_API_KEY)"}) {
		t.Fatalf("Dialog-Reihenfolge unerwartet: %v", dialogLabels)
	}
	if cfg.Env()["KIMI_API_KEY"] != "sk-kimi-from-dialog" {
		t.Fatalf("KIMI_API_KEY nicht gespeichert: %#v", cfg.Env())
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeAPIKey {
		t.Fatalf("Auth-Modus = %v, erwartet %q", mode, authModeAPIKey)
	}

	// 5. Interaktives /provider -> kimi -> Kimi-Subscription-OAuth -> Device-Code + slow_down + Sanitize + Mode 0600.
	stdout.Reset()
	var noteMu sync.Mutex
	var seenNote string
	onInputRun = func(c *core.Call) error {
		box, err := inspectDialogBox(c.Args[0])
		if err != nil {
			return err
		}
		switch box.label {
		case "Provider":
			c.SetResult(PresetName)
			return nil
		case "Kimi Auth":
			c.SetResult(authModeOAuth)
			return nil
		case "Kimi Device Login":
			_, note := box.snapshot()
			noteMu.Lock()
			seenNote = note
			noteMu.Unlock()
			<-c.Context.Done()
			return c.Context.Err()
		default:
			return fmt.Errorf("unerwarteter Dialog: %q", box.label)
		}
	}

	loginCtx, loginCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer loginCancel()
	if code, err := cmds.Run(loginCtx, "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider kimi OAuth Fehler (%d, %v)", code, err)
	}

	noteMu.Lock()
	capturedNote := seenNote
	noteMu.Unlock()
	if !strings.Contains(capturedNote, "https://auth.example/activate") || !strings.Contains(capturedNote, "KIMI-9876") || !strings.Contains(capturedNote, "15m") {
		t.Fatalf("Device-Code-Note unvollständig: %q", capturedNote)
	}
	if strings.Contains(capturedNote, "\x1b") || strings.Contains(capturedNote, "\x07") {
		t.Fatalf("Device-Code-Note enthält nicht bereinigte Steuerzeichen: %q", capturedNote)
	}
	if !strings.Contains(stdout.String(), "https://auth.example/activate") || !strings.Contains(stdout.String(), "KIMI-9876") ||
		strings.Contains(stdout.String(), "\x1b") || strings.Contains(stdout.String(), "\x07") {
		t.Fatalf("UI-Ausgabe muss bereinigte URL/Code enthalten: %q", stdout.String())
	}

	sleepMu.Lock()
	gotSleeps := slices.Clone(sleepDurations)
	sleepMu.Unlock()
	// 1s (Poll 1 -> authorization_pending), 1s (Poll 2 -> slow_down), 6s (Poll 3 -> Token)
	if !slices.Equal(gotSleeps, []time.Duration{1 * time.Second, 1 * time.Second, 6 * time.Second}) {
		t.Fatalf("Polling-Intervalle inkl. slow_down unerwartet: %v", gotSleeps)
	}

	envMap := cfg.Env()
	wantExp := strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)
	if envMap[EnvAccessToken] != "kimi-oat-login-1" || envMap[EnvRefreshToken] != "kimi-ort-login-1" || envMap[EnvExpiresAt] != wantExp {
		t.Fatalf("Gespeicherte OAuth-Tokens unerwartet: %#v", envMap)
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeOAuth {
		t.Fatalf("Auth-Modus nach OAuth-Login = %v, erwartet %q", mode, authModeOAuth)
	}
	envPath := filepath.Join(cfg.Closest(), ".env")
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("os.Stat(%s) Fehler: %v", envPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}

	// 6. Vorhandene Tokens -> keep/new -> "keep" behält bestehende Tokens ohne Device-Code-Anfrage.
	hitsBeforeKeep := deviceHits.Load()
	var sawKeepChoice atomic.Bool
	onInputRun = func(c *core.Call) error {
		box, err := inspectDialogBox(c.Args[0])
		if err != nil {
			return err
		}
		switch {
		case box.label == "Provider":
			c.SetResult(PresetName)
			return nil
		case box.label == "Kimi Auth":
			c.SetResult(authModeOAuth)
			return nil
		case len(box.choices) == 2 && box.choices[0].Value == "keep" && box.choices[1].Value == "new":
			sawKeepChoice.Store(true)
			c.SetResult("keep")
			return nil
		default:
			return extensions.ErrDialogCancelled
		}
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider kimi keep Fehler (%d, %v)", code, err)
	}
	if !sawKeepChoice.Load() || deviceHits.Load() != hitsBeforeKeep {
		t.Fatalf("keep hätte bestehenden Login beibehalten müssen: saw=%v hits=%d->%d", sawKeepChoice.Load(), hitsBeforeKeep, deviceHits.Load())
	}

	// 7. Esc während Device-Code-Polling (und in Kimi Auth / keep-new) bricht ohne Provider-Wechsel ab.
	if err := cfg.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}
	cancelAfterPoll.Store(true)
	onInputRun = func(c *core.Call) error {
		box, err := inspectDialogBox(c.Args[0])
		if err != nil {
			return err
		}
		switch {
		case box.label == "Provider":
			c.SetResult(PresetName)
			return nil
		case box.label == "Kimi Auth":
			c.SetResult(authModeOAuth)
			return nil
		case len(box.choices) == 2 && box.choices[0].Value == "keep":
			c.SetResult("new")
			return nil
		default:
			return extensions.ErrDialogCancelled
		}
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc-Abbruch während Polling hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc-Abbruch darf aktiver Provider nicht gewechselt werden: %q", prov)
	}
	if envMap := cfg.Env(); envMap[EnvAccessToken] != "kimi-oat-login-1" {
		t.Fatalf("Bestehende Tokens hätten bei Esc erhalten bleiben müssen: %#v", envMap)
	}

	for _, cancelAt := range []string{"auth-mode", "keep/new"} {
		onInputRun = func(c *core.Call) error {
			box, err := inspectDialogBox(c.Args[0])
			if err != nil {
				return err
			}
			if box.label == "Provider" {
				c.SetResult(PresetName)
				return nil
			}
			if box.label == "Kimi Auth" && cancelAt == "keep/new" {
				c.SetResult(authModeOAuth)
				return nil
			}
			return extensions.ErrDialogCancelled
		}
		if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
			t.Fatalf("Esc bei %s hätte (0, nil) liefern müssen, bekam (%d, %v)", cancelAt, code, err)
		}
		if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
			t.Fatalf("Nach Esc bei %s darf aktiver Provider nicht gewechselt werden: %q", cancelAt, prov)
		}
	}

	// 8. Race-Schutz: Selbst wenn Polling vor dem Esc-Abbruch abschließt, darf Esc
	// bestehende Tokens, Auth-Modus und Provider nicht überschreiben.
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeAPIKey, "Kimi"); err != nil {
		t.Fatal(err)
	}
	instantToken.Store(true)
	onInputRun = func(c *core.Call) error {
		box, err := inspectDialogBox(c.Args[0])
		if err != nil {
			return err
		}
		switch {
		case box.label == "Provider":
			c.SetResult(PresetName)
			return nil
		case box.label == "Kimi Auth":
			c.SetResult(authModeOAuth)
			return nil
		case len(box.choices) == 2 && box.choices[0].Value == "keep":
			c.SetResult("new")
			return nil
		default:
			<-c.Context.Done()
			return extensions.ErrDialogCancelled
		}
	}
	raceCtx, raceCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer raceCancel()
	if code, err := cmds.Run(raceCtx, "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc-Race-Test hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc-Race darf Provider nicht gewechselt werden: %q", prov)
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeAPIKey {
		t.Fatalf("Nach Esc-Race darf Auth-Modus nicht gewechselt werden: %v", mode)
	}
	if envMap := cfg.Env(); envMap[EnvAccessToken] != "kimi-oat-login-1" || envMap[EnvRefreshToken] != "kimi-ort-login-1" {
		t.Fatalf("Nach Esc-Race dürfen bestehende Tokens nicht überschrieben werden: %#v", envMap)
	}
}

func TestKimiTokenRefreshThresholdsConcurrencyAndProductionConfig(t *testing.T) {
	fakeNow := time.Unix(1_760_000_000, 0)

	var refreshHits atomic.Int32
	var apiHits atomic.Int32
	var failRefresh atomic.Bool
	var slowRefresh atomic.Bool
	var seenAuthMu sync.Mutex
	var seenAuth []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/oauth/token":
			n := refreshHits.Add(1)
			if slowRefresh.Load() {
				time.Sleep(25 * time.Millisecond)
			}
			if failRefresh.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_grant",
					"error_description": "Refresh revoked\x1b[31m",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "kimi-oat-refreshed-" + strconv.Itoa(int(n)),
				"refresh_token": "kimi-ort-rotated-" + strconv.Itoa(int(n)),
				"expires_in":    3600,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			apiHits.Add(1)
			seenAuthMu.Lock()
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			seenAuthMu.Unlock()
			_, _ = io.WriteString(w, `{"data":[{"id":"kimi-for-coding"}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.AuthBaseURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	client := newKimiTestClient(t, cfg, hooks, srv)
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)

	// 1. Restlaufzeit == 60s (>= 60s) -> KEIN Refresh.
	if err := cfg.SetEnv(EnvAccessToken, "kimi-oat-60s"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "kimi-ort-init"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(60*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("Models bei 60s Restlaufzeit Fehler: %v", err)
	}
	if refreshHits.Load() != 0 {
		t.Fatalf("Bei genau 60s Restlaufzeit darf kein Refresh erfolgen (hits=%d)", refreshHits.Load())
	}

	// 2. Restlaufzeit == 59s (< 60s) -> Refresh mit Rotation und 0600 in .env.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(59*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("Models bei 59s Restlaufzeit Fehler: %v", err)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Bei 59s Restlaufzeit erwartet 1 Refresh, bekam %d", refreshHits.Load())
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != "kimi-oat-refreshed-1" || envMap[EnvRefreshToken] != "kimi-ort-rotated-1" {
		t.Fatalf("Token-Rotation in .env unerwartet: %#v", envMap)
	}
	info, err := os.Stat(filepath.Join(cfg.Closest(), ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}

	// 3. Fehlendes Access-Token bei vorhandenem Refresh-Token -> Refresh.
	if err := cfg.SetEnv(EnvAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	_ = os.Unsetenv(EnvAccessToken)
	if _, err := client.Models(context.Background(), prov); err != nil {
		t.Fatalf("Refresh bei fehlendem Access-Token Fehler: %v", err)
	}
	if refreshHits.Load() != 2 {
		t.Fatalf("Bei fehlendem Access-Token erwartet Refresh #2, bekam %d", refreshHits.Load())
	}

	// 4. Nebenläufige Requests bei ablaufendem Token -> Mutex verhindert doppelten Refresh.
	if err := cfg.SetEnv(EnvAccessToken, "kimi-oat-expiring"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "kimi-ort-concurrent"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(15*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	slowRefresh.Store(true)
	hitsBefore := refreshHits.Load()
	const workers = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			_, callErr := client.Models(context.Background(), prov)
			if callErr != nil {
				errCh <- callErr
			}
		})
	}
	wg.Wait()
	close(errCh)
	slowRefresh.Store(false)
	for callErr := range errCh {
		t.Fatalf("Nebenläufiger Models-Aufruf fehlgeschlagen: %v", callErr)
	}
	if delta := refreshHits.Load() - hitsBefore; delta != 1 {
		t.Fatalf("Nebenläufige Requests hätten genau 1 Refresh auslösen dürfen, bekam %d", delta)
	}

	// 5. Fehlgeschlagener Refresh liefert bereinigten Fehler mit /provider-Hinweis.
	failRefresh.Store(true)
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(10*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	_, err = client.Models(context.Background(), prov)
	if err == nil || !strings.Contains(err.Error(), "Refresh revoked") || !strings.Contains(err.Error(), "/provider") || strings.Contains(err.Error(), "\x1b") {
		t.Fatalf("Refresh-Fehler hätte bereinigte Ursache und /provider-Hinweis enthalten müssen, bekam: %v", err)
	}
	failRefresh.Store(false)

	// 6. Abgelaufenes Access-Token ohne Refresh-Token -> klarer Fehler ohne API-Request.
	apiHitsBefore := apiHits.Load()
	if err := cfg.SetEnv(EnvRefreshToken, ""); err != nil {
		t.Fatal(err)
	}
	_ = os.Unsetenv(EnvRefreshToken)
	if err := cfg.SetEnv(EnvAccessToken, "kimi-oat-expired-only"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	_, err = client.Models(context.Background(), prov)
	if err == nil || !strings.Contains(err.Error(), "abgelaufen") || !strings.Contains(err.Error(), "/provider") {
		t.Fatalf("Abgelaufenes Token ohne Refresh-Token hätte klaren Fehler liefern müssen, bekam: %v", err)
	}
	if apiHits.Load() != apiHitsBefore {
		t.Fatalf("Mit abgelaufenem Token ohne Refresh darf kein API-Request gesendet werden")
	}

	// 7. Produktionsmodus (Adapter.Config == nil) nutzt observedCfg aus core.config.load (inkl. localDir/.env).
	localDir := filepath.Join(t.TempDir(), "isolated-local")
	prodHooks := core.NewHookRegistry()
	prodCmds := core.NewCommandRegistry()
	prodPlugins := core.NewPluginRegistry()
	clearKimiTestEnv(t)
	prodCfg, err := core.NewConfigWithHooks(t.TempDir(), localDir, prodHooks)
	if err != nil {
		t.Fatal(err)
	}
	prodAdapter := NewAdapter()
	prodAdapter.AuthBaseURL = srv.URL
	prodAdapter.HTTPClient = srv.Client()
	prodAdapter.Now = func() time.Time { return fakeNow }
	prodKernel := core.NewKernel(prodCfg, prodHooks, prodCmds, prodPlugins, nil)
	prodPlugins.RegisterBundled(prodAdapter.Plugin())
	if err := prodKernel.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := prodCfg.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := prodCfg.SetEnv(EnvAccessToken, "kimi-oat-local-expiring"); err != nil {
		t.Fatal(err)
	}
	if err := prodCfg.SetEnv(EnvRefreshToken, "kimi-ort-local"); err != nil {
		t.Fatal(err)
	}
	if err := prodCfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(10*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	prodClient := newKimiTestClient(t, prodCfg, prodHooks, srv)
	prodProv, _ := llm.ProviderFromConfig(prodCfg, PresetName)
	if _, err := prodClient.Models(context.Background(), prodProv); err != nil {
		t.Fatalf("Produktionsmodus (Adapter.Config == nil) Fehler: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localDir, ".env")); err != nil {
		t.Fatalf("Rotierte Tokens hätten in localDir/.env geschrieben werden müssen: %v", err)
	}
	if got := prodCfg.Env()[EnvAccessToken]; !strings.HasPrefix(got, "kimi-oat-refreshed-") {
		t.Fatalf("Rotiertes Token in localDir/.env unerwartet: %q", got)
	}

	seenAuthMu.Lock()
	defer seenAuthMu.Unlock()
	if len(seenAuth) == 0 || seenAuth[0] != "Bearer kimi-oat-60s" {
		t.Fatalf("Erster Auth-Header unerwartet: %v", seenAuth)
	}
}

func TestKimiAuthHeaderOAuthVsAPIKeyFallbackAndHostGuard(t *testing.T) {
	fakeNow := time.Unix(1_760_000_000, 0)

	var mu sync.Mutex
	var gotAuths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"data":[{"id":"kimi-k2"}]}`)
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)

	directClient := llm.NewClient(cfg, hooks, srv.Client())
	kimiClient := newKimiTestClient(t, cfg, hooks, srv)

	// 1. Keine OAuth-Tokens -> Fallback auf $KIMI_API_KEY.
	t.Setenv("KIMI_API_KEY", "sk-kimi-api-1")
	apiProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	apiProv.URL = srv.URL
	if _, err := directClient.Models(context.Background(), apiProv); err != nil {
		t.Fatalf("API-Key Fallback Models Fehler: %v", err)
	}

	// 2. Aktive OAuth-Tokens bei leerem KIMI_API_KEY gegen Kimi- und Moonshot-HTTPS-Ziele -> OAuth Bearer.
	if err := cfg.SetEnv(EnvAccessToken, "kimi-oauth-bearer"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "kimi-oauth-rt"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KIMI_API_KEY", "")

	for _, targetURL := range []string{
		"https://api.kimi.com/coding/v1",
		"https://api.moonshot.ai/v1",
		"https://api.moonshot.cn/v1",
	} {
		p, _ := llm.ProviderFromConfig(cfg, PresetName)
		p.URL = targetURL
		if _, err := kimiClient.Models(context.Background(), p); err != nil {
			t.Fatalf("OAuth Models gegen %s Fehler: %v", targetURL, err)
		}
	}

	// 3. Expliziter API-Key-Modus nutzt $KIMI_API_KEY trotz gespeicherter OAuth-Tokens.
	t.Setenv("KIMI_API_KEY", "sk-kimi-api-2")
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeAPIKey, "Kimi"); err != nil {
		t.Fatal(err)
	}
	reloadedAPIProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	reloadedAPIProv.URL = srv.URL
	if _, err := directClient.Models(context.Background(), reloadedAPIProv); err != nil {
		t.Fatalf("Expliziter API-Key-Modus Fehler: %v", err)
	}

	// 4. Expliziter OAuth-Modus schlägt $KIMI_API_KEY auf zulässigem HTTPS-Ziel.
	if err := auth.SaveProviderAuthMode(cfg, PresetName, authModeOAuth, "Kimi"); err != nil {
		t.Fatal(err)
	}
	reloadedOAuthProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	if _, err := kimiClient.Models(context.Background(), reloadedOAuthProv); err != nil {
		t.Fatalf("Expliziter OAuth-Modus Fehler: %v", err)
	}

	// 5. Fremdhost / HTTP-Ziel wird im expliziten OAuth-Modus blockiert (kein Token-Leak).
	for _, badURL := range []string{
		"https://evil.example/v1",
		"http://api.kimi.com/coding/v1",
		srv.URL,
	} {
		badProv := reloadedOAuthProv.Clone()
		badProv.URL = badURL
		if _, err := kimiClient.Models(context.Background(), badProv); err == nil || !strings.Contains(err.Error(), "kimi.com") {
			t.Fatalf("Expliziter OAuth-Modus auf %s hätte blockiert werden müssen, bekam: %v", badURL, err)
		}
	}

	// 6. Nicht-Kimi-Provider erhält kein Kimi-OAuth-Token.
	foreignProv := llm.Provider{
		Name:   "local-proxy",
		URL:    srv.URL,
		Key:    "",
		HasKey: true,
		API:    "chat",
	}
	if _, err := directClient.Models(context.Background(), foreignProv); err != nil {
		t.Fatalf("Fremdprovider Models Fehler: %v", err)
	}

	mu.Lock()
	got := slices.Clone(gotAuths)
	mu.Unlock()
	want := []string{
		"Bearer sk-kimi-api-1",
		"Bearer kimi-oauth-bearer",
		"Bearer kimi-oauth-bearer",
		"Bearer kimi-oauth-bearer",
		"Bearer sk-kimi-api-2",
		"Bearer kimi-oauth-bearer",
		"",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Auth-Header-Sequenz = %v, erwartet %v", got, want)
	}
}

func TestKimiChatCompletionSSERoundtripTextToolCallsAndUsage(t *testing.T) {
	fakeNow := time.Unix(1_760_000_000, 0)

	var reqSeq atomic.Int32
	var mu sync.Mutex
	var gotAuths []string
	var gotPayloads []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)

		mu.Lock()
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		gotPayloads = append(gotPayloads, payload)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		var chunks []string
		if reqSeq.Add(1) == 1 {
			chunks = []string{
				`data: {"model":"kimi-for-coding","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Analysiere..."}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"Ich starte terminal."}}]}`,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_kimi_1","type":"function","function":{"name":"term","arguments":"{\"comm"}}]}}]}`,
				`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"inal","arguments":"and\":\"pwd\"}"}}]}}]}`,
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":35,"total_tokens":155,"prompt_tokens_details":{"cached_tokens":64}}}`,
				`data: [DONE]`,
			}
		} else {
			chunks = []string{
				`data: {"model":"kimi-for-coding","choices":[{"index":0,"delta":{"role":"assistant","content":"Erledigt: /work"},"finish_reason":"stop"}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":140,"completion_tokens":10,"total_tokens":150}}`,
				`data: [DONE]`,
			}
		}
		for _, ch := range chunks {
			_, _ = fmt.Fprintf(w, "%s\n\n", ch)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	if err := cfg.SetEnv(EnvAccessToken, "kimi-sse-access"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "kimi-sse-refresh"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	client := newKimiTestClient(t, cfg, hooks, srv)
	prov, _ := llm.ProviderFromConfig(cfg, PresetName)

	var streamedText, streamedThink strings.Builder
	var streamedCalls []llm.ToolCall

	resp1, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "kimi-for-coding",
		Messages: []llm.Message{
			{Role: "system", Content: "Systemregel"},
			{Role: "user", Content: "Arbeitsverzeichnis prüfen"},
		},
		Tools: []llm.ToolDef{
			{
				Type: "function",
				Function: llm.ToolDefFunction{
					Name:        "terminal",
					Description: "Shell",
					Parameters:  map[string]any{"type": "object"},
				},
			},
		},
		OnText:  func(s string) { streamedText.WriteString(s) },
		OnThink: func(s string) { streamedThink.WriteString(s) },
		OnCall:  func(tc llm.ToolCall) { streamedCalls = append(streamedCalls, tc) },
	})
	if err != nil {
		t.Fatalf("Kimi SSE Complete #1 Fehler: %v", err)
	}
	if streamedText.String() != "Ich starte terminal." {
		t.Fatalf("OnText = %q, erwartet %q", streamedText.String(), "Ich starte terminal.")
	}
	if streamedThink.String() != "Analysiere..." {
		t.Fatalf("OnThink = %q, erwartet %q", streamedThink.String(), "Analysiere...")
	}
	if resp1.Message.Extras["llm.reasoning"] != "Analysiere..." {
		t.Fatalf("Extras[llm.reasoning] = %#v", resp1.Message.Extras["llm.reasoning"])
	}
	if len(streamedCalls) != 1 || len(resp1.Message.ToolCalls) != 1 {
		t.Fatalf("ToolCalls unerwartet: streamed=%#v resp=%#v", streamedCalls, resp1.Message.ToolCalls)
	}
	tc := resp1.Message.ToolCalls[0]
	if tc.ID != "call_kimi_1" || tc.Function.Name != "terminal" || tc.Function.Arguments != `{"command":"pwd"}` {
		t.Fatalf("ToolCall unerwartet: %#v", tc)
	}
	if resp1.Usage.PromptTokens != 120 || resp1.Usage.CompletionTokens != 35 || resp1.Usage.TotalTokens != 155 || resp1.Usage.CachedTokens != 64 {
		t.Fatalf("Usage unerwartet: %#v", resp1.Usage)
	}

	// 2. Turn mit Tool-Ergebnis -> finale Antwort.
	resp2, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "kimi-for-coding",
		Messages: []llm.Message{
			{Role: "system", Content: "Systemregel"},
			{Role: "user", Content: "Arbeitsverzeichnis prüfen"},
			resp1.Message,
			{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: "/work"},
		},
	})
	if err != nil {
		t.Fatalf("Kimi SSE Complete #2 Fehler: %v", err)
	}
	if resp2.Message.Text() != "Erledigt: /work" {
		t.Fatalf("Finale Antwort = %q, erwartet %q", resp2.Message.Text(), "Erledigt: /work")
	}
	if resp2.Usage.PromptTokens != 140 || resp2.Usage.CompletionTokens != 10 || resp2.Usage.TotalTokens != 150 {
		t.Fatalf("Turn-2 Usage unerwartet: %#v", resp2.Usage)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(gotAuths, []string{"Bearer kimi-sse-access", "Bearer kimi-sse-access"}) {
		t.Fatalf("Gesendete Auth-Header unerwartet: %v", gotAuths)
	}
	if len(gotPayloads) != 2 {
		t.Fatalf("Erwartete 2 Payloads, bekam %d", len(gotPayloads))
	}
	msgs2, _ := gotPayloads[1]["messages"].([]any)
	sawToolResult := false
	for _, rawMsg := range msgs2 {
		if m, ok := rawMsg.(map[string]any); ok && m["role"] == "tool" && m["tool_call_id"] == "call_kimi_1" && m["content"] == "/work" {
			sawToolResult = true
		}
	}
	if !sawToolResult {
		t.Fatalf("Turn-2 Payload fehlt Tool-Ergebnis: %#v", msgs2)
	}
}

func TestKimiUsagesParsingCachingAndHostGuard(t *testing.T) {
	// 1. Parser: limits[] (duration 300, flexFloat Strings) hat Vorrang vor usages.limit_5h; 30d Monatsfenster.
	raw := []byte(`{
		"limits": [
			{"window": {"duration": 300, "timeUnit": "TIME_UNIT_MINUTE"}, "detail": {"limit": "100", "used": "18", "resetTime": "2026-12-17T18:00:00Z"}}
		],
		"usages": {
			"limit_5h": {"used_ratio": 0, "reset_time": "2026-12-17T18:00:00Z"},
			"limit_month_total": {"used_ratio": 0.37, "reset_time": "2027-01-01T00:00:00Z"}
		}
	}`)
	limits := parseKimiUsages(raw, "kimi", "kimi-k2")
	if limits == nil || limits.FiveHour == nil || limits.Secondary == nil {
		t.Fatalf("parseKimiUsages lieferte unvollständige Limits: %+v", limits)
	}
	if limits.FiveHour.UsedPercent != 18 || limits.SecondaryLabel != "30d" || int(limits.Secondary.UsedPercent+0.5) != 37 {
		t.Fatalf("parseKimiUsages Werte unerwartet: 5h=%+v sec=%+v label=%q", limits.FiveHour, limits.Secondary, limits.SecondaryLabel)
	}

	// Fallback auf usages.limit_5h.used_ratio, wenn limits[] fehlt.
	fallbackRaw := []byte(`{"usages":{"limit_5h":{"used_ratio":"0.25","reset_time":"1792500000"}}}`)
	fb := parseKimiUsages(fallbackRaw, "kimi", "kimi-k2")
	if fb == nil || fb.FiveHour == nil || fb.FiveHour.UsedPercent != 25 || fb.FiveHour.ResetAt != 1792500000 {
		t.Fatalf("Fallback limit_5h unerwartet: %+v", fb)
	}

	// 2. Host-Guard ohne UsagesURL: nicht-Kimi-Host bekommt keinen /usages-Request.
	foreignHits := atomic.Int32{}
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer foreignSrv.Close()

	adapter := NewAdapter()
	now := time.Unix(1700000000, 0)
	adapter.Now = func() time.Time { return now }
	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok")
	t.Setenv(EnvRefreshToken, "kimi-rt")
	t.Setenv(EnvExpiresAt, "2999999999")

	if _, ok := adapter.resolveUsagesURL(llm.Provider{Name: "kimi", URL: foreignSrv.URL}); ok {
		t.Fatal("resolveUsagesURL hätte fremden HTTP-Host ohne UsagesURL ablehnen müssen")
	}
	if u, ok := adapter.resolveUsagesURL(llm.Provider{Name: "kimi", URL: DefaultURL}); !ok || u.String() != DefaultURL+"/usages" {
		t.Fatalf("resolveUsagesURL für DefaultURL unerwartet: %v, ok=%v", u, ok)
	}

	// 3. Asynchroner Fetch mit TTL-Cache (60s) über UsagesURL und Hook llm.rate_limits / llm.complete.
	var usageHits atomic.Int32
	var gotAuth atomic.Value
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usageHits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":22}}],"usages":{"limit_month_total":{"used_ratio":0.51}}}`)
	}))
	defer usageSrv.Close()

	adapter.UsagesURL = usageSrv.URL
	adapter.HTTPClient = usageSrv.Client()

	// Erste Anfrage über llm.rate_limits stößt Hintergrund-Fetch an, blockiert aber nicht.
	res, err := hooks.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
	if err != nil {
		t.Fatalf("llm.rate_limits Fehler: %v", err)
	}
	if res != nil {
		t.Fatalf("Vor erstem Fetch erwartet nil, bekam %+v", res)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := hooks.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
		if err != nil {
			t.Fatal(err)
		}
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil {
			if rl.FiveHour == nil || rl.FiveHour.UsedPercent != 22 || rl.Secondary == nil || int(rl.Secondary.UsedPercent+0.5) != 51 {
				t.Fatalf("Gecachte Kimi-Limits unerwartet: %+v", rl)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if usageHits.Load() != 1 {
		t.Fatalf("Erwartete genau 1 /usages-Fetch innerhalb TTL, bekam %d", usageHits.Load())
	}
	if gotAuth.Load() != "Bearer kimi-tok" {
		t.Fatalf("Authorization Header unerwartet: %v", gotAuth.Load())
	}

	// API-Key-Modus verhindert /usages-Fetch komplett.
	now = now.Add(2 * time.Minute)
	if _, ok := adapter.canFetchUsages(llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "api-key"}}, cfg); ok {
		t.Fatal("Im api-key-Modus darf canFetchUsages nicht true liefern")
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("Fremder Host wurde kontaktiert: %d", foreignHits.Load())
	}
}

func TestKimiUsagesRedirectGuardAndPerModelCache(t *testing.T) {

	// 1. Cross-Host-Redirect wird blockiert, Ziel-Server wird nicht kontaktiert.
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	adapter := NewAdapter()
	cfg, _, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok")
	t.Setenv(EnvRefreshToken, "kimi-rt")
	t.Setenv(EnvExpiresAt, "2999999999")
	adapter.UsagesURL = redirSrv.URL
	adapter.HTTPClient = redirSrv.Client()
	u, _ := url.Parse(redirSrv.URL)
	if limits, err := adapter.fetchUsages(context.Background(), cfg, u, "kimi", "kimi-k2"); err == nil || limits != nil {
		t.Fatalf("Cross-Host-Redirect hätte fehlschlagen müssen, bekam (%+v, %v)", limits, err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("Redirect-Ziel wurde trotz Host-Guard kontaktiert: %d", evilHits.Load())
	}

	// 2. Produktionspfad (UsagesURL == ""): Downgrade auf http://api.kimi.com wird abgelehnt.
	var sawHTTP atomic.Bool
	prodAdapter := NewAdapter()
	cfgProd, _, _, _ := setupKimiTestPlugin(t, prodAdapter)
	prodAdapter.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Scheme == "http" {
				sawHTTP.Store(true)
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://api.kimi.com/coding/v1/usages"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		}),
	}
	prodURL, _ := url.Parse("https://api.kimi.com/coding/v1/usages")
	if limits, err := prodAdapter.fetchUsages(context.Background(), cfgProd, prodURL, "kimi", "kimi-k2"); err == nil || limits != nil {
		t.Fatalf("HTTPS->HTTP-Downgrade-Redirect hätte abgelehnt werden müssen: (%+v, %v)", limits, err)
	}
	if sawHTTP.Load() {
		t.Fatal("HTTP-Downgrade-Ziel darf nicht angefragt worden sein")
	}

	// 3. Cache ist pro Modell getrennt: Wechsel auf anderes Modell liefert nicht das alte Limit und löst eigenen Fetch aus.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":11}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":42}}]}`)
	}))
	defer srv.Close()

	modelAdapter := NewAdapter()
	modelAdapter.UsagesURL = srv.URL
	modelAdapter.HTTPClient = srv.Client()
	modelAdapter.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	_, hooks2, _, _ := setupKimiTestPlugin(t, modelAdapter)
	t.Setenv(EnvAccessToken, "kimi-tok")
	t.Setenv(EnvRefreshToken, "kimi-rt")
	t.Setenv(EnvExpiresAt, "2999999999")

	// Erstes Modell kimi-k2 abrufen.
	_, _ = hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil {
			if rl.Model != "kimi-k2" || rl.FiveHour == nil || rl.FiveHour.UsedPercent != 11 {
				t.Fatalf("Erwartetes kimi-k2 Limit 11%%, bekam %+v", rl)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Modellwechsel auf kimi-for-coding innerhalb TTL: darf NICHT sofort kimi-k2-Wert (11%) liefern.
	switchedRes, err := hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-for-coding")
	if err != nil {
		t.Fatal(err)
	}
	if switchedRes != nil {
		t.Fatalf("Nach Modellwechsel auf kimi-for-coding darf kein alter kimi-k2-Cache geliefert werden, bekam %+v", switchedRes)
	}
	deadline = time.Now().Add(2 * time.Second)
	var gotSwitched *llm.RateLimits
	for time.Now().Before(deadline) {
		r, _ := hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-for-coding")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil {
			gotSwitched = rl
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gotSwitched == nil || gotSwitched.Model != "kimi-for-coding" || gotSwitched.FiveHour == nil || gotSwitched.FiveHour.UsedPercent != 42 {
		t.Fatalf("Erwartetes kimi-for-coding Limit 42%%, bekam %+v", gotSwitched)
	}
	if hits.Load() != 2 {
		t.Fatalf("Erwartete 2 getrennte /usages-Fetches je Modell, bekam %d", hits.Load())
	}
}

func TestKimiUsagesCacheInvalidatedOnAuthLogoutAndTTLExpiry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":25}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":77}}]}`)
	}))
	defer srv.Close()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	adapter := NewAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	_, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok-1")
	t.Setenv(EnvRefreshToken, "kimi-rt-1")
	t.Setenv(EnvExpiresAt, "2999999999")

	oauthProv := llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}
	_, _ = hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil && rl.FiveHour != nil && rl.FiveHour.UsedPercent == 25 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Wechsel auf API-Key-Auth -> alter OAuth-Cache darf NICHT mehr geliefert werden.
	apiKeyProv := llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "api-key"}}
	if r, err := hooks.Invoke("llm.rate_limits", nil, apiKeyProv, "kimi-k2"); err != nil || r != nil {
		t.Fatalf("Nach Wechsel auf api-key muss Cache verworfen werden, bekam (%+v, %v)", r, err)
	}
	if r, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2"); err != nil || r != nil {
		t.Fatalf("Cache wurde bei api-key-Wechsel invalidiert und muss vor neuem Fetch nil sein, bekam (%+v, %v)", r, err)
	}

	// Warten auf erneuten Fetch (77%).
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil && rl.FiveHour != nil && rl.FiveHour.UsedPercent == 77 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. TTL-Ablauf (noch eingeloggt) -> stale-while-revalidate liefert bekannten Wert, bis Hintergrund-Refresh fertig ist.
	mu.Lock()
	curNow = curNow.Add(2 * time.Minute)
	mu.Unlock()
	if got := adapter.cachedRateLimits(oauthProv, "kimi-k2", adapter.config()); got == nil || got.FiveHour == nil || got.FiveHour.UsedPercent != 77 {
		t.Fatalf("Stale-while-revalidate muss bei gleichem Auth-Kontext letzten Wert (77%%) behalten, bekam %+v", got)
	}

	// 3. Token-Wechsel invalidiert den Cache für das bisherige Konto.
	t.Setenv(EnvAccessToken, "kimi-tok-2")
	if got := adapter.cachedRateLimits(oauthProv, "kimi-k2", adapter.config()); got != nil {
		t.Fatalf("Nach Token-Wechsel darf alter Cache nicht geliefert werden, bekam %+v", got)
	}

	// 4. Logout simulieren -> sofort nil, kein neuer Fetch.
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	if r, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2"); err != nil || r != nil {
		t.Fatalf("Nach Logout darf alter Cache nicht mehr geliefert werden, bekam (%+v, %v)", r, err)
	}
}

func TestKimiStatuslineLimitsClearedOnAPIKeySwitchAndLogout(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":25}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":55}}]}`)
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }

	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	store := chat.NewStore(cfg, hooks, core.NewCommandRegistry(), ui)
	store.Start(nil)
	t.Cleanup(store.End)

	usageExt := extensions.NewUsageExtension(cfg, hooks, store)
	testutil.InitPlugin(usageExt.Plugin(), hooks, nil)
	statuslineExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	testutil.InitPlugin(statuslineExt.Plugin(), hooks, nil)

	t.Setenv(EnvAccessToken, "kimi-tok-sl")
	t.Setenv(EnvRefreshToken, "kimi-rt-sl")
	t.Setenv(EnvExpiresAt, "2999999999")

	if err := cfg.Save(map[string]any{
		"provider": "kimi",
		"model":    "kimi-for-coding",
		"providers": map[string]any{
			"kimi": map[string]any{
				"extras": map[string]any{"auth": "oauth"},
			},
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	findLimits := func() string {
		for _, it := range statuslineExt.Items() {
			if it.Title == "limits" {
				return it.Text
			}
		}
		return ""
	}

	// 1. OAuth-Fetch füllt Statusline-Item "limits".
	_ = findLimits()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := findLimits(); got == "⏱ 5h:25%" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := findLimits(); got != "⏱ 5h:25%" {
		t.Fatalf("Erwartetes Statusline-Limit '⏱ 5h:25%%', bekam %q", got)
	}

	// 2. Wechsel auf API-Key-Auth -> Statusline-Item "limits" muss sofort leer sein.
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"kimi": map[string]any{
				"extras": map[string]any{"auth": "api-key"},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if got := findLimits(); got != "" {
		t.Fatalf("Nach Wechsel auf api-key muss Statusline-Limit leer sein, bekam %q", got)
	}

	// 3. Zurück zu OAuth, zweiten Fetch abwarten -> 55%, danach Logout -> sofort leer.
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"kimi": map[string]any{
				"extras": map[string]any{"auth": "oauth"},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	_ = findLimits()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := findLimits(); got == "⏱ 5h:55%" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := findLimits(); got != "⏱ 5h:55%" {
		t.Fatalf("Erwartetes Statusline-Limit '⏱ 5h:55%%', bekam %q", got)
	}

	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	if got := findLimits(); got != "" {
		t.Fatalf("Nach Logout muss Statusline-Limit leer sein, bekam %q", got)
	}
}

func TestKimiUsagesFailureBackoffPreventsRequestStorm(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	adapter := NewAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	_, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok-bo")
	t.Setenv(EnvRefreshToken, "kimi-rt-bo")
	t.Setenv(EnvExpiresAt, "2999999999")

	oauthProv := llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}
	for range 5 {
		_, _ = hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("Bei HTTP 429 darf innerhalb des Backoff-Fensters nur 1 Versuch erfolgen, bekam %d", hits.Load())
	}

	// Nach Ablauf des Backoff-Fensters wird genau ein neuer Versuch erlaubt.
	mu.Lock()
	curNow = curNow.Add(2 * time.Minute)
	mu.Unlock()
	_, _ = hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hits.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() != 2 {
		t.Fatalf("Nach Ablauf des Backoffs muss genau 1 weiterer Versuch erfolgen, bekam %d", hits.Load())
	}
}

func makeKimiTestJWT(t *testing.T, expUnix int64) string {
	t.Helper()
	hdr, err := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"exp": expUnix})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestKimiCheckAuthReadyScenarios(t *testing.T) {
	fakeNow := time.Unix(1_760_000_000, 0)
	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)

	failHTTP := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf auslösen")
			return nil, nil
		}),
	}
	client := llm.NewClient(cfg, hooks, failHTTP)
	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("Kimi-Preset fehlt")
	}

	// 1. Fehlende Credentials -> excluded (api-key).
	missing := client.CheckAuthReady(context.Background(), prov)
	if missing.Status != llm.AuthStatusExcluded || missing.Mode != llm.AuthModeAPIKey || len(missing.AuthContextHash) != 64 {
		t.Fatalf("Fehlende Credentials unerwartet: %+v", missing)
	}

	// 2. API-Key hat Vorrang vor OAuth, wenn kein expliziter OAuth-Modus gesetzt ist.
	const secretOAuth = "kimi-oauth-secret-tok"
	const secretRefresh = "kimi-oauth-secret-rt"
	const secretAPIKey = "sk-kimi-secret-api-key"
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, secretRefresh); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KIMI_API_KEY", secretAPIKey)

	apiWins := client.CheckAuthReady(context.Background(), prov)
	if apiWins.Status != llm.AuthStatusAvailable || apiWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("API-Key-Vorrang vor OAuth unerwartet: %+v", apiWins)
	}
	if strings.Contains(apiWins.AuthContextHash, secretAPIKey) || strings.Contains(apiWins.Reason, secretAPIKey) {
		t.Fatal("API-Key Secret darf nicht in AuthReadiness stehen")
	}

	// Expliziter Authorization-Header hat ebenfalls Vorrang vor OAuth.
	t.Setenv("KIMI_API_KEY", "")
	hdrProv := prov.Clone()
	hdrProv.Headers = map[string]string{"Authorization": "Bearer sk-kimi-hdr-secret"}
	hdrWins := client.CheckAuthReady(context.Background(), hdrProv)
	if hdrWins.Status != llm.AuthStatusAvailable || hdrWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("Authorization-Header-Vorrang vor OAuth unerwartet: %+v", hdrWins)
	}

	// 3. Gültiges OAuth-Access-Token (exp > now + RefreshSkew) -> available (oauth).
	oauthValid := client.CheckAuthReady(context.Background(), prov)
	if oauthValid.Status != llm.AuthStatusAvailable || oauthValid.Mode != llm.AuthModeOAuth || len(oauthValid.AuthContextHash) != 64 {
		t.Fatalf("Gültiges OAuth-Token unerwartet: %+v", oauthValid)
	}
	if strings.Contains(oauthValid.AuthContextHash, secretOAuth) || strings.Contains(oauthValid.AuthContextHash, secretRefresh) {
		t.Fatal("OAuth-Tokens dürfen nicht im AuthContextHash stehen")
	}

	// 4. Abgelaufenes Token + Refresh-Token -> unknown.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredWithRT := client.CheckAuthReady(context.Background(), prov)
	if expiredWithRT.Status != llm.AuthStatusUnknown || expiredWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token + Refresh-Token muss unknown liefern: %+v", expiredWithRT)
	}

	// 5. Unbekannte Ablaufzeit (kein KIMI_OAUTH_EXPIRES_AT und kein JWT-exp) -> unknown.
	_ = cfg.SetEnv(EnvExpiresAt, "")
	_ = os.Unsetenv(EnvExpiresAt)
	unknownExp := client.CheckAuthReady(context.Background(), prov)
	if unknownExp.Status != llm.AuthStatusUnknown || unknownExp.Mode != llm.AuthModeOAuth {
		t.Fatalf("Unbekannte Ablaufzeit muss unknown liefern: %+v", unknownExp)
	}

	// JWT-exp Fallback ohne KIMI_OAUTH_EXPIRES_AT -> available bei gültigem JWT.
	if err := cfg.SetEnv(EnvAccessToken, makeKimiTestJWT(t, fakeNow.Add(1*time.Hour).Unix())); err != nil {
		t.Fatal(err)
	}
	jwtValid := client.CheckAuthReady(context.Background(), prov)
	if jwtValid.Status != llm.AuthStatusAvailable || jwtValid.Mode != llm.AuthModeOAuth {
		t.Fatalf("Gültiger JWT-exp Fallback unerwartet: %+v", jwtValid)
	}

	// 6. Abgelaufenes Token ohne Refresh-Token -> excluded.
	_ = cfg.SetEnv(EnvRefreshToken, "")
	_ = os.Unsetenv(EnvRefreshToken)
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredNoRT := client.CheckAuthReady(context.Background(), prov)
	if expiredNoRT.Status != llm.AuthStatusExcluded || expiredNoRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token ohne Refresh-Token muss excluded liefern: %+v", expiredNoRT)
	}

	// 7. Fehlende Credentials im expliziten OAuth-Modus -> excluded.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = os.Unsetenv(EnvAccessToken)
	explicitOAuth := prov.Clone()
	explicitOAuth.Extras = map[string]any{"auth": authModeOAuth}
	missingCreds := client.CheckAuthReady(context.Background(), explicitOAuth)
	if missingCreds.Status != llm.AuthStatusExcluded || missingCreds.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlende OAuth-Credentials müssen excluded liefern: %+v", missingCreds)
	}

	// 8. Ungültige OAuth-URL -> excluded.
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	for _, badURL := range []string{"https://evil.example/v1", "http://api.kimi.com/coding/v1", ""} {
		badOAuth := explicitOAuth.Clone()
		badOAuth.URL = badURL
		badRes := client.CheckAuthReady(context.Background(), badOAuth)
		if badRes.Status != llm.AuthStatusExcluded || badRes.Mode != llm.AuthModeOAuth {
			t.Fatalf("Ungültige OAuth-URL %q muss excluded liefern: %+v", badURL, badRes)
		}
	}

	// 9. *handled == true wird respektiert.
	hooks.Before("llm.auth_ready", -10, func(c *core.Call) error {
		if h, ok := c.Args[1].(*bool); ok && h != nil {
			*h = true
		}
		if out, ok := c.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = llm.AuthReadiness{Status: llm.AuthStatusExcluded, Mode: llm.AuthModeNone, Reason: "preempted"}
		}
		return nil
	})
	preempted := client.CheckAuthReady(context.Background(), prov)
	if preempted.Status != llm.AuthStatusExcluded || preempted.Reason != "preempted" {
		t.Fatalf("*handled == true wurde nicht respektiert: %+v", preempted)
	}
}

func TestKimiRateLimitEvidenceObservedAtImmutableOnCacheHit(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":22,"resetTime":"2026-12-17T18:00:00Z"}}],"usages":{"limit_month_total":{"used_ratio":0.51,"reset_time":"2027-01-01T00:00:00Z"}}}`)
	}))
	defer srv.Close()

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	curNow := t0

	adapter := NewAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	if err := cfg.SetEnv(EnvAccessToken, "kimi-ev-tok"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "kimi-ev-rt"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, "2999999999"); err != nil {
		t.Fatal(err)
	}

	oauthProv := Preset()
	oauthProv.Extras = map[string]any{"auth": authModeOAuth}
	client := llm.NewClient(cfg, hooks, srv.Client())
	expectedHash := client.CheckAuthReady(context.Background(), oauthProv).AuthContextHash

	// Initialer Abruf stößt Hintergrund-Fetch bei t0 an.
	_, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	if err != nil {
		t.Fatal(err)
	}

	var first *llm.RateLimits
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		if err != nil {
			t.Fatal(err)
		}
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil {
			first = rl
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if first == nil || first.Evidence == nil {
		t.Fatalf("Erster Cache-Treffer muss RateLimitEvidence enthalten: %+v", first)
	}
	ev1 := first.Evidence
	if !ev1.ObservedAt.Equal(t0) || ev1.MaxAgeSeconds != 120 || ev1.Source != "kimi-usages" || ev1.Endpoint != srv.URL || ev1.Model != "kimi-k2" {
		t.Fatalf("Erste RateLimitEvidence unerwartet: %+v", ev1)
	}
	if ev1.AuthContextHash != expectedHash {
		t.Fatalf("Evidence.AuthContextHash (%q) != CheckAuthReady.AuthContextHash (%q)", ev1.AuthContextHash, expectedHash)
	}
	if ev1.RemainingPct == nil || *ev1.RemainingPct < 48.9 || *ev1.RemainingPct > 49.1 {
		t.Fatalf("RemainingPct = %v, erwartet ~49 (51%% von Monat verbraucht)", ev1.RemainingPct)
	}
	wantReset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if !ev1.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, erwartet %v", ev1.ResetAt, wantReset)
	}

	// Zeit um 30s voranschreiten lassen (Cache-Hit innerhalb TTL) -> ObservedAt muss exakt t0 bleiben.
	nowMu.Lock()
	curNow = t0.Add(30 * time.Second)
	nowMu.Unlock()

	r2, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := r2.(*llm.RateLimits)
	if second == nil || second.Evidence == nil || !second.Evidence.ObservedAt.Equal(t0) {
		t.Fatalf("ObservedAt darf bei Cache-Hit (llm.rate_limits) nicht verändert werden: %+v", second)
	}

	// Cache-Hit über llm.complete bei t0 + 45s -> ObservedAt bleibt t0.
	nowMu.Lock()
	curNow = t0.Add(45 * time.Second)
	nowMu.Unlock()

	compRes, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{Provider: PresetName, Model: "kimi-k2"}, nil
	}, llm.Response{Provider: PresetName, Model: "kimi-k2"}, llm.Request{Provider: oauthProv, Model: "kimi-k2"})
	if err != nil {
		t.Fatal(err)
	}
	compResp, ok := compRes.(llm.Response)
	if !ok || compResp.RateLimits == nil || compResp.RateLimits.Evidence == nil || !compResp.RateLimits.Evidence.ObservedAt.Equal(t0) {
		t.Fatalf("ObservedAt darf bei Cache-Hit (llm.complete) nicht verändert werden: %+v", compResp.RateLimits)
	}

	// Auch bei stale-while-revalidate (t0 + 90s) liefert cachedRateLimits exakt ObservedAt == t0.
	nowMu.Lock()
	curNow = t0.Add(90 * time.Second)
	nowMu.Unlock()
	stale := adapter.cachedRateLimits(oauthProv, "kimi-k2", cfg)
	if stale == nil || stale.Evidence == nil || !stale.Evidence.ObservedAt.Equal(t0) {
		t.Fatalf("ObservedAt darf bei Stale-Cache-Hit nicht verändert werden: %+v", stale)
	}
	if hits.Load() != 1 {
		t.Fatalf("Erwartete genau 1 /usages-Fetch, bekam %d", hits.Load())
	}
}
