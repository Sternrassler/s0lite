package extensions

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestWaitCommandReadyAndCancelZero(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr syncBuffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	waitExt := NewWaitExtension(hooks, nil, ag, ui)
	waitExt.Unit = 25 * time.Millisecond
	defer waitExt.Stop()

	triggered := make(chan string, 2)
	waitExt.TriggerFunc = func(_ context.Context, msg string) error {
		triggered <- msg
		return nil
	}
	waitExt.Register(hooks, cmds)

	// /wait 2 mit /wait 0 abbrechen.
	if code, err := cmds.Run(context.Background(), "/wait 2"); err != nil || code != 0 {
		t.Fatalf("/wait 2 Fehler (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/wait 0"); err != nil || code != 0 {
		t.Fatalf("/wait 0 Fehler (%d, %v)", code, err)
	}
	select {
	case m := <-triggered:
		t.Fatalf("Abgebrochener Timer durfte keinen Turn auslösen: %q", m)
	case <-time.After(80 * time.Millisecond):
	}

	// /wait 2 wartet zusätzlich auf agent.ready (1x false, dann true).
	var readyChecks atomic.Int32
	hooks.Before("agent.ready", 0, func(c *core.Call) error {
		if readyChecks.Add(1) < 2 {
			c.SetResult(false)
		} else {
			c.SetResult(true)
		}
		return nil
	})

	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/wait 2"); err != nil || code != 0 {
		t.Fatalf("/wait 2 Fehler (%d, %v)", code, err)
	}

	select {
	case msg := <-triggered:
		if msg != "Waited 2 minutes" {
			t.Fatalf("Trigger-Nachricht = %q, erwartet %q", msg, "Waited 2 minutes")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Warten auf /wait-Turn")
	}
	waitExt.Wait()

	if readyChecks.Load() < 2 {
		t.Fatalf("agent.ready sollte mindestens 2x geprüft worden sein: %d", readyChecks.Load())
	}
	if !strings.Contains(stdout.String(), "Waited 2 minutes") {
		t.Fatalf("UI-Ausgabe = %q, erwartet \"Waited 2 minutes\"", stdout.String())
	}

	// Ungültiges Argument, Überlauf und Unterlauf schlagen fehl.
	if code, err := cmds.Run(context.Background(), "/wait -1"); err == nil || code == 0 {
		t.Fatal("/wait -1 hätte fehlschlagen müssen")
	}
	if code, err := cmds.Run(context.Background(), "/wait 99999999999999999999"); err == nil || code == 0 {
		t.Fatal("/wait mit Überlauf hätte fehlschlagen müssen")
	}
	if code, err := cmds.Run(context.Background(), "/wait 1e-12"); err == nil || code == 0 {
		t.Fatal("/wait mit zu kleiner Dauer hätte fehlschlagen müssen")
	}

	// Fehler aus triggerTurn wird über ui.Fail gemeldet (außer context.Canceled).
	failDone := make(chan struct{})
	waitExt.TriggerFunc = func(_ context.Context, _ string) error {
		defer close(failDone)
		return errors.New("provider ausgefallen")
	}
	stderr.Reset()
	if code, err := cmds.Run(context.Background(), "/wait 1"); err != nil || code != 0 {
		t.Fatalf("/wait 1 Fehler (%d, %v)", code, err)
	}
	select {
	case <-failDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Warten auf fehlgeschlagenen /wait-Turn")
	}
	// Warten bis die Goroutine vollständig abgeschlossen ist (inkl. ui.Fail).
	waitExt.Wait()
	if !strings.Contains(stderr.String(), "provider ausgefallen") {
		t.Fatalf("stderr = %q, erwartet Fehlermeldung aus triggerTurn", stderr.String())
	}
}

func TestWaitUsesKernelHandleAndSupportsCancelTurn(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr syncBuffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)

	turnStarted := make(chan struct{})
	turnCanceled := make(chan struct{})
	var sawBusy atomic.Bool
	hooks.After("kernel.message", 0, func(c *core.Call) error {
		sawBusy.Store(kernel.Busy())
		close(turnStarted)
		<-c.Context.Done()
		close(turnCanceled)
		return c.Context.Err()
	})

	waitExt := NewWaitExtension(hooks, kernel, nil, ui)
	waitExt.Unit = 15 * time.Millisecond
	waitExt.Register(hooks, cmds)
	defer waitExt.Stop()

	if code, err := cmds.Run(context.Background(), "/wait 1"); err != nil || code != 0 {
		t.Fatalf("/wait 1 Fehler (%d, %v)", code, err)
	}

	select {
	case <-turnStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Start des /wait-Turns über Kernel.Handle")
	}
	if !sawBusy.Load() {
		t.Fatal("kernel.Busy() muss während des durch /wait gestarteten Turns true sein")
	}

	kernel.CancelTurn()
	select {
	case <-turnCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Kernel.CancelTurn() konnte den durch /wait gestarteten Turn nicht abbrechen")
	}
	waitExt.Stop()
	if strings.Contains(stderr.String(), "context canceled") {
		t.Fatalf("context.Canceled darf nicht über ui.Fail gemeldet werden: %q", stderr.String())
	}
}
