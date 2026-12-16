package extensions

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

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
	var stdout, stderr bytes.Buffer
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

	if readyChecks.Load() < 2 {
		t.Fatalf("agent.ready sollte mindestens 2x geprüft worden sein: %d", readyChecks.Load())
	}
	if !strings.Contains(stdout.String(), "Waited 2 minutes") {
		t.Fatalf("UI-Ausgabe = %q, erwartet \"Waited 2 minutes\"", stdout.String())
	}

	// Ungültiges Argument schlägt fehl.
	if code, err := cmds.Run(context.Background(), "/wait -1"); err == nil || code == 0 {
		t.Fatal("/wait -1 hätte fehlschlagen müssen")
	}
}
