package gemini

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func extractAuthURLFromNote(note string) string {
	for field := range strings.FieldsSeq(note) {
		if strings.HasPrefix(field, "https://") || strings.HasPrefix(field, "http://") {
			return field
		}
	}
	return ""
}

func triggerLoopbackCallback(authURLStr, code string, cbErr *atomic.Value) {
	u, parseErr := url.Parse(authURLStr)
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
	cq.Set("code", code)
	cq.Set("state", u.Query().Get("state"))
	cbURL.RawQuery = cq.Encode()
	resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbURL.String())
	if getErr != nil {
		cbErr.Store(getErr.Error())
		return
	}
	_ = resp.Body.Close()
}

func TestGeminiChooseProviderDialogAllAuthModesSwitchAndSanitize(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var tokenHits atomic.Int32
	var capturedUltraNonce atomic.Value
	var nextIsUltra atomic.Bool

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		n := tokenHits.Add(1)
		if nextIsUltra.Load() {
			nonceVal, _ := capturedUltraNonce.Load().(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.ultra-dialog-" + strconv.Itoa(int(n)),
				"refresh_token": "1//ultra-dialog-rt-" + strconv.Itoa(int(n)),
				"id_token": makeUltraIDToken(t, map[string]any{
					"iss":   "https://accounts.google.com",
					"aud":   "dialog-client",
					"nonce": nonceVal,
					"exp":   fakeNow.Add(1 * time.Hour).Unix(),
				}),
				"expires_in": 3600,
				"token_type": "DPoP",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.std-dialog-" + strconv.Itoa(int(n)),
			"refresh_token": "1//std-dialog-rt-" + strconv.Itoa(int(n)),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	defer tokenSrv.Close()

	adapter := newAdapter()
	// Enthält gezielt Steuersequenzen zur Prüfung von termtext.SanitizeTerminalText.
	adapter.AuthURL = "https://accounts.example/o/oauth2/v2/auth\x1b]0;evil\x07\x1b[31m"
	adapter.TokenURL = tokenSrv.URL + "/token"
	adapter.ClientID = "dialog-client"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, cmds := setupUltraTestPlugin(t, adapter)
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, tokenSrv.Client()), ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. CLI `/provider gemini` startet keinen Dialog und keinen OAuth-Flow.
	if code, err := cmds.Run(context.Background(), "/provider gemini"); err != nil || code != 0 {
		t.Fatalf("/provider gemini Fehler (%d, %v)", code, err)
	}
	if tokenHits.Load() != 0 {
		t.Fatalf("CLI /provider gemini darf keinen Login starten (tokenHits=%d)", tokenHits.Load())
	}
	if prov, _ := modelExt.ActiveSelection(); prov != PresetName {
		t.Fatalf("Provider = %q, erwartet %q", prov, PresetName)
	}

	// 2. choose_provider bei input.asking == false startet ebenfalls keinen Dialog/Login.
	callRes, err := hooks.InvokeContext(context.Background(), core.HookModelChooseProvider, func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || callRes != PresetName || tokenHits.Load() != 0 {
		t.Fatalf("Nicht-interaktives choose_provider darf keinen Login starten: res=%v err=%v hits=%d", callRes, err, tokenHits.Load())
	}

	// 3. WithAskingSuppressed unterdrückt den interaktiven Dialog.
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
	var suppressedDialog atomic.Bool
	onInputRun = func(_ *core.Call) error {
		suppressedDialog.Store(true)
		return core.ErrDialogCancelled
	}
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	res, err := hooks.InvokeContext(suppressedCtx, core.HookModelChooseProvider, func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || res != PresetName || suppressedDialog.Load() {
		t.Fatalf("WithAskingSuppressed hätte Dialog unterdrücken müssen: res=%v err=%v ran=%v", res, err, suppressedDialog.Load())
	}

	// 4. Interaktives /provider -> gemini -> API-Key (kein vorab blockierender generischer API-Key-Dialog!).
	var dialogLabels []string
	var sawAuthChoices bool
	onInputRun = func(c *core.Call) error {
		label, choices, _, secret, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		dialogLabels = append(dialogLabels, label)
		switch {
		case label == "Provider":
			c.SetResult(PresetName)
		case label == "Gemini Auth":
			if len(choices) != 3 ||
				choices[0].Label != "API-Key" ||
				choices[1].Label != "Standard-Google-OAuth" ||
				choices[2].Label != "Google AI Ultra Subscription" {
				t.Errorf("Gemini Auth Choices unerwartet: %#v", choices)
				return core.ErrDialogCancelled
			}
			sawAuthChoices = true
			c.SetResult(authModeAPIKey)
		case secret && strings.HasPrefix(label, "API Key ("):
			c.SetResult("AIza-from-dialog")
		default:
			return core.ErrDialogCancelled
		}
		return nil
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider gemini -> API-Key Fehler (%d, %v)", code, err)
	}
	if !sawAuthChoices {
		t.Fatal("Gemini Auth Dialog wurde nicht angezeigt")
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Gemini Auth", "API Key ($GEMINI_API_KEY)"}) {
		t.Fatalf("Dialog-Reihenfolge unerwartet (generischer API-Key-Dialog darf nicht vorab blockieren): %v", dialogLabels)
	}
	if cfg.Env()["GEMINI_API_KEY"] != "AIza-from-dialog" {
		t.Fatalf("GEMINI_API_KEY nicht gespeichert: %#v", cfg.Env())
	}
	if mode, _ := cfg.Get("providers", PresetName, "extras", "auth"); mode != authModeAPIKey {
		t.Fatalf("Auth-Modus = %v, erwartet %q", mode, authModeAPIKey)
	}
	envPath := filepath.Join(cfg.Closest(), ".env")
	if info, statErr := os.Stat(envPath); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Stat/Mode unerwartet: err=%v info=%v", statErr, info)
	}

	// 5. Bestehender API-Key: use/change -> change aktualisiert $GEMINI_API_KEY.
	dialogLabels = nil
	onInputRun = func(c *core.Call) error {
		label, choices, _, secret, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		dialogLabels = append(dialogLabels, label)
		switch {
		case label == "Provider":
			c.SetResult(PresetName)
		case label == "Gemini Auth":
			c.SetResult(authModeAPIKey)
		case len(choices) == 2 && choices[0].Value == "use" && choices[1].Value == "change":
			c.SetResult("change")
		case secret && strings.HasPrefix(label, "API Key ("):
			c.SetResult("AIza-updated-dialog")
		default:
			return core.ErrDialogCancelled
		}
		return nil
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider gemini -> API-Key change Fehler (%d, %v)", code, err)
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Gemini Auth", "API Key ($GEMINI_API_KEY)", "API Key ($GEMINI_API_KEY)"}) {
		t.Fatalf("Dialog-Reihenfolge bei bestehendem API-Key unerwartet: %v", dialogLabels)
	}
	if cfg.Env()["GEMINI_API_KEY"] != "AIza-updated-dialog" {
		t.Fatalf("Aktualisierter GEMINI_API_KEY unerwartet: %q", cfg.Env()["GEMINI_API_KEY"])
	}

	// 6. Standard-Google-OAuth -> PKCE-Dialog + SanitizeTerminalText + .env (0600) + api="gemini" + extras.dpop=false.
	nextIsUltra.Store(false)
	dialogLabels = nil
	var noteMu sync.Mutex
	var seenNote string
	var cbErr atomic.Value
	onInputRun = func(c *core.Call) error {
		label, _, note, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		dialogLabels = append(dialogLabels, label)
		switch label {
		case "Provider":
			c.SetResult(PresetName)
			return nil
		case "Gemini Auth":
			c.SetResult(authModeOAuth)
			return nil
		case "Google Gemini OAuth Login":
			noteMu.Lock()
			seenNote = note
			noteMu.Unlock()
			if authURLStr := extractAuthURLFromNote(note); authURLStr != "" {
				go triggerLoopbackCallback(authURLStr, "std-auth-code", &cbErr)
			}
			<-c.Context.Done()
			return c.Context.Err()
		default:
			return core.ErrDialogCancelled
		}
	}
	stdCtx, stdCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stdCancel()
	if code, err := cmds.Run(stdCtx, "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider gemini -> Standard-Google-OAuth Fehler (%d, %v)", code, err)
	}
	if v := cbErr.Load(); v != nil {
		t.Fatalf("Standard-OAuth Callback Fehler: %v", v)
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Gemini Auth", "Google Gemini OAuth Login"}) {
		t.Fatalf("Dialog-Reihenfolge bei Standard-OAuth unerwartet (kein API-Key-Prompt erwartet): %v", dialogLabels)
	}
	noteMu.Lock()
	capturedNote := seenNote
	noteMu.Unlock()
	if !strings.Contains(capturedNote, "https://accounts.example/o/oauth2/v2/auth") ||
		strings.Contains(capturedNote, "\x1b") || strings.Contains(capturedNote, "\x07") {
		t.Fatalf("Dialog-Note SanitizeTerminalText fehlgeschlagen: %q", capturedNote)
	}
	if !strings.Contains(stdout.String(), "https://accounts.example/o/oauth2/v2/auth") ||
		strings.Contains(stdout.String(), "\x1b") || strings.Contains(stdout.String(), "\x07") {
		t.Fatalf("UI-Ausgabe SanitizeTerminalText fehlgeschlagen: %q", stdout.String())
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != "ya29.std-dialog-1" || envMap[EnvRefreshToken] != "1//std-dialog-rt-1" || envMap[EnvExpiresAt] == "" {
		t.Fatalf("Standard-OAuth Tokens unerwartet: %#v", envMap)
	}
	if info, statErr := os.Stat(envPath); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte nach OAuth unerwartet: err=%v info=%v", statErr, info)
	}
	if apiVal, _ := cfg.Get("providers", PresetName, "api"); apiVal != PresetName {
		t.Fatalf("providers.gemini.api = %v, erwartet %q", apiVal, PresetName)
	}
	if authVal, _ := cfg.Get("providers", PresetName, "extras", "auth"); authVal != authModeOAuth {
		t.Fatalf("providers.gemini.extras.auth = %v, erwartet %q", authVal, authModeOAuth)
	}
	if dpopVal, _ := cfg.Get("providers", PresetName, "extras", "dpop"); dpopVal != false {
		t.Fatalf("providers.gemini.extras.dpop = %v, erwartet false", dpopVal)
	}

	// 7. Standard-OAuth keep behält Tokens ohne neuen Exchange bei.
	hitsBeforeStdKeep := tokenHits.Load()
	var sawStdKeep atomic.Bool
	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Gemini Auth" {
			if !choices[1].Current {
				t.Errorf("Standard-Google-OAuth muss als Current markiert sein: %#v", choices)
			}
			c.SetResult(authModeOAuth)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" && choices[1].Value == "new" {
			sawStdKeep.Store(true)
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider gemini Standard-OAuth keep Fehler (%d, %v)", code, err)
	}
	if !sawStdKeep.Load() || tokenHits.Load() != hitsBeforeStdKeep {
		t.Fatalf("Standard-OAuth keep hätte Tokens ohne Exchange beibehalten müssen: saw=%v hits=%d->%d", sawStdKeep.Load(), hitsBeforeStdKeep, tokenHits.Load())
	}

	// 8. Google AI Ultra Subscription -> PKCE + DPoP + ID-Token -> ultraStore (0600) + api="google-interactions" + extras.auth="oauth" + extras.dpop=true.
	nextIsUltra.Store(true)
	dialogLabels = nil
	cbErr = atomic.Value{}
	onInputRun = func(c *core.Call) error {
		label, _, note, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		dialogLabels = append(dialogLabels, label)
		switch label {
		case "Provider":
			c.SetResult(PresetName)
			return nil
		case "Gemini Auth":
			c.SetResult(authModeUltra)
			return nil
		case "Google AI Ultra OAuth Login":
			if authURLStr := extractAuthURLFromNote(note); authURLStr != "" {
				u, parseErr := url.Parse(authURLStr)
				if parseErr != nil {
					cbErr.Store(parseErr.Error())
					return core.ErrDialogCancelled
				}
				capturedUltraNonce.Store(u.Query().Get("nonce"))
				go triggerLoopbackCallback(authURLStr, "ultra-auth-code", &cbErr)
			}
			<-c.Context.Done()
			return c.Context.Err()
		default:
			return core.ErrDialogCancelled
		}
	}
	ultraCtx, ultraCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ultraCancel()
	if code, err := cmds.Run(ultraCtx, "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider gemini -> Ultra Fehler (%d, %v)", code, err)
	}
	if v := cbErr.Load(); v != nil {
		t.Fatalf("Ultra Callback Fehler: %v", v)
	}
	if !slices.Equal(dialogLabels, []string{"Provider", "Gemini Auth", "Google AI Ultra OAuth Login"}) {
		t.Fatalf("Dialog-Reihenfolge bei Ultra unerwartet (kein API-Key-Prompt erwartet): %v", dialogLabels)
	}
	ultraStorePath := filepath.Join(os.Getenv("S0LITE_HOME"), "auth", "google-ai-ultra.json")
	if info, statErr := os.Stat(ultraStorePath); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("google-ai-ultra.json Stat/Mode unerwartet: err=%v info=%v", statErr, info)
	}
	ultraToks, ok, _, loadErr := adapter.loadUltraTokens(context.Background(), cfg)
	if loadErr != nil || !ok || ultraToks.AccessToken != "ya29.ultra-dialog-2" || ultraToks.DPoPKey == "" {
		t.Fatalf("Ultra TokenSet unerwartet: ok=%v err=%v toks=%+v", ok, loadErr, ultraToks)
	}
	if apiVal, _ := cfg.Get("providers", PresetName, "api"); apiVal != InteractionsAPI {
		t.Fatalf("providers.gemini.api = %v, erwartet %q", apiVal, InteractionsAPI)
	}
	if authVal, _ := cfg.Get("providers", PresetName, "extras", "auth"); authVal != authModeOAuth {
		t.Fatalf("providers.gemini.extras.auth = %v, erwartet %q", authVal, authModeOAuth)
	}
	if dpopVal, _ := cfg.Get("providers", PresetName, "extras", "dpop"); dpopVal != true {
		t.Fatalf("providers.gemini.extras.dpop = %v, erwartet true", dpopVal)
	}
	// CheckAuthReady auf providers.gemini prüft im Ultra-Modus gegen ultraStore.
	geminiProv, _ := llm.ProviderFromConfig(cfg, PresetName)
	noNetClient := llm.NewClient(cfg, hooks, &http.Client{
		Transport: testutil.RoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf auslösen")
			return nil, nil
		}),
	})
	if ready := noNetClient.CheckAuthReady(context.Background(), geminiProv); ready.Status != llm.AuthStatusAvailable || ready.Mode != llm.AuthModeOAuth {
		t.Fatalf("CheckAuthReady im Ultra-Modus unerwartet: %+v", ready)
	}

	// 9. Bestehender Ultra-Login: keep behält Ultra-Tokens ohne Exchange bei (auch nach Rückwechsel via Ultra keep).
	hitsBeforeUltraKeep := tokenHits.Load()
	var sawUltraKeep atomic.Bool
	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Gemini Auth" {
			if !choices[2].Current {
				t.Errorf("Google AI Ultra Subscription muss als Current markiert sein: %#v", choices)
			}
			c.SetResult(authModeUltra)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" && choices[1].Value == "new" {
			sawUltraKeep.Store(true)
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider gemini Ultra keep Fehler (%d, %v)", code, err)
	}
	if !sawUltraKeep.Load() || tokenHits.Load() != hitsBeforeUltraKeep {
		t.Fatalf("Ultra keep hätte Tokens ohne Exchange beibehalten müssen: saw=%v hits=%d->%d", sawUltraKeep.Load(), hitsBeforeUltraKeep, tokenHits.Load())
	}

	// 10. Rückwechsel von Ultra auf Standard-OAuth (via keep) setzt api="gemini" und extras.dpop=false.
	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Gemini Auth" {
			c.SetResult(authModeOAuth)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Rückwechsel Ultra -> Standard-OAuth Fehler (%d, %v)", code, err)
	}
	if apiVal, _ := cfg.Get("providers", PresetName, "api"); apiVal != PresetName {
		t.Fatalf("Nach Rückwechsel auf Standard-OAuth api = %v, erwartet %q", apiVal, PresetName)
	}
	if dpopVal, _ := cfg.Get("providers", PresetName, "extras", "dpop"); dpopVal != false {
		t.Fatalf("Nach Rückwechsel auf Standard-OAuth dpop = %v, erwartet false", dpopVal)
	}
	if authVal, _ := cfg.Get("providers", PresetName, "extras", "auth"); authVal != authModeOAuth {
		t.Fatalf("Nach Rückwechsel auf Standard-OAuth auth = %v, erwartet %q", authVal, authModeOAuth)
	}

	// 11. Wechsel wieder auf Ultra (keep) und anschließend Rückwechsel auf API-Key (use) setzt api="gemini", extras.auth="api-key", extras.dpop=false.
	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Gemini Auth" {
			c.SetResult(authModeUltra)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Wechsel auf Ultra (keep) Fehler (%d, %v)", code, err)
	}
	if apiVal, _ := cfg.Get("providers", PresetName, "api"); apiVal != InteractionsAPI {
		t.Fatalf("Vor API-Key-Rückwechsel api = %v, erwartet %q", apiVal, InteractionsAPI)
	}

	onInputRun = func(c *core.Call) error {
		label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult(PresetName)
			return nil
		}
		if label == "Gemini Auth" {
			c.SetResult(authModeAPIKey)
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "use" {
			c.SetResult("use")
			return nil
		}
		return core.ErrDialogCancelled
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Rückwechsel Ultra -> API-Key (use) Fehler (%d, %v)", code, err)
	}
	if apiVal, _ := cfg.Get("providers", PresetName, "api"); apiVal != PresetName {
		t.Fatalf("Nach Rückwechsel auf API-Key api = %v, erwartet %q", apiVal, PresetName)
	}
	if authVal, _ := cfg.Get("providers", PresetName, "extras", "auth"); authVal != authModeAPIKey {
		t.Fatalf("Nach Rückwechsel auf API-Key auth = %v, erwartet %q", authVal, authModeAPIKey)
	}
	if dpopVal, _ := cfg.Get("providers", PresetName, "extras", "dpop"); dpopVal != false {
		t.Fatalf("Nach Rückwechsel auf API-Key dpop = %v, erwartet false", dpopVal)
	}
	geminiAfterAPIKey, _ := llm.ProviderFromConfig(cfg, PresetName)
	if ready := noNetClient.CheckAuthReady(context.Background(), geminiAfterAPIKey); ready.Status != llm.AuthStatusAvailable || ready.Mode != llm.AuthModeAPIKey {
		t.Fatalf("CheckAuthReady nach API-Key-Rückwechsel unerwartet: %+v", ready)
	}
}

func TestGeminiChooseProviderDialogEscRacesAndTimeout(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	var tokenHits atomic.Int32
	var capturedUltraNonce atomic.Value
	var nextIsUltra atomic.Bool

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		n := tokenHits.Add(1)
		if nextIsUltra.Load() {
			nonceVal, _ := capturedUltraNonce.Load().(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "ya29.race-ultra-" + strconv.Itoa(int(n)),
				"refresh_token": "1//race-ultra-rt-" + strconv.Itoa(int(n)),
				"id_token": makeUltraIDToken(t, map[string]any{
					"iss":   "https://accounts.google.com",
					"aud":   "dialog-client",
					"nonce": nonceVal,
					"exp":   fakeNow.Add(1 * time.Hour).Unix(),
				}),
				"expires_in": 3600,
				"token_type": "DPoP",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "ya29.race-std-" + strconv.Itoa(int(n)),
			"refresh_token": "1//race-std-rt-" + strconv.Itoa(int(n)),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	defer tokenSrv.Close()

	adapter := newAdapter()
	adapter.AuthURL = "https://accounts.example/o/oauth2/v2/auth"
	adapter.TokenURL = tokenSrv.URL + "/token"
	adapter.ClientID = "dialog-client"
	adapter.HTTPClient = tokenSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, cmds := setupUltraTestPlugin(t, adapter)
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, tokenSrv.Client()), ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// Ausgangszustand: Provider "openai", gemini auf API-Key, bestehende Tokens in .env und ultraStore.
	if err := cfg.SetEnv("GEMINI_API_KEY", "AIza-keep-me"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvAccessToken, "ya29.existing-std"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "1//existing-std-rt"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	key, err := auth.GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	marshaledKey, err := auth.MarshalDPoPKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ultraStore(cfg).Save(context.Background(), UltraPresetName, auth.TokenSet{
		AccessToken:  "ya29.existing-ultra",
		RefreshToken: "1//existing-ultra-rt",
		TokenType:    "DPoP",
		ExpiresAt:    fakeNow.Add(time.Hour),
		DPoPKey:      marshaledKey,
	}); err != nil {
		t.Fatal(err)
	}
	if err := saveGeminiProviderMode(cfg, PresetName, PresetName, authModeAPIKey, false); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}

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

	assertStateUnchanged := func(t *testing.T, stage string) {
		t.Helper()
		if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
			t.Fatalf("[%s] Provider gewechselt auf %q, erwartet openai", stage, prov)
		}
		if apiVal, _ := cfg.Get("providers", PresetName, "api"); apiVal != PresetName {
			t.Fatalf("[%s] api verändert auf %v, erwartet %q", stage, apiVal, PresetName)
		}
		if authVal, _ := cfg.Get("providers", PresetName, "extras", "auth"); authVal != authModeAPIKey {
			t.Fatalf("[%s] extras.auth verändert auf %v, erwartet %q", stage, authVal, authModeAPIKey)
		}
		if dpopVal, _ := cfg.Get("providers", PresetName, "extras", "dpop"); dpopVal != false {
			t.Fatalf("[%s] extras.dpop verändert auf %v, erwartet false", stage, dpopVal)
		}
		if envMap := cfg.Env(); envMap[EnvAccessToken] != "ya29.existing-std" || envMap[EnvRefreshToken] != "1//existing-std-rt" {
			t.Fatalf("[%s] .env Tokens überschrieben: %#v", stage, envMap)
		}
		if uTok, ok, _, uErr := adapter.loadUltraTokens(context.Background(), cfg); uErr != nil || !ok || uTok.AccessToken != "ya29.existing-ultra" {
			t.Fatalf("[%s] Ultra Tokens überschrieben: ok=%v err=%v tok=%+v", stage, ok, uErr, uTok)
		}
	}

	// 1. Esc in allen einfachen Stufen: auth-mode, api-key-use-change, std-keep-new, ultra-keep-new, std-loopback, ultra-loopback.
	for _, cancelAt := range []string{"auth-mode", "api-key", "std-keep-new", "ultra-keep-new", "std-loopback", "ultra-loopback"} {
		onInputRun = func(c *core.Call) error {
			label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
			if !ok {
				return core.ErrDialogCancelled
			}
			if label == "Provider" {
				c.SetResult(PresetName)
				return nil
			}
			if label == "Gemini Auth" {
				switch cancelAt {
				case "auth-mode":
					return core.ErrDialogCancelled
				case "api-key":
					c.SetResult(authModeAPIKey)
					return nil
				case "std-keep-new", "std-loopback":
					c.SetResult(authModeOAuth)
					return nil
				case "ultra-keep-new", "ultra-loopback":
					c.SetResult(authModeUltra)
					return nil
				}
			}
			if len(choices) == 2 && choices[0].Value == "keep" && (cancelAt == "std-loopback" || cancelAt == "ultra-loopback") {
				c.SetResult("new")
				return nil
			}
			return core.ErrDialogCancelled
		}
		if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
			t.Fatalf("Esc bei %s hätte (0, nil) liefern müssen, bekam (%d, %v)", cancelAt, code, err)
		}
		assertStateUnchanged(t, cancelAt)
	}

	// 2. Callback-Exchange-Race für Standard-OAuth UND Google AI Ultra:
	// Selbst wenn Callback + Token-Exchange vor Esc abschließen, bleiben Provider, Modus und Tokens unverändert.
	for _, tc := range []struct {
		name    string
		mode    string
		isUltra bool
	}{
		{"std-race", authModeOAuth, false},
		{"ultra-race", authModeUltra, true},
	} {
		nextIsUltra.Store(tc.isUltra)
		var raceCBErr atomic.Value
		onInputRun = func(c *core.Call) error {
			label, choices, note, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
			if !ok {
				return core.ErrDialogCancelled
			}
			if label == "Provider" {
				c.SetResult(PresetName)
				return nil
			}
			if label == "Gemini Auth" {
				c.SetResult(tc.mode)
				return nil
			}
			if len(choices) == 2 && choices[0].Value == "keep" {
				c.SetResult("new")
				return nil
			}
			if authURLStr := extractAuthURLFromNote(note); authURLStr != "" {
				if tc.isUltra {
					if u, err := url.Parse(authURLStr); err == nil {
						capturedUltraNonce.Store(u.Query().Get("nonce"))
					}
				}
				triggerLoopbackCallback(authURLStr, "race-code", &raceCBErr)
				<-c.Context.Done()
			}
			return core.ErrDialogCancelled
		}
		raceCtx, raceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		code, runErr := cmds.Run(raceCtx, "/provider")
		raceCancel()
		if runErr != nil || code != 0 {
			t.Fatalf("[%s] Esc-Race hätte (0, nil) liefern müssen, bekam (%d, %v)", tc.name, code, runErr)
		}
		if v := raceCBErr.Load(); v != nil {
			t.Fatalf("[%s] Callback Fehler: %v", tc.name, v)
		}
		assertStateUnchanged(t, tc.name)
	}

	// 3. Login-Timeout für Standard-OAuth und Ultra liefert verständliche deutsche Fehlermeldung.
	adapter.loginTimeout = 25 * time.Millisecond
	defer func() { adapter.loginTimeout = 0 }()
	for _, tc := range []struct {
		name string
		mode string
	}{
		{"std-timeout", authModeOAuth},
		{"ultra-timeout", authModeUltra},
	} {
		onInputRun = func(c *core.Call) error {
			label, choices, _, _, ok := testutil.ExtractDialogInfo(t, c.Args[0])
			if !ok {
				return core.ErrDialogCancelled
			}
			if label == "Provider" {
				c.SetResult(PresetName)
				return nil
			}
			if label == "Gemini Auth" {
				c.SetResult(tc.mode)
				return nil
			}
			if len(choices) == 2 && choices[0].Value == "keep" {
				c.SetResult("new")
				return nil
			}
			<-c.Context.Done()
			return c.Context.Err()
		}
		tCtx, tCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, timeoutErr := hooks.InvokeContext(tCtx, core.HookModelChooseProvider, func(_ context.Context, _ *core.Call) (any, error) {
			return PresetName, nil
		}, llm.ListProviders(cfg), cfg, hooks, ui)
		tCancel()
		if timeoutErr == nil || !strings.Contains(timeoutErr.Error(), "Zeitüberschreitung beim Warten auf die Browser-Anmeldung") {
			t.Fatalf("[%s] Login-Timeout Fehlermeldung unerwartet: %v", tc.name, timeoutErr)
		}
	}
}
