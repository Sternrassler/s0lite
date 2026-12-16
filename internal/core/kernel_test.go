package core

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
		Init: func() {
			initCount++
			hooks.Before("kernel.run", 1, func(_ *Call) error {
				trace = append(trace, "run:before")
				return nil
			})
			hooks.After("kernel.run", 1, func(_ *Call) error {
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
