package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type steerTestHarness struct {
	cfg      *core.Config
	hooks    *core.HookRegistry
	cmds     *core.CommandRegistry
	ui       *core.UI
	stdout   *bytes.Buffer
	stderr   *bytes.Buffer
	kernel   *core.Kernel
	store    *chat.Store
	toolsReg *tools.Registry
	client   *llm.Client
	ag       *agent.Agent
	inp      *tui.InputExtension
	progress *tui.ProgressExtension
	steer    *SteerExtension
}

func setupSteerTestHarness(t *testing.T, apiFn llm.APIFunc) *steerTestHarness {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"provider": "openai",
		"model":    "gpt-test",
	}, false); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	ui.IsStdinTTY = func() bool { return true }
	ui.Hooks = hooks

	kernel := core.NewKernel(cfg, hooks, cmds, plugins, ui)
	store := chat.NewStore(cfg, hooks, cmds, ui)
	store.Register(hooks, cmds)
	toolsReg := tools.NewRegistry(hooks)
	client := llm.NewClient(cfg, hooks, nil)
	if apiFn != nil {
		client.APIs = map[string]llm.APIFunc{"chat": apiFn}
	}
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	inp := tui.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	inp.RegisterHooks(hooks)

	prog := tui.NewProgressExtension(cfg, hooks, store, client, inp, ui)
	testutil.InitPlugin(prog.Plugin(), hooks, cmds)

	steer := NewSteerExtension(cfg, hooks, cmds, kernel, store, ag, inp, nil, ui)
	steer.Plugins = nil
	steer.Register(hooks, cmds)

	t.Cleanup(func() {
		steer.Stop()
		store.End()
	})

	return &steerTestHarness{
		cfg:      cfg,
		hooks:    hooks,
		cmds:     cmds,
		ui:       ui,
		stdout:   &stdout,
		stderr:   &stderr,
		kernel:   kernel,
		store:    store,
		toolsReg: toolsReg,
		client:   client,
		ag:       ag,
		inp:      inp,
		progress: prog,
		steer:    steer,
	}
}

func TestSteerWaitingQueueInjectsAfterToolsWithoutTearingPairs(t *testing.T) {
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	var round atomic.Int32
	var secondRoundMsgs []llm.Message
	var msgMu sync.Mutex

	h := setupSteerTestHarness(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		r := round.Add(1)
		if r == 1 {
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "tc_1", Type: "function", Function: llm.ToolCallFunction{Name: "work", Arguments: `{}`}},
						{ID: "tc_2", Type: "function", Function: llm.ToolCallFunction{Name: "work", Arguments: `{}`}},
					},
				},
			}, nil
		}
		msgMu.Lock()
		secondRoundMsgs = llm.CloneMessages(req.Messages)
		msgMu.Unlock()
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "gesteuert fertig"},
		}, nil
	})

	var startedOnce sync.Once
	h.toolsReg.Register(tools.Tool{
		Name: "work",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			startedOnce.Do(func() { close(toolStarted) })
			<-releaseTool
			return tools.Result{Text: "tool-ok", OK: func() *bool { b := true; return &b }()}, nil
		},
	})

	turnErrCh := make(chan error, 1)
	go func() {
		turnErrCh <- h.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
			return h.ag.Turn(ctx, "startaufgabe")
		})
	}()

	select {
	case <-toolStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Tool-Call startete nicht rechtzeitig")
	}

	// Enter auf Session-tui.Box mit normaler Nachricht legt in waiting ab (kein Turn-Abbruch).
	box := tui.NewBox()
	box.Session = true
	box.Text = "bitte auch tests pruefen"
	done, _, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || done {
		t.Fatalf("Enter während Turn = (done=%v, err=%v), erwartet (false, nil)", done, err)
	}
	if box.Text != "" {
		t.Fatalf("tui.Box-Text wurde nach waiting-Einreihung nicht geleert: %q", box.Text)
	}
	if got := h.steer.Waiting(); !slices.Equal(got, []string{"bitte auch tests pruefen"}) {
		t.Fatalf("Waiting = %v, erwartet [bitte auch tests pruefen]", got)
	}

	// Slash-Command auf Session-tui.Box wird trotz laufendem Turn NICHT in waiting abgefangen.
	slashBox := tui.NewBox()
	slashBox.Session = true
	slashBox.Text = "/pause"
	done, res, err := h.inp.ProcessKey(context.Background(), slashBox, tui.KeyEvent{Name: "enter"}, 80)
	if err != nil || !done || res != "/pause" {
		t.Fatalf("Enter für /pause während Turn = (done=%v, res=%q, err=%v), erwartet (true, /pause, nil)", done, res, err)
	}

	// Tool freigeben -> waiting wird nach beiden Tool-Results über prompts/steer.md injiziert.
	close(releaseTool)
	select {
	case turnErr := <-turnErrCh:
		if turnErr != nil {
			t.Fatalf("Turn Fehler: %v", turnErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Turn beendete nicht rechtzeitig")
	}

	msgMu.Lock()
	msgs := secondRoundMsgs
	msgMu.Unlock()

	// Prüfe Reihenfolge: assistant(tool_calls) -> tool(tc_1) -> tool(tc_2) -> user(steer.md)
	assistIdx := -1
	for i, m := range msgs {
		if m.Role == "assistant" && len(m.ToolCalls) == 2 {
			assistIdx = i
			break
		}
	}
	if assistIdx < 0 || assistIdx+3 >= len(msgs) {
		t.Fatalf("unerwartete Nachrichtenstruktur in Runde 2: %#v", msgs)
	}
	if msgs[assistIdx+1].Role != "tool" || msgs[assistIdx+1].ToolCallID != "tc_1" {
		t.Fatalf("Tool-Result 1 zerrissen: %#v", msgs[assistIdx+1])
	}
	if msgs[assistIdx+2].Role != "tool" || msgs[assistIdx+2].ToolCallID != "tc_2" {
		t.Fatalf("Tool-Result 2 zerrissen: %#v", msgs[assistIdx+2])
	}
	steerMsg := msgs[assistIdx+3]
	if steerMsg.Role != "user" {
		t.Fatalf("Steering-Nachricht Rolle = %q, erwartet user", steerMsg.Role)
	}
	if !strings.Contains(steerMsg.Text(), "bitte auch tests pruefen") || !strings.Contains(steerMsg.Text(), "user sent this while you work") {
		t.Fatalf("Steering-Nachricht nicht über prompts/steer.md formatiert: %q", steerMsg.Text())
	}

	// Scrollback und UI-Echo enthalten die eingereichte Steering-Nachricht.
	foundScrollback := false
	for _, ev := range h.store.Scrollback() {
		if ev.Kind == "in" && ev.Text == "bitte auch tests pruefen" {
			foundScrollback = true
			break
		}
	}
	if !foundScrollback {
		t.Fatalf("Steering-Nachricht fehlt im Scrollback: %#v", h.store.Scrollback())
	}
	if !strings.Contains(h.stdout.String(), "bitte auch tests pruefen") {
		t.Fatalf("Steering-Nachricht fehlt in UI-Ausgabe: %q", h.stdout.String())
	}
	if len(h.steer.Waiting()) != 0 {
		t.Fatalf("Waiting hätte nach Injektion leer sein müssen: %v", h.steer.Waiting())
	}
}

func TestSteerFollowUpQueueRunsOnlyAfterCleanSuccess(t *testing.T) {
	// 1. Erfolgreicher Turn -> queued läuft danach automatisch als eigener Turn an.
	turn1Started := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	turn2Done := make(chan string, 1)

	var calls atomic.Int32
	h := setupSteerTestHarness(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			close(turn1Started)
			<-releaseTurn1
			return llm.Response{Message: llm.Message{Role: "assistant", Content: "eins fertig"}}, nil
		}
		lastUser := ""
		for _, v := range slices.Backward(req.Messages) {
			if v.Role == "user" {
				lastUser = v.Text()
				break
			}
		}
		turn2Done <- lastUser
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "zwei fertig"}}, nil
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
			return h.ag.Turn(ctx, "erster turn")
		})
	}()
	<-turn1Started

	// Tab außerhalb eines offenen Menüs legt in queued ab.
	box := tui.NewBox()
	box.Session = true
	box.Text = "folgeauftrag"
	done, _, err := h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "tab"}, 80)
	if err != nil || done {
		t.Fatalf("Tab während Turn = (done=%v, err=%v), erwartet (false, nil)", done, err)
	}
	if box.Text != "" {
		t.Fatalf("tui.Box wurde nach Tab->queued nicht geleert: %q", box.Text)
	}
	if got := h.steer.Queued(); !slices.Equal(got, []string{"folgeauftrag"}) {
		t.Fatalf("Queued = %v, erwartet [folgeauftrag]", got)
	}

	// Tab bei offenem Command-Menü komplettiert statt zu queuen.
	menuBox := tui.NewBox()
	menuBox.Session = true
	menuBox.Text = "/pau"
	_, _, _ = h.inp.ProcessKey(context.Background(), menuBox, tui.KeyEvent{Name: "tab"}, 80)
	if menuBox.Text != "/pause " {
		t.Fatalf("Tab im offenen Command-Menü lieferte %q, erwartet \"/pause \"", menuBox.Text)
	}
	if got := h.steer.Queued(); len(got) != 1 {
		t.Fatalf("Tab im Command-Menü darf queued nicht verändern: %v", got)
	}

	close(releaseTurn1)
	if turnErr := <-errCh; turnErr != nil {
		t.Fatalf("Turn 1 Fehler: %v", turnErr)
	}

	select {
	case gotUser := <-turn2Done:
		if gotUser != "folgeauftrag" {
			t.Fatalf("Follow-up Turn erhielt %q, erwartet \"folgeauftrag\"", gotUser)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued Follow-up-Turn startete nach erfolgreichem Turn nicht")
	}
	h.steer.Stop()

	// 2. Abgebrochener, pausierter oder fehlgeschlagener Turn startet queued NICHT automatisch.
	for _, tc := range []struct {
		name string
		mode string
	}{
		{name: "canceled", mode: "cancel"},
		{name: "paused", mode: "pause"},
		{name: "failed", mode: "fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			var turnCount atomic.Int32
			sub := setupSteerTestHarness(t, func(ctx context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
				if turnCount.Add(1) == 1 {
					close(started)
					switch tc.mode {
					case "cancel":
						<-ctx.Done()
						return llm.Response{}, ctx.Err()
					case "pause":
						// Warte kurz bis Pause angefordert ist, liefere dann normale Antwort -> agent.more pausiert.
						time.Sleep(30 * time.Millisecond)
						return llm.Response{Message: llm.Message{Role: "assistant", Content: "teil"}}, nil
					case "fail":
						time.Sleep(20 * time.Millisecond)
						return llm.Response{}, errors.New("llm ausgefallen")
					}
				}
				return llm.Response{Message: llm.Message{Role: "assistant", Content: "unerwartet"}}, nil
			})

			doneTurn := make(chan error, 1)
			go func() {
				doneTurn <- sub.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
					return sub.ag.Turn(ctx, "laufender turn")
				})
			}()
			<-started
			sub.steer.EnqueueQueued("darf-nicht-starten")

			switch tc.mode {
			case "cancel":
				sub.kernel.CancelTurn()
			case "pause":
				sub.steer.RequestPause()
			}

			select {
			case turnErr := <-doneTurn:
				_ = turnErr
			case <-time.After(2 * time.Second):
				t.Fatalf("Turn (%s) endete nicht rechtzeitig", tc.mode)
			}
			time.Sleep(40 * time.Millisecond)
			if turnCount.Load() != 1 {
				t.Fatalf("queued lief nach %s-Turn unerlaubt an (turns=%d)", tc.mode, turnCount.Load())
			}
			if got := sub.steer.Queued(); !slices.Equal(got, []string{"darf-nicht-starten"}) {
				t.Fatalf("queued hätte nach %s-Turn erhalten bleiben müssen: %v", tc.mode, got)
			}
		})
	}
}

func TestSteerKeysF2ToF7CtrlCEscPauseResumeNotesHintsAndCommands(t *testing.T) {
	// 1. F3, F4, F5, Notes (Baumstruktur & Sanitization) und Hints.
	h := setupSteerTestHarness(t, nil)
	h.steer.EnqueueWaiting("w1\x1b]52;c;YWJj\x07")
	h.steer.EnqueueWaiting("w2")
	h.steer.EnqueueQueued("q1")
	h.steer.EnqueueQueued("q2")

	notes := strings.Join(h.inp.Notes(), "\n")
	if strings.Contains(notes, "\x1b]52") || strings.Contains(notes, "YWJj") {
		t.Fatalf("Notes enthält unbereinigte Escape-Sequenz: %q", notes)
	}
	if !strings.Contains(notes, "├") || !strings.Contains(notes, "└") {
		t.Fatalf("Notes fehlt Baumstruktur '├'/'└':\n%s", notes)
	}
	if !strings.Contains(notes, "w1") || !strings.Contains(notes, "w2") || !strings.Contains(notes, "q1") || !strings.Contains(notes, "q2") {
		t.Fatalf("Notes fehlt Queue-Eintrag:\n%s", notes)
	}

	// F4 verschiebt queued ans Ende von waiting.
	box := tui.NewBox()
	box.Session = true
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f4"}, 80)
	if len(h.steer.Queued()) != 0 {
		t.Fatalf("Queued nach F4 nicht leer: %v", h.steer.Queued())
	}
	if got := h.steer.Waiting(); len(got) != 4 || got[2] != "q1" || got[3] != "q2" {
		t.Fatalf("Waiting nach F4 unerwartet: %v", got)
	}

	// F3 holt waiting zurück in die tui.Box.
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f3"}, 80)
	if len(h.steer.Waiting()) != 0 {
		t.Fatalf("Waiting nach F3 nicht leer: %v", h.steer.Waiting())
	}
	if !strings.Contains(box.Text, "w2") || !strings.Contains(box.Text, "q2") {
		t.Fatalf("tui.Box-Text nach F3 fehlt zurückgeholte Nachrichten: %q", box.Text)
	}

	// F5 holt queued zurück in die tui.Box.
	box.Text = ""
	box.Pos = 0
	h.steer.EnqueueQueued("edit-me")
	_, _, _ = h.inp.ProcessKey(context.Background(), box, tui.KeyEvent{Name: "f5"}, 80)
	if len(h.steer.Queued()) != 0 || box.Text != "edit-me" {
		t.Fatalf("Nach F5: queued=%v box=%q", h.steer.Queued(), box.Text)
	}

	// 2. /pause und /stop liefern Fehler ohne laufenden Turn.
	if code, err := h.cmds.Run(context.Background(), "/pause"); err == nil || code == 0 {
		t.Fatal("/pause ohne laufenden Turn hätte Fehler liefern müssen")
	}
	if code, err := h.cmds.Run(context.Background(), "/stop"); err == nil || code == 0 {
		t.Fatal("/stop ohne laufenden Turn hätte Fehler liefern müssen")
	}

	// 3. F2 bricht laufenden Turn ab (kernel.CancelTurn) und sendet alle waiting-Nachrichten als eine Nachricht.
	turn1Started := make(chan struct{})
	turn1Canceled := make(chan struct{})
	turn2Received := make(chan string, 1)

	var f2Round atomic.Int32
	h2 := setupSteerTestHarness(t, func(ctx context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		if f2Round.Add(1) == 1 {
			close(turn1Started)
			<-ctx.Done()
			close(turn1Canceled)
			return llm.Response{}, ctx.Err()
		}
		lastUser := ""
		for _, v := range slices.Backward(req.Messages) {
			if v.Role == "user" {
				lastUser = v.Text()
				break
			}
		}
		turn2Received <- lastUser
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "f2-ok"}}, nil
	})

	go func() {
		_ = h2.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
			return h2.ag.Turn(ctx, "alter turn")
		})
	}()
	<-turn1Started

	// Prüfe Hints während laufendem Turn.
	sessBox := tui.NewBox()
	sessBox.Session = true
	hintsRunning := strings.Join(h2.inp.Hints(sessBox), "\n")
	for _, want := range []string{"⇥ Queue", "F6 Pause", "F7 Stop"} {
		if !strings.Contains(hintsRunning, want) {
			t.Fatalf("Hints während laufendem Turn fehlt %q:\n%s", want, hintsRunning)
		}
	}

	// Ctrl+C auf gefüllter tui.Box leert nur Text und bricht Turn NICHT ab.
	sessBox.Text = "entwurf"
	done, _, err := h2.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "ctrl+c"}, 80)
	if err != nil || done || sessBox.Text != "" {
		t.Fatalf("Ctrl+C auf gefüllter tui.Box = (done=%v, err=%v, text=%q)", done, err, sessBox.Text)
	}
	select {
	case <-turn1Canceled:
		t.Fatal("Ctrl+C auf gefüllter tui.Box durfte den laufenden Turn nicht abbrechen")
	default:
	}

	h2.steer.EnqueueWaiting("teil A")
	h2.steer.EnqueueWaiting("teil B")
	_, _, _ = h2.inp.ProcessKey(context.Background(), sessBox, tui.KeyEvent{Name: "f2"}, 80)

	select {
	case <-turn1Canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("F2 hat den laufenden Turn nicht abgebrochen")
	}
	select {
	case gotMsg := <-turn2Received:
		if gotMsg != "teil A\n\nteil B" {
			t.Fatalf("F2 kombinierte Nachricht = %q, erwartet %q", gotMsg, "teil A\n\nteil B")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("F2 hat die kombinierten waiting-Nachrichten nicht gesendet")
	}
	h2.steer.Stop()

	// 4. F6 Pause nach laufendem Tool -> '‖ Paused' + Hinweise -> F6 Resume setzt fort.
	toolStart := make(chan struct{})
	toolRelease := make(chan struct{})
	resumedDone := make(chan struct{})
	var pauseRound atomic.Int32

	h3 := setupSteerTestHarness(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		if pauseRound.Add(1) == 1 {
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "p1", Type: "function", Function: llm.ToolCallFunction{Name: "slow", Arguments: `{}`}},
					},
				},
			}, nil
		}
		close(resumedDone)
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "fortgesetzt"}}, nil
	})
	h3.toolsReg.Register(tools.Tool{
		Name: "slow",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			close(toolStart)
			<-toolRelease
			return tools.Result{Text: "done", OK: func() *bool { b := true; return &b }()}, nil
		},
	})

	pauseTurnErr := make(chan error, 1)
	go func() {
		pauseTurnErr <- h3.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
			return h3.ag.Turn(ctx, "pausier mich")
		})
	}()
	<-toolStart

	// F6 fordert Pause an -> Hints zeigt "F6 Resume", erneutes F6 hebt Pause wieder auf, drittes F6 setzt Pause wieder.
	pBox := tui.NewBox()
	pBox.Session = true
	_, _, _ = h3.inp.ProcessKey(context.Background(), pBox, tui.KeyEvent{Name: "f6"}, 80)
	if !h3.steer.PauseRequested() {
		t.Fatal("F6 hat PauseRequested nicht aktiviert")
	}
	if got := strings.Join(h3.inp.Hints(pBox), "\n"); !strings.Contains(got, "F6 Resume") {
		t.Fatalf("Hints bei vorgemerkter Pause fehlt 'F6 Resume': %s", got)
	}
	_, _, _ = h3.inp.ProcessKey(context.Background(), pBox, tui.KeyEvent{Name: "f6"}, 80)
	if h3.steer.PauseRequested() {
		t.Fatal("Zweites F6 hätte PauseRequested wieder aufheben müssen")
	}
	if code, err := h3.cmds.Run(context.Background(), "/pause"); err != nil || code != 0 {
		t.Fatalf("/pause während Turn Fehler (%d, %v)", code, err)
	}

	close(toolRelease)
	select {
	case err := <-pauseTurnErr:
		if !errors.Is(err, core.ErrPaused) {
			t.Fatalf("Pausierter Turn lieferte %v, erwartet core.ErrPaused", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Pausierter Turn endete nicht rechtzeitig")
	}
	if !h3.steer.Paused() {
		t.Fatal("SteerExtension.Paused() muss true sein")
	}
	if !strings.Contains(h3.stdout.String(), "‖ Paused") {
		t.Fatalf("Progress-Ausgabe fehlt '‖ Paused': %q", h3.stdout.String())
	}
	if notesPaused := strings.Join(h3.inp.Notes(), "\n"); !strings.Contains(notesPaused, "Paused") {
		t.Fatalf("Notes im Pause-Zustand fehlt Pause-Hinweis: %q", notesPaused)
	}

	// F6 im pausierten Zustand setzt fort.
	_, _, _ = h3.inp.ProcessKey(context.Background(), pBox, tui.KeyEvent{Name: "f6"}, 80)
	select {
	case <-resumedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("F6 Resume hat den pausierten Turn nicht fortgesetzt")
	}
	h3.steer.Stop()

	// 5. F7, Ctrl+C auf leerer tui.Box, /stop und Esc-Dialog (Stop & Pause).
	for _, trigger := range []string{"f7", "ctrl+c", "stop-cmd", "esc-stop"} {
		t.Run(trigger, func(t *testing.T) {
			started := make(chan struct{})
			canceled := make(chan struct{})
			sub := setupSteerTestHarness(t, func(ctx context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				return llm.Response{}, ctx.Err()
			})

			if trigger == "esc-stop" {
				// Simuliere Auswahl "stop" im Esc-Dialog.
				sub.hooks.Before("input.asking", -10, func(c *core.Call) error { c.SetResult(true); return nil })
				sub.hooks.Before("input.run", -10, func(c *core.Call) error {
					c.SetResult("stop")
					return nil
				})
			}

			go func() {
				_ = sub.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
					return sub.ag.Turn(ctx, "abbruch-test")
				})
			}()
			<-started

			b := tui.NewBox()
			b.Session = true
			switch trigger {
			case "f7":
				done, _, err := sub.inp.ProcessKey(context.Background(), b, tui.KeyEvent{Name: "f7"}, 80)
				if err != nil || done {
					t.Fatalf("F7 lieferte (done=%v, err=%v)", done, err)
				}
			case "ctrl+c":
				done, _, err := sub.inp.ProcessKey(context.Background(), b, tui.KeyEvent{Name: "ctrl+c"}, 80)
				if err != nil || done {
					t.Fatalf("Ctrl+C auf leerer tui.Box bei laufendem Turn darf Session nicht beenden: (done=%v, err=%v)", done, err)
				}
			case "stop-cmd":
				if code, err := sub.cmds.Run(context.Background(), "/stop"); err != nil || code != 0 {
					t.Fatalf("/stop Fehler (%d, %v)", code, err)
				}
			case "esc-stop":
				done, _, err := sub.inp.ProcessKey(context.Background(), b, tui.KeyEvent{Name: "esc"}, 80)
				if err != nil || done {
					t.Fatalf("Esc-Dialog lieferte (done=%v, err=%v)", done, err)
				}
			}

			select {
			case <-canceled:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s hat laufenden Turn nicht abgebrochen", trigger)
			}
		})
	}

	// 6. /message [--queue] mit Extern-Präfix (!session.Local()) und lokalem Aufruf.
	var received []string
	var recMu sync.Mutex
	hMsg := setupSteerTestHarness(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		for _, v := range slices.Backward(req.Messages) {
			if v.Role == "user" {
				recMu.Lock()
				received = append(received, v.Text())
				recMu.Unlock()
				break
			}
		}
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "ok"}}, nil
	})

	// Externer Aufruf (idle) -> erhält ExternalMessagePrefix und startet eigenen Turn.
	hMsg.steer.IsLocalFunc = func(_ context.Context) bool { return false }
	if code, err := hMsg.cmds.Run(context.Background(), "/message hallo von aussen"); err != nil || code != 0 {
		t.Fatalf("/message extern Fehler (%d, %v)", code, err)
	}
	recMu.Lock()
	if len(received) != 1 || !strings.HasPrefix(received[0], ExternalMessagePrefix) || !strings.Contains(received[0], "hallo von aussen") {
		t.Fatalf("externe /message-Nachricht unerwartet: %#v", received)
	}
	recMu.Unlock()

	// Während laufendem Turn -> /message in waiting, /message --queue in queued.
	blockStart := make(chan struct{})
	blockRelease := make(chan struct{})
	hBusy := setupSteerTestHarness(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		select {
		case <-blockStart:
		default:
			close(blockStart)
		}
		<-blockRelease
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "fertig"}}, nil
	})
	go func() {
		_ = hBusy.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
			return hBusy.ag.Turn(ctx, "aktiv")
		})
	}()
	<-blockStart

	if code, err := hBusy.cmds.Run(core.WithRemoteSession(context.Background()), "/message extern-steer"); err != nil || code != 0 {
		t.Fatalf("/message extern (busy) Fehler (%d, %v)", code, err)
	}
	if code, err := hBusy.cmds.Run(context.Background(), "/message --queue lokal-queue"); err != nil || code != 0 {
		t.Fatalf("/message --queue (busy) Fehler (%d, %v)", code, err)
	}
	w := hBusy.steer.Waiting()
	if len(w) != 1 || !strings.HasPrefix(w[0], ExternalMessagePrefix) || !strings.Contains(w[0], "extern-steer") {
		t.Fatalf("Waiting nach externem /message = %#v", w)
	}
	q := hBusy.steer.Queued()
	if !slices.Equal(q, []string{"lokal-queue"}) {
		t.Fatalf("Queued nach /message --queue = %#v", q)
	}

	// Leeres /message liefert Fehler.
	if code, err := hBusy.cmds.Run(context.Background(), "/message --queue"); err == nil || code == 0 {
		t.Fatal("leeres /message --queue hätte Fehler liefern müssen")
	}

	close(blockRelease)
	hBusy.steer.Stop()
	_ = io.Discard
}

func TestSteerEnterInterruptsLLMWaitingSleep(t *testing.T) {
	waitStarted := make(chan struct{})
	secondTurnDone := make(chan string, 1)
	var calls int
	var callsMu sync.Mutex

	var h *steerTestHarness
	h = setupSteerTestHarness(t, func(ctx context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		callsMu.Lock()
		calls++
		cur := calls
		callsMu.Unlock()

		if cur == 1 {
			_, _ = h.hooks.InvokeContext(ctx, "llm.waiting", nil, 60*time.Second, llm.ErrUnavailable, 2)
			close(waitStarted)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		}
		var lastUser string
		for _, v := range slices.Backward(req.Messages) {
			if v.Role == "user" {
				lastUser = v.Text()
				break
			}
		}
		secondTurnDone <- lastUser
		return llm.Response{Message: llm.Message{Role: "assistant", Content: "sofort beantwortet"}}, nil
	})
	defer h.steer.Stop()

	go func() {
		_ = h.kernel.WithTurn(context.Background(), func(ctx context.Context) error {
			return h.ag.Turn(ctx, "erster turn")
		})
	}()

	<-waitStarted

	// input.notes muss den LLM-Retry-Hinweis anzeigen.
	var notes []string
	if _, err := h.hooks.Invoke("input.notes", nil, &notes); err != nil {
		t.Fatal(err)
	}
	joinedNotes := strings.Join(notes, "\n")
	if !strings.Contains(joinedNotes, "LLM-Retry #2") || !strings.Contains(joinedNotes, "Enter sendet sofort") {
		t.Fatalf("input.notes bei llm.waiting unerwartet: %#v", notes)
	}

	// Enter während llm.waiting bricht den Warteschlaf direkt ab und startet den neuen Turn sofort.
	box := tui.NewBox()
	box.Session = true
	box.Text = "brich retry ab und antworte"
	if !h.steer.handleEnter(context.Background(), box, tui.KeyEvent{Name: "enter"}) {
		t.Fatal("handleEnter hätte true liefern müssen")
	}

	select {
	case got := <-secondTurnDone:
		if got != "brich retry ab und antworte" {
			t.Fatalf("zweiter Turn erhielt %q, erwartet neue Nutzernachricht", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Timeout: Enter während llm.waiting hat den Warteschlaf nicht unterbrochen")
	}
}
