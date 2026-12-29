package extensions_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/session"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func setupDialogTestEnv(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *chat.Store, *core.UI, *bytes.Buffer) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetHookRegistry(hooks)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	return cfg, hooks, cmds, store, ui, &stdout
}

func TestDialogsProviderAskSecretUseChangeAndNonTTY(t *testing.T) {
	cfg, hooks, cmds, _, ui, stdout := setupDialogTestEnv(t)
	t.Setenv("OPENAI_API_KEY", "")
	t.Cleanup(func() {
		_ = os.Unsetenv("OPENAI_API_KEY")
	})

	modelExt := extensions.NewModelExtension(cfg, hooks, nil, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. Non-TTY-Fallback listet Provider auf
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider Non-TTY Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "ollama") || !strings.Contains(stdout.String(), "openai") {
		t.Fatalf("/provider Non-TTY Liste unerwartet: %q", stdout.String())
	}

	// 2. TTY-Dialog für Provider mit ask-Feld ("ollama" -> ask ["url"], kein API-Key nötig da key="")
	var askActive atomic.Bool
	askActive.Store(true)
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = askActive.Load()
		return nil
	})

	var dialogSteps []string
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		dialogSteps = append(dialogSteps, box.Label)
		switch {
		case box.Label == "Provider":
			c.SetResult("ollama")
		case box.Label == "ollama url":
			c.SetResult("http://localhost:11435/v1")
		default:
			return tui.ErrDialogCancelled
		}
		return nil
	})

	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider ollama Dialog Fehler (%d, %v)", code, err)
	}
	if !slices.Equal(dialogSteps, []string{"Provider", "ollama url"}) {
		t.Fatalf("Dialog-Schritte für ollama = %v", dialogSteps)
	}
	if got, _ := cfg.Get("providers", "ollama", "url"); got != "http://localhost:11435/v1" {
		t.Fatalf("ollama url nicht gespeichert: %v", got)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "ollama" {
		t.Fatalf("Aktiver Provider = %q, erwartet \"ollama\"", prov)
	}

	// 3. TTY-Dialog für Provider ohne gesetzten Key ("openai") -> Secret-Dialog -> speichert in .env
	hooks.Clear("input.run")
	dialogSteps = nil
	var sawSecret bool
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		dialogSteps = append(dialogSteps, box.Label)
		if box.Label == "Provider" {
			c.SetResult("openai")
			return nil
		}
		if box.Secret {
			sawSecret = true
			c.SetResult("sk-first-secret")
			return nil
		}
		return tui.ErrDialogCancelled
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider openai Secret-Dialog Fehler (%d, %v)", code, err)
	}
	if !sawSecret || os.Getenv("OPENAI_API_KEY") != "sk-first-secret" {
		t.Fatalf("Secret-Dialog Ergebnis unerwartet: sawSecret=%v env=%q", sawSecret, os.Getenv("OPENAI_API_KEY"))
	}

	// 4. TTY-Dialog wenn Key bereits existiert -> tui.Choice use/change -> change -> neuer Secret-Dialog
	hooks.Clear("input.run")
	dialogSteps = nil
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		dialogSteps = append(dialogSteps, box.Label)
		if box.Label == "Provider" {
			c.SetResult("openai")
			return nil
		}
		if len(box.Choices) == 2 && box.Choices[0].Value == "use" && box.Choices[1].Value == "change" {
			c.SetResult("change")
			return nil
		}
		if box.Secret {
			c.SetResult("sk-updated-secret")
			return nil
		}
		return tui.ErrDialogCancelled
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider openai use/change Fehler (%d, %v)", code, err)
	}
	if os.Getenv("OPENAI_API_KEY") != "sk-updated-secret" {
		t.Fatalf("Aktualisierter Key in Env = %q, erwartet \"sk-updated-secret\"", os.Getenv("OPENAI_API_KEY"))
	}
	if len(dialogSteps) != 3 {
		t.Fatalf("Erwartete 3 Schritte (Provider, use/change, Secret), bekam %v", dialogSteps)
	}

	// 5. Abbruch (Esc) ändert aktiven Provider nicht
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(_ *core.Call) error {
		return tui.ErrDialogCancelled
	})
	if err := cfg.Save(map[string]any{"provider": "ollama"}, true); err != nil {
		t.Fatal(err)
	}
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider Abbruch sollte 0/nil liefern, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "ollama" {
		t.Fatalf("Provider nach Esc-Abbruch geändert: %q", prov)
	}
}

func TestDialogsModelAsyncLoadingFreeIDAndNonTTY(t *testing.T) {
	releaseModels := make(chan struct{})
	var releaseOnce atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			<-releaseModels
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-4o"},{"id":"o3-mini"}]}`)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer func() {
		if releaseOnce.CompareAndSwap(false, true) {
			close(releaseModels)
		}
		srv.Close()
	}()

	cfg, hooks, cmds, _, ui, stdout := setupDialogTestEnv(t)
	if err := cfg.Save(map[string]any{
		"provider": "mock",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": srv.URL,
				"key": "",
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. TTY-Dialog mit async "Loading models..." -> nach Server-Antwort werden Choices befüllt & Note geleert
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var initialNote string
	var loadedCount int
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		_, initialNote = box.Snapshot()
		if !box.FreeInput {
			t.Error("Model-Dialog muss FreeInput=true für freie Modell-IDs setzen")
		}
		if releaseOnce.CompareAndSwap(false, true) {
			close(releaseModels)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			ch, note := box.Snapshot()
			if note == "" && len(ch) == 2 {
				loadedCount = len(ch)
				c.SetResult("custom/free-model-id")
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return tui.ErrDialogCancelled
	})

	if code, err := cmds.Run(context.Background(), "/model"); err != nil || code != 0 {
		t.Fatalf("/model Dialog Fehler (%d, %v)", code, err)
	}
	if initialNote != "Loading models..." || loadedCount != 2 {
		t.Fatalf("Async Model-Dialog: initialNote=%q loadedCount=%d", initialNote, loadedCount)
	}
	if _, mod := modelExt.ActiveSelection(); mod != "custom/free-model-id" {
		t.Fatalf("Freie Modell-ID nicht gespeichert: %q", mod)
	}

	// 2. Non-TTY-Fallback listet Modelle sortiert auf
	hooks.Clear("input.asking")
	hooks.Clear("input.run")
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/model"); err != nil || code != 0 {
		t.Fatalf("/model Non-TTY Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "gpt-4o") || !strings.Contains(stdout.String(), "o3-mini") {
		t.Fatalf("/model Non-TTY Ausgabe unerwartet: %q", stdout.String())
	}
}

func TestDialogsReasoningTitleCleanupResumeAndTrust(t *testing.T) {
	cfg, hooks, cmds, store, ui, stdout := setupDialogTestEnv(t)
	if err := cfg.Save(map[string]any{
		"provider": "openai",
		"model":    "o3-mini",
	}, true); err != nil {
		t.Fatal(err)
	}

	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	modelExt := extensions.NewModelExtension(cfg, hooks, nil, ui)
	reasonExt := extensions.NewReasoningExtension(cfg, hooks, ui)
	titleExt := session.NewTitleExtension(store, ui)
	cmdsExt := extensions.NewCommandsExtension(cfg, hooks, cmds, nil, store, ag, ui)
	trustExt := extensions.NewTrustExtension(cfg, hooks, cmds, nil, store, ag, ui)
	store.Register(hooks, cmds)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(reasonExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(titleExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(cmdsExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(trustExt.Plugin(), hooks, cmds)

	// --- 1. /reasoning ---
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		if len(box.Choices) == 0 {
			t.Fatalf("/reasoning Dialog erwartet Choices, bekam %#v", box)
		}
		c.SetResult("high")
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/reasoning"); err != nil || code != 0 {
		t.Fatalf("/reasoning Dialog Fehler (%d, %v)", code, err)
	}
	if v, ok := cfg.Get("providers", "openai", "models", "o3-mini", "body", "reasoning_effort"); !ok || v != "high" {
		t.Fatalf("/reasoning nach Dialog = (%v, %v), erwartet \"high\"", v, ok)
	}

	// Non-TTY Fallback für /reasoning
	hooks.Clear("input.asking")
	hooks.Clear("input.run")
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/reasoning"); err != nil || code != 0 {
		t.Fatalf("/reasoning Non-TTY Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "high") {
		t.Fatalf("/reasoning Non-TTY Ausgabe = %q", stdout.String())
	}

	// --- 2. /title ---
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	hooks.Before("input.run", 0, func(c *core.Call) error {
		c.SetResult("Dialog Titel")
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/title"); err != nil || code != 0 {
		t.Fatalf("/title Dialog Fehler (%d, %v)", code, err)
	}
	if store.Title() != "Dialog Titel" {
		t.Fatalf("store.Title() nach Dialog = %q, erwartet \"Dialog Titel\"", store.Title())
	}
	hooks.Clear("input.asking")
	hooks.Clear("input.run")
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/title"); err != nil || code != 0 {
		t.Fatalf("/title Non-TTY Fehler (%d, %v)", code, err)
	}
	if strings.TrimSpace(stdout.String()) != "Dialog Titel" {
		t.Fatalf("/title Non-TTY Ausgabe = %q", stdout.String())
	}

	// --- 3. /cleanup ---
	var gotCleanupDays int
	hooks.After("commands.cleanup", 10, func(c *core.Call) error {
		gotCleanupDays, _ = c.Args[0].(int)
		return nil
	})
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		if box.Text != "7" {
			t.Fatalf("/cleanup Dialog Default-Text = %q, erwartet \"7\"", box.Text)
		}
		c.SetResult("30")
		return nil
	})
	if code, err := cmds.Run(context.Background(), "/cleanup"); err != nil || code != 0 {
		t.Fatalf("/cleanup Dialog Fehler (%d, %v)", code, err)
	}
	if gotCleanupDays != 30 {
		t.Fatalf("cleanup Tage nach Dialog = %d, erwartet 30", gotCleanupDays)
	}

	// --- 4. /resume (via tui.InputExtension chat.choose) ---
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "eins"}); err != nil {
		t.Fatal(err)
	}
	chat1 := store.ID()
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "zwei"}); err != nil {
		t.Fatal(err)
	}
	chat2 := store.ID()

	hooks.Clear("input.asking")
	hooks.Clear("input.run")

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()
	var ttyOut, ttyErr bytes.Buffer
	ttyUI := core.NewUI(pr, &ttyOut, &ttyErr, func() bool { return true })
	ttyUI.IsStdinTTY = func() bool { return true }
	inpExt := tui.NewInputExtension(cfg, hooks, cmds, nil, store, ttyUI)
	inpExt.AskingFunc = func() bool { return true }
	inpExt.Register(hooks, cmds)

	// Esc-Abbruch im /resume-Dialog gibt keine Non-TTY-Tabelle aus
	stdout.Reset()
	go func() {
		_, _ = io.WriteString(pw, "\x1b")
	}()
	if code, err := cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume Esc Fehler (%d, %v)", code, err)
	}
	if strings.Contains(stdout.String(), chat1) || store.ID() != chat2 {
		t.Fatalf("/resume Esc durfte Tabelle nicht ausgeben und Chat nicht wechseln: out=%q id=%q", stdout.String(), store.ID())
	}

	// Filter + Enter im /resume-Dialog wählt chat1 aus
	go func() {
		_, _ = io.WriteString(pw, chat1+"\r")
	}()
	if code, err := cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume Auswahl Fehler (%d, %v)", code, err)
	}
	if store.ID() != chat1 {
		t.Fatalf("Nach /resume Dialog = %q, erwartet %q", store.ID(), chat1)
	}

	// Non-TTY-Fallback für /resume
	inpExt.AskingFunc = func() bool { return false }
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/resume"); err != nil || code != 0 {
		t.Fatalf("/resume Non-TTY Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), chat1) || !strings.Contains(stdout.String(), chat2) {
		t.Fatalf("/resume Non-TTY Liste unerwartet: %q", stdout.String())
	}

	// --- 5. /trust (Dialog + trust.choose) ---
	projDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	var reloaded atomic.Int32
	trustExt.ReloadFunc = func(_ context.Context) error {
		reloaded.Add(1)
		return nil
	}

	hooks.Clear("input.asking")
	hooks.Clear("input.run")
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		if box.Label == "Untrusted project folders" || box.Label == "Trust project folders" {
			c.SetResult("trust")
			return nil
		}
		return tui.ErrDialogCancelled
	})

	// trust.choose via TTY-Dialog (PromptChooseDialog)
	choice, err := trustExt.PromptChooseDialog(context.Background(), []string{projDir})
	if err != nil || choice != "trust" {
		t.Fatalf("PromptChooseDialog = (%q, %v), erwartet (\"trust\", nil)", choice, err)
	}

	// /trust via TTY-Dialog
	if code, err := cmds.Run(context.Background(), "/trust"); err != nil || code != 0 {
		t.Fatalf("/trust Dialog Fehler (%d, %v)", code, err)
	}
	if v, err := core.Trust(projDir); err != nil || v == nil || !*v || reloaded.Load() != 1 {
		t.Fatalf("Trust nach /trust Dialog = (%v, %v, reloaded=%d)", v, err, reloaded.Load())
	}
}

func TestDialogsProviderSecretMaskingAndSelectionUX(t *testing.T) {
	// 1. /provider maskiert literale API-Keys in Labels und tui.Choice-Descriptions (ID 094710df50f3)
	cfg, hooks, cmds, _, ui, _ := setupDialogTestEnv(t)
	const literalSecret = "sk-super-secret-literal-999"
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"litprov": map[string]any{
				"url": "https://example.invalid/v1",
				"key": literalSecret,
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}

	modelExt := extensions.NewModelExtension(cfg, hooks, nil, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var inspectedTexts []string
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		inspectedTexts = append(inspectedTexts, box.Label, box.Note)
		for _, ch := range box.Choices {
			inspectedTexts = append(inspectedTexts, ch.Label, ch.Description)
		}
		if box.Label == "Provider" {
			c.SetResult("litprov")
			return nil
		}
		if len(box.Choices) == 2 && box.Choices[0].Value == "use" {
			c.SetResult("change")
			return nil
		}
		if box.Secret {
			c.SetResult("")
			return nil
		}
		return tui.ErrDialogCancelled
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider literal key Dialog Fehler (%d, %v)", code, err)
	}
	joinedInspected := strings.Join(inspectedTexts, "\n")
	if strings.Contains(joinedInspected, literalSecret) || strings.Contains(joinedInspected, "super-secret") {
		t.Fatalf("Klartext-API-Key darf nicht im Dialog erscheinen:\n%s", joinedInspected)
	}
	if !strings.Contains(joinedInspected, "configured") {
		t.Fatalf("Erwartete Platzhalter 'configured' für literalen Key:\n%s", joinedInspected)
	}

	// 2. /model Fehler-Note bei fehlgeschlagenem Async-Laden weist auf manuelle ID-Eingabe hin (ID 73e483851c7f)
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	defer failSrv.Close()

	if err := cfg.Save(map[string]any{
		"provider": "failprov",
		"providers": map[string]any{
			"failprov": map[string]any{
				"url": failSrv.URL,
				"key": "",
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	failClient := llm.NewClient(cfg, hooks, failSrv.Client())
	failModelExt := extensions.NewModelExtension(cfg, hooks, failClient, ui)
	failCmds := core.NewCommandRegistry()
	testutil.InitPlugin(failModelExt.Plugin(), hooks, failCmds)

	hooks.Clear("input.run")
	var gotFetchErrNote string
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*tui.Box)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, note := box.Snapshot()
			if note != "" && note != "Loading models..." {
				gotFetchErrNote = note
				return tui.ErrDialogCancelled
			}
			time.Sleep(10 * time.Millisecond)
		}
		return tui.ErrDialogCancelled
	})
	if code, err := failCmds.Run(context.Background(), "/model"); err != nil || code != 0 {
		t.Fatalf("/model Fetch-Error Dialog = (%d, %v)", code, err)
	}
	if !strings.Contains(gotFetchErrNote, "Modelle konnten nicht geladen werden") || !strings.Contains(gotFetchErrNote, "manuell eingeben") {
		t.Fatalf("Fehler-Note bei /model unerwartet: %q", gotFetchErrNote)
	}

	// 3. Trust-Dialoge wählen sicher 'skip' vor (ID a9af705e93a2)
	cfgT, hooksT, cmdsT, storeT, uiT, _ := setupDialogTestEnv(t)
	projDir := filepath.Join(t.TempDir(), "untrusted-proj")
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgT.Cwd = projDir

	prT, pwT := io.Pipe()
	defer func() { _ = prT.Close() }()
	defer func() { _ = pwT.Close() }()
	var ttyOutT bytes.Buffer
	ttyUIT := core.NewUI(prT, &ttyOutT, io.Discard, func() bool { return true })
	ttyUIT.IsStdinTTY = func() bool { return true }
	inpT := tui.NewInputExtension(cfgT, hooksT, cmdsT, nil, storeT, ttyUIT)
	inpT.AskingFunc = func() bool { return true }
	inpT.Register(hooksT, cmdsT)

	agT := agent.NewAgent(storeT, nil, nil, hooksT, cmdsT, cfgT)
	trustExt := extensions.NewTrustExtension(cfgT, hooksT, cmdsT, nil, storeT, agT, uiT)
	testutil.InitPlugin(trustExt.Plugin(), hooksT, cmdsT)

	// Ein einzelnes Enter im Startup-Trust-Dialog darf NICHT vertrauen, sondern muss 'skip' wählen
	go func() {
		_, _ = io.WriteString(pwT, "\r")
	}()
	gotStartupChoice, err := trustExt.PromptChooseDialog(context.Background(), []string{projDir})
	if err != nil || gotStartupChoice != "skip" {
		t.Fatalf("Startup Trust-Dialog Enter-Default = (%q, %v), erwartet (\"skip\", nil)", gotStartupChoice, err)
	}
	// Ein einzelnes Enter in /trust darf ebenfalls nichts ändern (skip)
	go func() {
		_, _ = io.WriteString(pwT, "\r")
	}()
	if code, err := cmdsT.Run(context.Background(), "/trust"); err != nil || code != 0 {
		t.Fatalf("/trust Enter-Default = (%d, %v)", code, err)
	}
	if status, err := core.Trust(projDir); err != nil || status != nil {
		t.Fatalf("Nach Enter im /trust-Dialog darf Trust nicht gesetzt sein: (%v, %v)", status, err)
	}

	// 4. /cleanup validiert inline im Dialog ohne ihn bei ungültiger Eingabe zu schließen (ID ac4b90667dab)
	var cleanupDays int
	hooksT.After("commands.cleanup", 10, func(c *core.Call) error {
		cleanupDays, _ = c.Args[0].(int)
		return nil
	})
	cmdsExt := extensions.NewCommandsExtension(cfgT, hooksT, cmdsT, nil, storeT, agT, uiT)
	testutil.InitPlugin(cmdsExt.Plugin(), hooksT, cmdsT)

	ttyOutT.Reset()
	go func() {
		// Chunk 1: löscht "7", tippt "abc" + Enter -> löst Inline-Validierung & Redraw aus
		_, _ = io.WriteString(pwT, "\x7fabc\r")
		// Chunk 2 (erst gelesen nachdem Chunk 1 gezeichnet wurde): löscht "abc", tippt "14" + Enter
		_, _ = io.WriteString(pwT, "\x7f\x7f\x7f14\r")
	}()
	if code, err := cmdsT.Run(context.Background(), "/cleanup"); err != nil || code != 0 {
		t.Fatalf("/cleanup Inline-Validierung = (%d, %v)", code, err)
	}
	if cleanupDays != 14 {
		t.Fatalf("/cleanup nach Korrektur = %d, erwartet 14", cleanupDays)
	}
	if !strings.Contains(ttyOutT.String(), "Ungültige Tagesanzahl") {
		t.Fatalf("/cleanup hätte Inline-Validierungshinweis anzeigen müssen:\n%q", ttyOutT.String())
	}
}
