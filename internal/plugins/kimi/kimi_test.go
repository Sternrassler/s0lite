package kimi

import (
	"bytes"
	"context"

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
	case *tui.Box:
		if b == nil {
			return dialogBoxView{}, fmt.Errorf("nil *tui.Box")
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

func setupKimiTestPlugin(t *testing.T, adapter *kimiAdapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.PluginRegistry) {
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
	return cfg, hooks, cmds, plugins
}

func TestKimiPresetPluginAndConfigOverrides(t *testing.T) {
	p := preset()
	if PluginName != "s0lite/kimi" || PresetName != "kimi" {
		t.Fatalf("Konstanten unerwartet: PluginName=%q PresetName=%q", PluginName, PresetName)
	}
	if p.Name != "kimi" || p.Key != "$KIMI_API_KEY" || !p.HasKey || p.EffectiveAPI() != "chat" || p.URL != DefaultURL {
		t.Fatalf("Preset() unerwartet: %#v", p)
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
			// Steuerzeichen zur Prüfung von termtext.SanitizeTerminalText.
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

	adapter := newAdapter()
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
			return tui.ErrDialogCancelled
		}
		return onInputRun(c)
	})

	var dialogRan atomic.Bool
	onInputRun = func(_ *core.Call) error {
		dialogRan.Store(true)
		return tui.ErrDialogCancelled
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
			return tui.ErrDialogCancelled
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
			return tui.ErrDialogCancelled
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
			return tui.ErrDialogCancelled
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
			return tui.ErrDialogCancelled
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
			return tui.ErrDialogCancelled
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

	adapter := newAdapter()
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
	prodAdapter := newAdapter()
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

	adapter := newAdapter()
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

	adapter := newAdapter()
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
