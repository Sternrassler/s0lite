package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestKernelAll11DispatchHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader("ping\n"), &stdout, &stderr, func() bool { return false })

	expectedHooks := []string{
		"kernel.configure",
		"kernel.run",
		"kernel.session",
		"kernel.start",
		"kernel.answer",
		"kernel.busy",
		"kernel.cancel_turn",
		"kernel.attempt",
		"kernel.answered",
		"kernel.handle",
		"kernel.message",
	}

	triggered := make(map[string]int)
	for _, h := range expectedHooks {
		hookName := h
		hooks.Before(hookName, 1, func(_ *Call) error {
			triggered[hookName]++
			return nil
		})
	}

	k := NewKernel(nil, hooks, cmds, plugins, ui)

	// 1-3, 4, 8, 10, 11 werden über Run -> Configure -> Session -> Start -> Read -> Handle -> Attempt -> Message durchlaufen
	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Kernel.Run = (%d, %v), erwartet (0, nil)", code, err)
	}

	// 5 & 9: Answer mit Wartekanal löst kernel.answer und kernel.answered aus
	ch := make(chan string, 1)
	k.SetAnswerChannel(ch)
	ans, err := k.Answer(context.Background(), "ja", true)
	if err != nil || ans != "ja" {
		t.Fatalf("Answer = (%q, %v), erwartet (\"ja\", nil)", ans, err)
	}
	if got := <-ch; got != "ja" {
		t.Fatalf("Answer-Kanal erhielt %q", got)
	}

	// 6 & 7: Busy und CancelTurn
	if k.Busy() {
		t.Fatal("Kernel sollte nach Abschluss nicht mehr busy sein")
	}
	k.CancelTurn()

	for _, h := range expectedHooks {
		if triggered[h] == 0 {
			t.Errorf("Hook %q wurde nicht ausgelöst", h)
		}
	}
	if !slices.Equal(k.MessagesSnapshot(), []string{"ping"}) {
		t.Fatalf("MessagesSnapshot = %v, erwartet [\"ping\"]", k.MessagesSnapshot())
	}
}

func TestKernelHandleCommandBusyCancelAndAnswerStrict(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	// Befehl /version über Handle -> Attempt
	if err := k.Handle(context.Background(), "/version"); err != nil {
		t.Fatalf("Handle(/version) Fehler: %v", err)
	}
	if !strings.Contains(stdout.String(), Version) {
		t.Fatalf("Version nicht ausgegeben: %q", stdout.String())
	}

	// Strict Answer ohne Wartekanal muss Fehler liefern
	if _, err := k.Answer(context.Background(), "wert", true); err == nil {
		t.Fatal("Answer(strict=true) ohne Wartekanal muss fehlschlagen")
	}
	if got, err := k.Answer(context.Background(), "wert", false); err != nil || got != "wert" {
		t.Fatalf("Answer(strict=false) = (%q, %v), erwartet (\"wert\", nil)", got, err)
	}

	// Busy & CancelTurn während eines laufenden Message-Hooks
	wasBusyDuringTurn := false
	turnCancelled := false
	hooks.Before("kernel.message", 1, func(c *Call) error {
		wasBusyDuringTurn = k.Busy()
		k.CancelTurn()
		select {
		case <-c.Context.Done():
			turnCancelled = true
		default:
		}
		return nil
	})

	if err := k.Handle(context.Background(), "normale nachricht"); err != nil {
		t.Fatalf("Handle Freitext Fehler: %v", err)
	}
	if !wasBusyDuringTurn {
		t.Fatal("Busy() war während Handle nicht true")
	}
	if !turnCancelled {
		t.Fatal("CancelTurn() hat Turn-Context nicht abgebrochen")
	}
	if k.Busy() {
		t.Fatal("Busy() muss nach Handle wieder false sein")
	}
}

func TestKernelAnswerPropagatesAnsweredError(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	wantErr := errors.New("answered hook fehlgeschlagen")
	hooks.Before("kernel.answered", 1, func(_ *Call) error {
		return wantErr
	})

	var afterSawErr error
	hooks.After("kernel.answer", 1, func(c *Call) error {
		afterSawErr = c.Err
		return nil
	})

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	ch := make(chan string, 1)
	k.SetAnswerChannel(ch)

	got, err := k.Answer(context.Background(), "bestaetigt", true)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Answer Fehler = %v, erwartet %v", err, wantErr)
	}
	if !errors.Is(afterSawErr, wantErr) {
		t.Fatalf("kernel.answer After-Hook sah Fehler %v, erwartet %v", afterSawErr, wantErr)
	}
	if got != "bestaetigt" {
		t.Fatalf("Answer Rückgabewert = %q, erwartet \"bestaetigt\"", got)
	}
	if received := <-ch; received != "bestaetigt" {
		t.Fatalf("Kanal erhielt %q, erwartet \"bestaetigt\"", received)
	}
}

func TestKernelUnknownSlashAndUnknownCLICommand(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader("/versoin\n"), &stdout, &stderr, func() bool { return false })

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	// Unbekannter Slash-Befehl in Handle muss ErrCommandNotFound liefern und nicht an Message gehen
	if err := k.Handle(context.Background(), "/versoin"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Handle(/versoin) Fehler = %v, erwartet ErrCommandNotFound", err)
	}
	if len(k.MessagesSnapshot()) != 0 {
		t.Fatalf("unbekannter Slash-Befehl darf nicht an Message weitergereicht werden: %v", k.MessagesSnapshot())
	}

	// Sitzung muss den Fehler auf Stderr anzeigen
	if err := k.Session(context.Background()); err != nil {
		t.Fatalf("Session Fehler: %v", err)
	}
	if !strings.Contains(stderr.String(), ErrCommandNotFound.Error()) {
		t.Fatalf("Session Stderr = %q, erwartet %q", stderr.String(), ErrCommandNotFound.Error())
	}
	if len(k.MessagesSnapshot()) != 0 {
		t.Fatalf("Session darf unbekannten Slash-Befehl nicht als Nachricht speichern: %v", k.MessagesSnapshot())
	}

	// Unbekannter CLI-Befehl bei Run darf keine Sitzung starten und muss Exit-Code != 0 + ErrCommandNotFound liefern
	sessionStarted := false
	hooks.Before("kernel.session", 1, func(_ *Call) error {
		sessionStarted = true
		return nil
	})
	code, err := k.Run(context.Background(), []string{"--versoin"})
	if code == 0 || !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Run(--versoin) = (%d, %v), erwartet (!=0, ErrCommandNotFound)", code, err)
	}
	if sessionStarted {
		t.Fatal("Run(--versoin) darf keine Sitzung starten")
	}
}

func TestKernelPluginInitHooksRunOnFirstDispatch(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	initCount := 0
	var trace []string
	plugins.RegisterBundled(Plugin{
		Name: "acme/startup-hooks",
		InitWith: func(reg *PluginRegistrar) {
			initCount++
			reg.Before("kernel.run", 1, func(_ *Call) error {
				trace = append(trace, "run:before")
				return nil
			})
			reg.After("kernel.run", 1, func(_ *Call) error {
				trace = append(trace, "run:after")
				return nil
			})
			hooks.Wrap("kernel.run", 1, func(_ *Call, next func() error) error {
				trace = append(trace, "run:wrap:enter")
				err := next()
				trace = append(trace, "run:wrap:exit")
				return err
			})
			hooks.Before("kernel.configure", 1, func(_ *Call) error {
				trace = append(trace, "configure:before")
				return nil
			})
			hooks.After("kernel.configure", 1, func(_ *Call) error {
				trace = append(trace, "configure:after")
				return nil
			})
			hooks.Wrap("kernel.configure", 1, func(_ *Call, next func() error) error {
				trace = append(trace, "configure:wrap:enter")
				err := next()
				trace = append(trace, "configure:wrap:exit")
				return err
			})
		},
	})

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	code, err := k.Run(context.Background(), []string{"--version"})
	if err != nil || code != 0 {
		t.Fatalf("Run(--version) = (%d, %v), erwartet (0, nil)", code, err)
	}
	if initCount != 1 {
		t.Fatalf("Plugin.Init Aufrufe = %d, erwartet 1", initCount)
	}
	wantTrace := []string{
		"run:wrap:enter",
		"run:before",
		"configure:wrap:enter",
		"configure:before",
		"configure:after",
		"configure:wrap:exit",
		"run:after",
		"run:wrap:exit",
	}
	if !slices.Equal(trace, wantTrace) {
		t.Fatalf("Hook-Reihenfolge = %v, erwartet %v", trace, wantTrace)
	}
}

func TestKernelPluginInitConfigSavePreservedForCommand(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	initCount := 0
	runHookCalled := false
	configureHookCalled := false

	plugins.RegisterBundled(Plugin{
		Name: "acme/init-config",
		InitWith: func(_ *PluginRegistrar) {
			initCount++
			cfg, err := DefaultConfig()
			if err != nil {
				t.Errorf("DefaultConfig in Plugin.Init fehlgeschlagen: %v", err)
				return
			}
			if err := cfg.Save(map[string]any{
				"init_feature": map[string]any{
					"mode": "aktiv",
				},
			}, false); err != nil {
				t.Errorf("Save in Plugin.Init fehlgeschlagen: %v", err)
			}
			hooks.Before("kernel.run", 1, func(_ *Call) error {
				runHookCalled = true
				return nil
			})
			hooks.Before("kernel.configure", 1, func(_ *Call) error {
				configureHookCalled = true
				return nil
			})
			cmds.Register(Command{
				Name:        "read-init-cfg",
				Description: "Liest In-Memory-Konfiguration aus Plugin.Init",
				Run: func(_ context.Context, _ string) (int, error) {
					activeCfg, err := DefaultConfig()
					if err != nil {
						return 1, err
					}
					val, ok := activeCfg.Get("init_feature", "mode")
					if !ok {
						return 1, errors.New("init_feature.mode fehlt")
					}
					ui.Write(fmt.Sprint(val), WriteOptions{})
					return 0, nil
				},
			})
		},
	})

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	code, err := k.Run(context.Background(), []string{"read-init-cfg"})
	if err != nil || code != 0 {
		t.Fatalf("Run(read-init-cfg) = (%d, %v), erwartet (0, nil)", code, err)
	}
	if initCount != 1 {
		t.Fatalf("Plugin.Init Aufrufe = %d, erwartet 1", initCount)
	}
	if !runHookCalled || !configureHookCalled {
		t.Fatalf("Hooks beim ersten Dispatch nicht ausgelöst: run=%v configure=%v", runHookCalled, configureHookCalled)
	}
	if stdout.String() != "aktiv" {
		t.Fatalf("Command-Ausgabe = %q, erwartet \"aktiv\"", stdout.String())
	}
	if got, ok := k.Config.Get("init_feature", "mode"); !ok || got != "aktiv" {
		t.Fatalf("k.Config.Get(init_feature, mode) = (%v, %v), erwartet (\"aktiv\", true)", got, ok)
	}
}

func TestKernelConfigureReloadsPluginsAndTrustWithoutDuplicateInit(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	proj := filepath.Join(base, "proj")
	diskA := filepath.Join(proj, ".s0lite", "plugins", "acme", "disk-a")
	diskB := filepath.Join(proj, ".s0lite", "plugins", "acme", "disk-b")
	personalProj := Personal(proj)
	for _, dir := range []string{
		filepath.Join(diskA, "prompts"),
		filepath.Join(diskB, "prompts"),
		personalProj,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(diskA, "plugin.json"), []byte(`{"version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(diskA, "prompts", "disk-a-prompt.md"), []byte("prompt-aus-disk-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(diskB, "plugin.json"), []byte(`{"version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(diskB, "prompts", "disk-b-prompt.md"), []byte("prompt-aus-disk-b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(personalProj, "config.json"), []byte(`{"plugins":{"acme/delayed":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetTrust(proj, true); err != nil {
		t.Fatal(err)
	}

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	alwaysInitCount := 0
	delayedInitCount := 0
	afterHookCalls := 0

	plugins.RegisterBundled(Plugin{
		Name: "acme/always",
		InitWith: func(reg *PluginRegistrar) {
			alwaysInitCount++
			reg.After("kernel.configure", 1, func(_ *Call) error {
				afterHookCalls++
				return nil
			})
		},
	})
	plugins.RegisterBundled(Plugin{
		Name: "acme/delayed",
		InitWith: func(_ *PluginRegistrar) {
			delayedInitCount++
		},
	})

	loadedNames := func() []string {
		loaded := plugins.Loaded()
		names := make([]string, 0, len(loaded))
		for _, p := range loaded {
			names = append(names, p.Name)
		}
		return names
	}

	cfg, err := NewConfig(proj, "")
	if err != nil {
		t.Fatal(err)
	}
	k := NewKernel(cfg, hooks, cmds, plugins, ui)

	// 1. Erstes Configure: acme/always, acme/disk-a, acme/disk-b aktiv; acme/delayed deaktiviert.
	if err := k.Configure(nil); err != nil {
		t.Fatalf("erstes Configure fehlgeschlagen: %v", err)
	}
	if alwaysInitCount != 1 || delayedInitCount != 0 || afterHookCalls != 1 {
		t.Fatalf("nach erstem Configure: alwaysInit=%d delayedInit=%d afterHook=%d", alwaysInitCount, delayedInitCount, afterHookCalls)
	}
	if got := loadedNames(); !slices.Equal(got, []string{"acme/always", "acme/disk-a", "acme/disk-b"}) {
		t.Fatalf("Loaded nach erstem Configure = %v", got)
	}
	if got, err := k.Config.Prompt("disk-a-prompt"); err != nil || got != "prompt-aus-disk-a" {
		t.Fatalf("Prompt(disk-a-prompt) = (%q, %v)", got, err)
	}
	if got, err := k.Config.Prompt("disk-b-prompt"); err != nil || got != "prompt-aus-disk-b" {
		t.Fatalf("Prompt(disk-b-prompt) = (%q, %v)", got, err)
	}

	// 2. Zweites Configure nach Änderung von config.plugins: disk-a deaktiviert, delayed aktiviert.
	if err := os.WriteFile(filepath.Join(personalProj, "config.json"), []byte(`{"plugins":{"acme/disk-a":false,"acme/delayed":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := k.Configure(nil); err != nil {
		t.Fatalf("zweites Configure fehlgeschlagen: %v", err)
	}
	if alwaysInitCount != 1 {
		t.Fatalf("acme/always darf nicht erneut initialisiert werden: %d", alwaysInitCount)
	}
	if delayedInitCount != 1 {
		t.Fatalf("neu aktiviertes acme/delayed wurde nicht initialisiert: %d", delayedInitCount)
	}
	if afterHookCalls != 2 {
		t.Fatalf("After-Hook-Aufrufe = %d, erwartet 2 (keine doppelte Registrierung)", afterHookCalls)
	}
	if got := loadedNames(); !slices.Equal(got, []string{"acme/always", "acme/delayed", "acme/disk-b"}) {
		t.Fatalf("Loaded nach zweitem Configure = %v", got)
	}
	if got, err := k.Config.Prompt("disk-a-prompt"); err == nil {
		t.Fatalf("deaktiviertes Plugin disk-a darf keinen Prompt mehr liefern, erhielt %q", got)
	}
	if got, err := k.Config.Prompt("disk-b-prompt"); err != nil || got != "prompt-aus-disk-b" {
		t.Fatalf("Prompt(disk-b-prompt) nach zweitem Configure = (%q, %v)", got, err)
	}

	// 3. Drittes Configure nach Trust-Entzug für das Projekt: disk-b wird entfernt.
	if err := SetTrust(proj, false); err != nil {
		t.Fatal(err)
	}
	if err := k.Configure(nil); err != nil {
		t.Fatalf("drittes Configure fehlgeschlagen: %v", err)
	}
	if alwaysInitCount != 1 || delayedInitCount != 1 || afterHookCalls != 3 {
		t.Fatalf("nach drittem Configure: alwaysInit=%d delayedInit=%d afterHook=%d", alwaysInitCount, delayedInitCount, afterHookCalls)
	}
	if got := loadedNames(); !slices.Equal(got, []string{"acme/always", "acme/delayed"}) {
		t.Fatalf("Loaded nach Trust-Entzug = %v", got)
	}
	if len(k.Config.PluginDirs) != 0 {
		t.Fatalf("Config.PluginDirs nach Trust-Entzug = %v, erwartet leer", k.Config.PluginDirs)
	}
	if got, err := k.Config.Prompt("disk-b-prompt"); err == nil {
		t.Fatalf("unvertrautes Plugin disk-b darf keinen Prompt mehr liefern, erhielt %q", got)
	}
}

func TestKernelDisableBundledPluginDisablesHooksAndCommands(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	var msgHookCalls atomic.Int32
	var cmdCalls atomic.Int32

	plugins.RegisterBundled(Plugin{
		Name: "acme/ext",
		InitWith: func(reg *PluginRegistrar) {
			reg.Before("kernel.message", 1, func(_ *Call) error {
				msgHookCalls.Add(1)
				return nil
			})
			reg.RegisterCommand(Command{
				Name:        "plug-cmd",
				Description: "Plugin-Befehl",
				Aliases:     []string{"pc"},
				Run: func(_ context.Context, _ string) (int, error) {
					cmdCalls.Add(1)
					return 0, nil
				},
			})
		},
	})

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	if err := k.Configure(nil); err != nil {
		t.Fatalf("erstes Configure fehlgeschlagen: %v", err)
	}

	if err := k.Message(context.Background(), "aktiv"); err != nil {
		t.Fatalf("Message fehlgeschlagen: %v", err)
	}
	if msgHookCalls.Load() != 1 {
		t.Fatalf("msgHookCalls = %d, erwartet 1", msgHookCalls.Load())
	}
	if err := k.Handle(context.Background(), "/plug-cmd"); err != nil {
		t.Fatalf("Handle(/plug-cmd) fehlgeschlagen: %v", err)
	}
	if cmdCalls.Load() != 1 {
		t.Fatalf("cmdCalls = %d, erwartet 1", cmdCalls.Load())
	}

	// Plugin persistent deaktivieren und Kernel neu konfigurieren
	if err := k.Config.Save(map[string]any{
		"plugins": map[string]any{
			"acme/ext": false,
		},
	}, true); err != nil {
		t.Fatalf("Save(plugins.acme/ext=false) fehlgeschlagen: %v", err)
	}
	if err := k.Configure(nil); err != nil {
		t.Fatalf("zweites Configure fehlgeschlagen: %v", err)
	}
	if len(plugins.Loaded()) != 0 {
		t.Fatalf("Loaded = %v, erwartet leer nach Deaktivierung", plugins.Loaded())
	}

	if err := k.Message(context.Background(), "deaktiviert"); err != nil {
		t.Fatalf("Message nach Deaktivierung fehlgeschlagen: %v", err)
	}
	if msgHookCalls.Load() != 1 {
		t.Fatalf("deaktivierter kernel.message-Hook wurde weiterhin ausgeführt: %d", msgHookCalls.Load())
	}

	if err := k.Handle(context.Background(), "/plug-cmd"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Handle(/plug-cmd) nach Deaktivierung = %v, erwartet ErrCommandNotFound", err)
	}
	if _, err := k.Commands.Run(context.Background(), "pc"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Commands.Run(pc) nach Deaktivierung = %v, erwartet ErrCommandNotFound", err)
	}
	if cmdCalls.Load() != 1 {
		t.Fatalf("deaktivierter Command wurde weiterhin ausgeführt: %d", cmdCalls.Load())
	}
	for _, c := range k.Commands.ListCommands() {
		if c.Name == "plug-cmd" {
			t.Fatal("deaktivierter Command plug-cmd darf nicht in ListCommands erscheinen")
		}
	}
}

func TestKernelConcurrentRunWaitsForBlockingPluginInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	initStarted := make(chan struct{})
	releaseInit := make(chan struct{})
	var initCount atomic.Int32
	var runHookCount atomic.Int32
	var configureHookCount atomic.Int32
	var delayedCmdCount atomic.Int32

	plugins.RegisterBundled(Plugin{
		Name: "acme/blocking-init",
		InitWith: func(_ *PluginRegistrar) {
			initCount.Add(1)
			close(initStarted)
			<-releaseInit

			if cfg, err := DefaultConfig(); err == nil {
				_ = cfg.Save(map[string]any{"blocking_init": map[string]any{"ready": true}}, false)
			}
			hooks.Before("kernel.run", 1, func(_ *Call) error {
				runHookCount.Add(1)
				return nil
			})
			hooks.After("kernel.configure", 1, func(_ *Call) error {
				configureHookCount.Add(1)
				return nil
			})
			cmds.Register(Command{
				Name:        "delayed-cmd",
				Description: "Erst nach Init verfügbar",
				Run: func(_ context.Context, _ string) (int, error) {
					cfg, err := DefaultConfig()
					if err != nil {
						return 1, err
					}
					if ready, ok := cfg.Get("blocking_init", "ready"); !ok || ready != true {
						return 1, errors.New("blocking_init.ready fehlt")
					}
					delayedCmdCount.Add(1)
					return 0, nil
				},
			})
		},
	})

	k := NewKernel(nil, hooks, cmds, plugins, ui)

	type runResult struct {
		code int
		err  error
	}
	res1Ch := make(chan runResult, 1)
	res2Ch := make(chan runResult, 1)

	go func() {
		code, err := k.Run(context.Background(), []string{"--version"})
		res1Ch <- runResult{code: code, err: err}
	}()

	select {
	case <-initStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Plugin.Init wurde nicht rechtzeitig gestartet")
	}

	go func() {
		code, err := k.Run(context.Background(), []string{"delayed-cmd"})
		res2Ch <- runResult{code: code, err: err}
	}()

	select {
	case r2 := <-res2Ch:
		t.Fatalf("zweiter Run kehrte vor Abschluss von Plugin.Init zurück: (%d, %v)", r2.code, r2.err)
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseInit)

	var r1, r2 runResult
	select {
	case r1 = <-res1Ch:
	case <-time.After(2 * time.Second):
		t.Fatal("erster Run wurde nicht rechtzeitig beendet")
	}
	select {
	case r2 = <-res2Ch:
	case <-time.After(2 * time.Second):
		t.Fatal("zweiter Run wurde nicht rechtzeitig beendet")
	}

	if r1.err != nil || r1.code != 0 {
		t.Fatalf("erster Run = (%d, %v), erwartet (0, nil)", r1.code, r1.err)
	}
	if r2.err != nil || r2.code != 0 {
		t.Fatalf("zweiter Run = (%d, %v), erwartet (0, nil)", r2.code, r2.err)
	}
	if initCount.Load() != 1 {
		t.Fatalf("Plugin.Init Aufrufe = %d, erwartet 1", initCount.Load())
	}
	if delayedCmdCount.Load() != 1 {
		t.Fatalf("delayed-cmd Aufrufe = %d, erwartet 1", delayedCmdCount.Load())
	}
	if runHookCount.Load() != 2 {
		t.Fatalf("kernel.run Hook-Aufrufe = %d, erwartet 2", runHookCount.Load())
	}
	if configureHookCount.Load() != 2 {
		t.Fatalf("kernel.configure Hook-Aufrufe = %d, erwartet 2", configureHookCount.Load())
	}
}

func TestKernelAttemptInteractiveOnlySlashAndAllowsPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	freeTexts := []string{
		"help me refactor X",
		"? wie geht das",
		"v 1.2.3",
		"version bump bitte",
		"h",
		"/tmp/foo.log zeigt Fehler",
		"/tmp zeigt Fehler",
		"/etc ist voll",
		"/tmp",
		"/",
	}
	for _, msg := range freeTexts {
		if err := k.Handle(context.Background(), msg); err != nil {
			t.Fatalf("Handle(%q) unerwarteter Fehler: %v", msg, err)
		}
	}
	if stdout.Len() != 0 {
		t.Fatalf("Freitext darf keine Befehlsausgabe auslösen, erhielt %q", stdout.String())
	}
	if got := k.MessagesSnapshot(); !slices.Equal(got, freeTexts) {
		t.Fatalf("MessagesSnapshot = %#v, erwartet %#v", got, freeTexts)
	}

	// Expliziter Slash-Befehl wird weiterhin ausgeführt
	if err := k.Handle(context.Background(), "/version"); err != nil {
		t.Fatalf("Handle(/version) Fehler: %v", err)
	}
	if !strings.Contains(stdout.String(), Version) {
		t.Fatalf("Ausgabe nach /version = %q, erwartet Version %q", stdout.String(), Version)
	}

	// Unbekannter Slash-Befehl ohne Pfadcharakter meldet ErrCommandNotFound mit Vorschlag und /help-Hinweis
	err := k.Handle(context.Background(), "/versoin")
	if !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Handle(/versoin) Fehler = %v, erwartet ErrCommandNotFound", err)
	}
	if !strings.Contains(err.Error(), `"version"`) {
		t.Fatalf("Fehlermeldung %q sollte Vorschlag \"version\" enthalten", err.Error())
	}
	if !strings.Contains(err.Error(), `"/help"`) || strings.Contains(err.Error(), "--help") {
		t.Fatalf("Fehlermeldung %q sollte \"/help\" ohne \"--help\" nennen", err.Error())
	}
}

func TestKernelSessionCancelTurnDoesNotTerminateSession(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader("abbrechen\nweiter\n"), &stdout, &stderr, func() bool { return false })

	k := NewKernel(nil, hooks, cmds, plugins, ui)

	hooks.Before("kernel.message", 1, func(c *Call) error {
		if len(c.Args) > 0 && c.Args[0] == "abbrechen" {
			k.CancelTurn()
			return c.Context.Err()
		}
		return nil
	})

	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Run nach CancelTurn = (%d, %v), erwartet (0, nil)", code, err)
	}
	if got := k.MessagesSnapshot(); !slices.Equal(got, []string{"weiter"}) {
		t.Fatalf("MessagesSnapshot = %v, erwartet [\"weiter\"]", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("abgebrochener Turn darf keine Fehlermeldung ausgeben: %q", stderr.String())
	}
}

func TestKernelInteractiveSessionPromptAndHelpFormatting(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	cmds.Register(Command{
		Name:        "very-long-command",
		Description: "Langer Beispielbefehl",
		Options: map[string]string{
			"--verbose": "Ausführliche Ausgabe",
			"-q":        "Leise",
		},
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})

	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader("/help\n"), &stdout, &stderr, func() bool { return true })
	k := NewKernel(nil, hooks, cmds, plugins, ui)

	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Run interaktiv = (%d, %v), erwartet (0, nil)", code, err)
	}
	out := stdout.String()
	if !strings.Contains(out, "/help") || !strings.Contains(out, "Strg+D") || !strings.Contains(out, "> ") {
		t.Fatalf("interaktive Sitzung sollte Hinweiszeile und Prompt ausgeben, erhielt:\n%q", out)
	}
	if strings.Contains(out, "\t") {
		t.Fatalf("help-Ausgabe darf keine Tabs zur Ausrichtung verwenden:\n%q", out)
	}
	if !strings.Contains(out, "--verbose") || !strings.Contains(out, "Ausführliche Ausgabe") || !strings.Contains(out, "-q") {
		t.Fatalf("help-Ausgabe muss Command.Options anzeigen, erhielt:\n%q", out)
	}
}

func TestKernelSessionInteractiveCancelFeedbackAndUnexpectedCanceledError(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader("cancel-me\nspurious-cancel\nweiter\n"), &stdout, &stderr, func() bool { return true })

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	hooks.Before("kernel.message", 1, func(c *Call) error {
		if len(c.Args) > 0 {
			switch c.Args[0] {
			case "cancel-me":
				k.CancelTurn()
				return c.Context.Err()
			case "spurious-cancel":
				return context.Canceled
			}
		}
		return nil
	})

	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Run interaktiv = (%d, %v), erwartet (0, nil)", code, err)
	}
	if !strings.Contains(stdout.String(), "Turn abgebrochen") {
		t.Fatalf("interaktive Sitzung sollte nach CancelTurn \"Turn abgebrochen\" ausgeben, erhielt:\n%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), context.Canceled.Error()) {
		t.Fatalf("unerwarteter context.Canceled ohne CancelTurn muss auf Stderr gemeldet werden, erhielt:\n%q", stderr.String())
	}
	if got := k.MessagesSnapshot(); !slices.Equal(got, []string{"weiter"}) {
		t.Fatalf("MessagesSnapshot = %v, erwartet [\"weiter\"]", got)
	}
}

func TestKernelHelpCommandDetailAndUnknown(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	cmds.Register(Command{
		Name:        "status",
		Description: "Zeigt den Status an",
		Aliases:     []string{"st", "s"},
		Options: map[string]string{
			"--short": "Kurze Ausgabe",
			"-v":      "Ausführlich",
		},
		Run: func(_ context.Context, _ string) (int, error) {
			return 0, nil
		},
	})

	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	k := NewKernel(nil, hooks, cmds, plugins, ui)

	// CLI: --help status
	code, err := k.Run(context.Background(), []string{"--help", "status"})
	if err != nil || code != 0 {
		t.Fatalf("Run(--help status) = (%d, %v), erwartet (0, nil)", code, err)
	}
	out := stdout.String()
	for _, want := range []string{"status", "Zeigt den Status an", "Aliase: st, s", "Optionen:", "--short", "Kurze Ausgabe", "-v", "Ausführlich"} {
		if !strings.Contains(out, want) {
			t.Fatalf("Detailhilfe enthält %q nicht:\n%s", want, out)
		}
	}
	if strings.Contains(out, "s0lite-Version") {
		t.Fatalf("Detailhilfe zu status darf nicht die gesamte Befehlsliste ausgeben:\n%s", out)
	}

	// Slash-Aufruf über Alias: /help st
	stdout.Reset()
	if err := k.Handle(context.Background(), "/help st"); err != nil {
		t.Fatalf("Handle(/help st) Fehler: %v", err)
	}
	if !strings.Contains(stdout.String(), "status") || !strings.Contains(stdout.String(), "Aliase: st, s") {
		t.Fatalf("Slash-Detailhilfe für Alias fehlgeschlagen:\n%s", stdout.String())
	}

	// Unbekannter Befehl in help liefert ErrCommandNotFound mit kontextabhängigem Hilfehinweis
	code, err = k.Run(context.Background(), []string{"help", "statuz"})
	if code == 0 || !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Run(help statuz) = (%d, %v), erwartet (!=0, ErrCommandNotFound)", code, err)
	}
	if !strings.Contains(err.Error(), `"status"`) {
		t.Fatalf("Fehlermeldung %q sollte Vorschlag \"status\" enthalten", err.Error())
	}
	if !strings.Contains(err.Error(), `"--help"`) {
		t.Fatalf("CLI-Fehlermeldung %q sollte \"--help\" nennen", err.Error())
	}

	// Unbekannter Befehl in /help über Slash-Kontext nennt "/help" statt "--help"
	err = k.Handle(context.Background(), "/help statuz")
	if !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("Handle(/help statuz) Fehler = %v, erwartet ErrCommandNotFound", err)
	}
	if !strings.Contains(err.Error(), `"status"`) {
		t.Fatalf("Slash-Fehlermeldung %q sollte Vorschlag \"status\" enthalten", err.Error())
	}
	if !strings.Contains(err.Error(), `"/help"`) || strings.Contains(err.Error(), "--help") {
		t.Fatalf("Slash-Fehlermeldung %q sollte \"/help\" ohne \"--help\" nennen", err.Error())
	}
}

func TestKernelConcurrentHandlePreservesBusyAndCancelTurn(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	startedB := make(chan struct{})
	canceledB := make(chan struct{})

	hooks.Before("kernel.message", 1, func(c *Call) error {
		if len(c.Args) == 0 {
			return nil
		}
		switch c.Args[0] {
		case "turnA":
			close(startedA)
			<-releaseA
		case "turnB":
			close(startedB)
			<-c.Context.Done()
			close(canceledB)
			return c.Context.Err()
		}
		return nil
	})

	doneA := make(chan error, 1)
	go func() {
		doneA <- k.Handle(context.Background(), "turnA")
	}()
	<-startedA

	// Während turnA läuft, startet ein weiterer Handle-Aufruf (turnB).
	doneB := make(chan error, 1)
	go func() {
		doneB <- k.Handle(context.Background(), "turnB")
	}()
	<-startedB

	// Auch ein zwischengeschobener Slash-Befehl darf busy nicht auf false setzen.
	if err := k.Handle(context.Background(), "/version"); err != nil {
		t.Fatalf("Handle(/version) während laufender Turns Fehler: %v", err)
	}
	if !k.Busy() {
		t.Fatal("Kernel.Busy() muss true bleiben, solange turnA und turnB laufen")
	}

	// Endet turnA, muss Busy() wegen turnB weiter true bleiben und CancelTurn() turnB abbrechen.
	close(releaseA)
	if err := <-doneA; err != nil {
		t.Fatalf("turnA Fehler: %v", err)
	}
	if !k.Busy() {
		t.Fatal("Kernel.Busy() muss nach Ende von turnA weiterhin true sein, solange turnB läuft")
	}

	k.CancelTurn()
	select {
	case <-canceledB:
	case <-time.After(2 * time.Second):
		t.Fatal("Kernel.CancelTurn() konnte turnB nach Ende von turnA nicht abbrechen")
	}
	if err := <-doneB; !errors.Is(err, context.Canceled) {
		t.Fatalf("turnB Fehler = %v, erwartet context.Canceled", err)
	}
	if k.Busy() {
		t.Fatal("Kernel.Busy() muss nach Abschluss aller Handles false sein")
	}
}

func TestKernelSessionSuppressesPromptWhenInputUIActive(t *testing.T) {
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks := NewHookRegistry()
	cmds := NewCommandRegistry()
	plugins := NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })

	calls := 0
	hooks.After("kernel.start", -1, func(_ *Call) error {
		ui.Marked = true
		ui.SetReadFunc(func(_ context.Context) (string, error) {
			calls++
			if calls == 1 {
				return "/version", nil
			}
			return "", io.EOF
		})
		return nil
	})

	k := NewKernel(nil, hooks, cmds, plugins, ui)
	code, err := k.Run(context.Background(), nil)
	if err != nil || code != 0 {
		t.Fatalf("Run mit aktivem Input-UI = (%d, %v), erwartet (0, nil)", code, err)
	}
	out := stdout.String()
	if strings.Contains(out, "> ") || strings.Contains(out, "Strg+D oder Strg+C") {
		t.Fatalf("Bei aktivem Input-UI darf Kernel.Session weder Banner noch '> '-Prompt schreiben: %q", out)
	}
	if !strings.Contains(out, Version) {
		t.Fatalf("/version-Ausgabe fehlt: %q", out)
	}
}

// Messages gibt eine Kopie der bisher über Message verarbeiteten Eingaben zurück.
func (k *Kernel) MessagesSnapshot() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]string, len(k.messages))
	copy(out, k.messages)
	return out
}
