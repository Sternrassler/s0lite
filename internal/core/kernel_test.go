package core

import (
	"bytes"
	"context"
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
