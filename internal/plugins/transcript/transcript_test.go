package transcript

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuf) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func setupTranscriptTest(t *testing.T, isTTY bool) (*core.HookRegistry, *core.CommandRegistry, *chat.Store, *agent.Agent, *tui.InputExtension, *core.UI, *syncBuf) {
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
	var out, errOut syncBuf
	ui := core.NewUI(strings.NewReader(""), &out, &errOut, func() bool { return isTTY })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	ag.Register(hooks, cmds)
	inp := tui.NewInputExtension(cfg, hooks, cmds, nil, store, ui)
	inp.RegisterHooks(hooks)
	return hooks, cmds, store, ag, inp, ui, &out
}

func TestTranscriptStampsKeepAndRestartPreservingExistingTime(t *testing.T) {
	hooks, cmds, store, ag, inp, ui, _ := setupTranscriptTest(t, false)
	tr := NewExtension(nil, hooks, store, inp, ui)
	fixed := time.Date(2026, 5, 10, 14, 30, 45, 0, time.Local)
	tr.Now = func() time.Time { return fixed }
	testutil.InitPlugin(tr.Plugin(), hooks, cmds)

	if err := ag.Keep(context.Background(),
		llm.Message{Role: "user", Content: "hallo"},
		llm.Message{Role: "assistant", Content: "hi", Extras: map[string]any{TimeExtraKey: "2020-01-01 00:00:00"}},
	); err != nil {
		t.Fatalf("Keep Fehler: %v", err)
	}

	msgs := store.Messages()
	if len(msgs) != 2 {
		t.Fatalf("Nachrichtenanzahl = %d, erwartet 2", len(msgs))
	}
	if got, _ := msgs[0].Extras[TimeExtraKey].(string); got != "2026-05-10 14:30:45" {
		t.Fatalf("Keep Zeitstempel = %q, erwartet 2026-05-10 14:30:45", got)
	}
	if got, _ := msgs[1].Extras[TimeExtraKey].(string); got != "2020-01-01 00:00:00" {
		t.Fatalf("Vorhandener Zeitstempel überschrieben: %q", got)
	}

	// Restart stempelt fehlende Zeitstempel ebenfalls.
	if err := ag.Restart(context.Background(), []llm.Message{
		{Role: "user", Content: "nach restart"},
	}); err != nil {
		t.Fatalf("Restart Fehler: %v", err)
	}
	restarted := store.Messages()
	if got, _ := restarted[0].Extras[TimeExtraKey].(string); got != "2026-05-10 14:30:45" {
		t.Fatalf("Restart Zeitstempel = %q, erwartet 2026-05-10 14:30:45", got)
	}
}

func TestTranscriptTextFormatsAllRolesAndEscapesControlChars(t *testing.T) {
	hooks, cmds, store, ag, inp, ui, out := setupTranscriptTest(t, false)
	tr := NewExtension(nil, hooks, store, inp, ui)
	tr.Now = func() time.Time { return time.Date(2026, 5, 10, 9, 5, 0, 0, time.Local) }
	testutil.InitPlugin(tr.Plugin(), hooks, cmds)

	if err := ag.Keep(context.Background(),
		llm.Message{Role: "system", Content: "GEHEIMER_SYSTEM_PROMPT"},
		llm.Message{Role: "user", Content: "User\x1b[31mInjection\x07"},
		llm.Message{
			Role:    "assistant",
			Content: "Ich rufe ein Tool auf.",
			Extras:  map[string]any{ReasoningExtraKey: "Überlegung\x1b]0;evil\x07"},
			ToolCalls: []llm.ToolCall{{
				ID:       "call_1",
				Type:     "function",
				Function: llm.ToolCallFunction{Name: "terminal", Arguments: `{"command":"echo hi\u001b[2J","session":1}`},
			}},
		},
		llm.Message{
			Role:       "tool",
			ToolCallID: "call_1",
			Name:       "terminal",
			Content:    "Ausgabe\x03Ende",
		},
	); err != nil {
		t.Fatal(err)
	}

	txt := tr.Text()
	if strings.Contains(txt, "GEHEIMER_SYSTEM_PROMPT") {
		t.Fatalf("System-Nachricht darf nicht in Text() erscheinen:\n%s", txt)
	}
	for _, want := range []string{
		"User  2026-05-10 09:05:00",
		`User\x1b[31mInjection^G`,
		"Thinking  2026-05-10 09:05:00",
		`Überlegung\x1b]0;evil^G`,
		"Assistant  2026-05-10 09:05:00",
		"Ich rufe ein Tool auf.",
		"Tool call: terminal  2026-05-10 09:05:00",
		`command: echo hi\x1b[2J`,
		"session: 1",
		"Tool result (terminal)  2026-05-10 09:05:00",
		"Ausgabe^CEnde",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("Text() fehlt %q:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "\x1b[31m") || strings.Contains(txt, "\x1b]0;") || strings.Contains(txt, "\x1b[2J") {
		t.Fatalf("Rohe Terminal-Steuersequenzen in Text() gefunden:\n%q", txt)
	}

	// Remote-Session gibt Text() direkt aus.
	out.Reset()
	remoteCtx := core.WithRemoteSession(context.Background())
	if code, err := cmds.Run(remoteCtx, "/transcript"); err != nil || code != 0 {
		t.Fatalf("Remote /transcript Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(out.String(), "Assistant  2026-05-10 09:05:00") {
		t.Fatalf("Remote /transcript Ausgabe unerwartet: %q", out.String())
	}
}

func TestTranscriptInteractiveViewerLiveKeepBufferedOutputResizeAndRedraw(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	var out, errOut syncBuf
	ui := core.NewUI(pr, &out, &errOut, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, ui)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	ag.Register(hooks, cmds)
	inp := tui.NewInputExtension(cfg, hooks, cmds, nil, store, ui)
	inp.RegisterHooks(hooks)

	tr := NewExtension(cfg, hooks, store, inp, ui)
	tr.Now = func() time.Time { return time.Date(2026, 5, 10, 12, 0, 0, 0, time.Local) }
	testutil.InitPlugin(tr.Plugin(), hooks, cmds)

	if err := ag.Keep(context.Background(), llm.Message{Role: "user", Content: "Erste Nachricht"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendScrollback("out", "SCROLLBACK_MARKER\n"); err != nil {
		t.Fatal(err)
	}

	viewerDone := make(chan error, 1)
	go func() {
		_, runErr := cmds.Run(context.Background(), "/transcript")
		viewerDone <- runErr
	}()

	// Warten bis Viewer-Dialog aktiv ist.
	deadline := time.Now().Add(2 * time.Second)
	for inp.ActiveBox() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	box := inp.ActiveBox()
	if box == nil {
		t.Fatal("Interaktiver Viewer-Dialog wurde nicht geöffnet")
	}
	if !box.KeysOnly || !box.AnyKey || box.Label != "Press any key to exit" {
		t.Fatalf("Viewer-Box falsch konfiguriert: KeysOnly=%v AnyKey=%v Label=%q", box.KeysOnly, box.AnyKey, box.Label)
	}

	// Zweiter /transcript-Aufruf während offener Ansicht informiert freundlich und kehrt mit 0 zurück.
	prevLen := len(out.String())
	if code, err := cmds.Run(context.Background(), "/transcript"); err != nil || code != 0 {
		t.Fatalf("Zweiter /transcript-Aufruf Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(out.String()[prevLen:], "bereits geöffnet") {
		t.Fatalf("Zweiter /transcript-Aufruf war stumm: %q", out.String()[prevLen:])
	}

	// Während Viewer offen ist: agent.keep fließt live nach, agent.stream/say werden gepuffert.
	if err := ag.Keep(context.Background(), llm.Message{Role: "assistant", Content: "Live-Update-Nachricht"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Live-Update-Nachricht") {
		t.Fatalf("Live-Keep-Nachricht erschien nicht im Viewer: %q", out.String())
	}

	_, _ = hooks.Invoke("agent.stream", nil, "GEPUFFERTER_STREAM")
	if strings.Contains(out.String(), "GEPUFFERTER_STREAM") {
		t.Fatalf("Gepufferter Stream-Output durfte nicht direkt in den Viewer geschrieben werden")
	}
	if buffered := bufferedOutput(tr); len(buffered) != 1 || buffered[0] != "GEPUFFERTER_STREAM" {
		t.Fatalf("BufferedOutput unerwartet: %#v", buffered)
	}

	// Resize zeichnet Transcript neu (nicht Store.Scrollback).
	out.Reset()
	inp.HandleResize(100, 30, 3)
	resizeOut := out.String()
	if !strings.Contains(resizeOut, "Live-Update-Nachricht") || strings.Contains(resizeOut, "SCROLLBACK_MARKER") {
		t.Fatalf("Resize-Redraw unerwartet: %q", resizeOut)
	}

	// Beliebige Taste ('q') beendet den Viewer und löst Store.Redraw() aus.
	out.Reset()
	_, _ = io.WriteString(pw, "q")
	select {
	case runErr := <-viewerDone:
		if runErr != nil {
			t.Fatalf("Viewer Fehler: %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout beim Beenden des Viewers per Taste")
	}

	exitOut := out.String()
	if !strings.Contains(exitOut, "SCROLLBACK_MARKER") {
		t.Fatalf("Store.Redraw() beim Verlassen fehlgeschlagen: %q", exitOut)
	}
}

func bufferedOutput(e *Extension) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.bufferedOutput...)
}
