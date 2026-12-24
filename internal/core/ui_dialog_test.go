package core

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestDialogBoxSnapshotLabelAndConcurrency(t *testing.T) {
	box := NewBox()
	box.Label = "Provider"
	box.Note = "initial"
	box.Choices = []Choice{
		{Value: "a", Label: "A", Current: true},
		{Value: "b", Label: "B"},
	}

	if got := box.DialogLabel(); got != "Provider" {
		t.Fatalf("DialogLabel() = %q, erwartet %q", got, "Provider")
	}
	choices, note := box.Snapshot()
	if note != "initial" || len(choices) != 2 || choices[0].Value != "a" || !choices[0].Current {
		t.Fatalf("Snapshot() unerwartet: choices=%#v note=%q", choices, note)
	}

	// Snapshot liefert eine Kopie; Mutation beeinflusst Box nicht.
	choices[0].Value = "mutated"
	origChoices, _ := box.Snapshot()
	if origChoices[0].Value != "a" {
		t.Fatalf("Snapshot() hat keine defensive Kopie geliefert: %#v", origChoices)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for k := 0; k < 20; k++ {
				box.SetUpdate([]Choice{{Value: "x", Label: "X"}}, "note")
				box.SetText("hello\x1b[31m\tworld")
				_ = box.DialogLabel()
				_, _ = box.Snapshot()
			}
		}(g)
	}
	wg.Wait()

	if txt, ok := box.ConsumePendingText(); !ok || txt != "hello    world" {
		t.Fatalf("ConsumePendingText() = (%q, %v), erwartet (%q, true)", txt, ok, "hello    world")
	}
	if _, ok := box.ConsumePendingText(); ok {
		t.Fatal("zweiter ConsumePendingText()-Aufruf hätte false liefern müssen")
	}
	if ch, n, ok := box.ConsumePendingChoices(); !ok || len(ch) != 1 || ch[0].Value != "x" || n != "note" {
		t.Fatalf("ConsumePendingChoices() unerwartet: (%#v, %q, %v)", ch, n, ok)
	}
	select {
	case <-box.RefreshNotify():
	default:
		t.Fatal("RefreshNotify() hätte nach SetUpdate/SetText signalisiert sein müssen")
	}
}

func TestAskingSuppressedHooksAndUICallbacks(t *testing.T) {
	ui := NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	hooks := NewHookRegistry()

	// Ohne Hook und ohne AskingFunc -> false.
	if Asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() ohne Hook/Callback hätte false sein müssen")
	}

	// Mit AskingFunc auf UI -> true über Hook-Fallback.
	ui.SetAskingFunc(func() bool { return true })
	if !Asking(context.Background(), hooks, ui) {
		t.Fatal("Asking() mit UI.AskingFunc=true hätte true sein müssen")
	}

	// WithAskingSuppressed überstimmt Hooks und UI.AskingFunc.
	suppressed := WithAskingSuppressed(context.Background())
	if !IsAskingSuppressed(suppressed) || IsAskingSuppressed(context.Background()) {
		t.Fatal("IsAskingSuppressed() Zustand unerwartet")
	}
	if Asking(suppressed, hooks, ui) {
		t.Fatal("Asking(WithAskingSuppressed) hätte false sein müssen")
	}

	// Hook hat Vorrang vor UI.AskingFunc.
	hooks.After("input.asking", 0, func(c *Call) error {
		c.Result = false
		return nil
	})
	if Asking(context.Background(), hooks, ui) {
		t.Fatal("input.asking After-Hook hätte Ergebnis auf false setzen müssen")
	}

	// hooks == nil fällt auf UI.AskingFunc zurück.
	if !Asking(context.Background(), nil, ui) {
		t.Fatal("Asking(hooks=nil) mit UI.AskingFunc=true hätte true sein müssen")
	}
	ui.SetAskingFunc(nil)
	if Asking(context.Background(), nil, ui) {
		t.Fatal("Asking(hooks=nil) bei Non-TTY ohne Callback hätte false sein müssen")
	}
}

func TestRunDialogHooksUICallbackAndCancellation(t *testing.T) {
	ui := NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	hooks := NewHookRegistry()
	box := NewDialogBox()
	box.Label = "Confirm"

	// 1. Ohne Hook und ohne RunDialogFunc -> ErrDialogCancelled -> cancelled=true, err=nil.
	res, cancelled, err := RunDialog(context.Background(), hooks, ui, box)
	if err != nil || !cancelled || res != "" {
		t.Fatalf("RunDialog() ohne Handler = (%q, %v, %v), erwartet (\"\", true, nil)", res, cancelled, err)
	}

	// 2. Mit UI.RunDialogFunc als Fallback.
	var seenOrder []string
	ui.SetRunDialogFunc(func(_ context.Context, b *DialogBox) (string, error) {
		seenOrder = append(seenOrder, "ui:"+b.DialogLabel())
		return "from-ui", nil
	})
	res, cancelled, err = RunDialog(context.Background(), hooks, ui, box)
	if err != nil || cancelled || res != "from-ui" {
		t.Fatalf("RunDialog() mit UI-Callback = (%q, %v, %v)", res, cancelled, err)
	}

	// 3. Before-Hook auf input.run überschreibt UI-Callback.
	hooks.Before("input.run", 0, func(c *Call) error {
		b := c.Args[0].(*DialogBox)
		seenOrder = append(seenOrder, "hook:"+b.DialogLabel())
		c.SetResult("from-hook")
		return nil
	})
	res, cancelled, err = RunDialog(context.Background(), hooks, ui, box)
	if err != nil || cancelled || res != "from-hook" {
		t.Fatalf("RunDialog() mit Hook = (%q, %v, %v)", res, cancelled, err)
	}
	if !slices.Equal(seenOrder, []string{"ui:Confirm", "hook:Confirm"}) {
		t.Fatalf("Reihenfolge unerwartet: %v", seenOrder)
	}

	// 4. io.EOF und benutzerdefinierter Fehler werden korrekt abgebildet.
	hooks.Clear("input.run")
	ui.SetRunDialogFunc(func(_ context.Context, _ *DialogBox) (string, error) {
		return "", io.EOF
	})
	_, cancelled, err = RunDialog(context.Background(), hooks, ui, box)
	if err != nil || !cancelled {
		t.Fatalf("io.EOF hätte cancelled=true liefern müssen: (%v, %v)", cancelled, err)
	}

	wantErr := errors.New("boom")
	ui.SetRunDialogFunc(func(_ context.Context, _ *DialogBox) (string, error) {
		return "", wantErr
	})
	_, cancelled, err = RunDialog(context.Background(), hooks, ui, box)
	if !errors.Is(err, wantErr) || cancelled {
		t.Fatalf("Fehler hätte propagiert werden müssen: (%v, %v)", cancelled, err)
	}
}
