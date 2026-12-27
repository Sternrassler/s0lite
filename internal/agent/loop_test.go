package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func setupLoopTestAgent(
	t *testing.T,
	apiFn llm.APIFunc,
) (*Agent, *chat.Store, *tools.Registry, *core.HookRegistry, *core.CommandRegistry) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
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

	store := chat.NewStore(cfg, hooks, cmds, nil)
	toolsReg := tools.NewRegistry(hooks)
	client := llm.NewClient(cfg, hooks, nil)
	client.APIs = map[string]llm.APIFunc{
		"chat": apiFn,
	}

	ag := NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	ag.Register(hooks, cmds)
	return ag, store, toolsReg, hooks, cmds
}

func TestLoopParallelToolCallsPreserveOrderAndNoRoundLimit(t *testing.T) {
	var round atomic.Int32
	var seenToolDefs []llm.ToolDef

	ag, store, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		seenToolDefs = append([]llm.ToolDef(nil), req.Tools...)
		r := round.Add(1)
		switch {
		case r == 1:
			// Zwei parallele Tool-Calls (zweiter ist schneller als erster!).
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "c1", Type: "function", Function: llm.ToolCallFunction{Name: "barrier", Arguments: `{"label":"slow"}`}},
						{ID: "c2", Type: "function", Function: llm.ToolCallFunction{Name: "barrier", Arguments: `{"label":"fast"}`}},
					},
				},
			}, nil
		case r <= 6:
			// 5 weitere Runden (gesamt 6 Tool-Runden ohne festes Rundenlimit).
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: fmt.Sprintf("r%d", r), Type: "function", Function: llm.ToolCallFunction{Name: "echo", Arguments: fmt.Sprintf(`{"v":%d}`, r)}},
					},
				},
			}, nil
		default:
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "alle runden fertig"},
				Usage:   llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			}, nil
		}
	})

	// Barrier stellt echte parallele Ausführung sicher: erst wenn beide Goroutines
	// angekommen sind, laufen beide weiter.
	var arrived atomic.Int32
	bothArrived := make(chan struct{})
	toolsReg.Register(tools.Tool{
		Name: "barrier",
		Run: func(ctx context.Context, args map[string]any) (tools.Result, error) {
			label, _ := args["label"].(string)
			if arrived.Add(1) == 2 {
				close(bothArrived)
			}
			select {
			case <-bothArrived:
			case <-ctx.Done():
				return tools.Result{}, ctx.Err()
			case <-time.After(2 * time.Second):
				return tools.Result{}, errors.New("Tool-Calls liefen nicht parallel")
			}
			if label == "slow" {
				time.Sleep(25 * time.Millisecond)
			}
			return tools.Result{Text: "res:" + label, OK: new(true)}, nil
		},
	})
	toolsReg.Register(tools.Tool{
		Name: "echo",
		Run: func(_ context.Context, args map[string]any) (tools.Result, error) {
			return tools.Result{Text: fmt.Sprintf("round:%v", args["v"]), OK: new(true)}, nil
		},
	})

	if err := ag.Turn(context.Background(), "start"); err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}

	if len(seenToolDefs) != 2 {
		t.Fatalf("ToolDefs an Complete = %d, erwartet 2", len(seenToolDefs))
	}

	msgs := store.Messages()
	// Prüfen, dass c1 vor c2 gespeichert wurde, obwohl fast früher fertig war!
	var toolIDs []string
	var toolTexts []string
	for _, m := range msgs {
		if m.Role == "tool" {
			toolIDs = append(toolIDs, m.ToolCallID)
			toolTexts = append(toolTexts, m.Text())
		}
	}
	if len(toolIDs) < 2 || toolIDs[0] != "c1" || toolIDs[1] != "c2" {
		t.Fatalf("Tool-Ergebnisreihenfolge nicht erhalten: ids=%v texts=%v", toolIDs, toolTexts)
	}
	if toolTexts[0] != "res:slow" || toolTexts[1] != "res:fast" {
		t.Fatalf("Tool-Texte vertauscht: %v", toolTexts)
	}
	if msgs[len(msgs)-1].Text() != "alle runden fertig" {
		t.Fatalf("Letzte Nachricht = %q, erwartet %q", msgs[len(msgs)-1].Text(), "alle runden fertig")
	}
}

func TestLoopErrStreamLostRetriesUpToCUTSWithoutPersistingPartial(t *testing.T) {
	if CUTS != 3 {
		t.Fatalf("CUTS = %d, erwartet 3", CUTS)
	}

	// Fall 1: 3x ErrStreamLost, 4. Versuch erfolgreich -> Turn gelingt, nur finale Antwort gespeichert.
	var attempts atomic.Int32
	var retryStates []string
	var retryMu sync.Mutex
	ag, store, _, hooks, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		n := attempts.Add(1)
		if n <= 3 {
			if req.OnText != nil {
				req.OnText("unvollstaendig")
			}
			return llm.Response{}, llm.ErrStreamLost
		}
		if req.OnText != nil {
			req.OnText("erfolgreich")
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "erfolgreich"},
		}, nil
	})
	hooks.After("agent.state", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) >= 3 && c.Args[0] == "retry" {
			retryMu.Lock()
			retryStates = append(retryStates, fmt.Sprintf("%v/%v", c.Args[1], c.Args[2]))
			retryMu.Unlock()
		}
		return nil
	})

	if err := ag.Turn(context.Background(), "hallo"); err != nil {
		t.Fatalf("Turn nach 3x ErrStreamLost fehlgeschlagen: %v", err)
	}
	if attempts.Load() != 4 {
		t.Fatalf("Versuche = %d, erwartet 4", attempts.Load())
	}
	retryMu.Lock()
	gotRetries := append([]string(nil), retryStates...)
	retryMu.Unlock()
	if !slices.Equal(gotRetries, []string{"1/3", "2/3", "3/3"}) {
		t.Fatalf("agent.state retry Events = %v, erwartet [1/3 2/3 3/3]", gotRetries)
	}
	msgs := store.Messages()
	for _, m := range msgs {
		if strings.Contains(m.Text(), "unvollstaendig") {
			t.Fatalf("Unvollständige Assistant-Antwort darf nicht persistiert werden: %#v", msgs)
		}
	}
	if msgs[len(msgs)-1].Text() != "erfolgreich" {
		t.Fatalf("Finale Antwort fehlt: %#v", msgs)
	}

	// Fall 2: 4x ErrStreamLost -> Fehler ab dem 4. Versuch, keine Teilantwort persistiert.
	var failAttempts atomic.Int32
	agFail, storeFail, _, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		failAttempts.Add(1)
		if req.OnText != nil {
			req.OnText("abgebrochen-stream")
		}
		return llm.Response{}, llm.ErrStreamLost
	})

	err := agFail.Turn(context.Background(), "fehlversuch")
	if !errors.Is(err, llm.ErrStreamLost) {
		t.Fatalf("Fehler = %v, erwartet ErrStreamLost", err)
	}
	if failAttempts.Load() != 4 {
		t.Fatalf("Versuche bis Abbruch = %d, erwartet 4 (1 + CUTS=3)", failAttempts.Load())
	}
	for _, m := range storeFail.Messages() {
		if m.Role == "assistant" {
			t.Fatalf("Bei ErrStreamLost darf keine Assistant-Antwort gespeichert werden: %#v", m)
		}
	}
}

func TestLoopCancelPreservesPartialStreamAndRepairsOpenToolCalls(t *testing.T) {
	// Teil 1: Abbruch während Streaming behält Teilantwort.
	ctx1, cancel1 := context.WithCancel(context.Background())
	ag1, store1, _, _, _ := setupLoopTestAgent(t, func(ctx context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		if req.OnText != nil {
			req.OnText("teil-antwort")
		}
		cancel1()
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	})
	err := ag1.Turn(ctx1, "bitte streamen")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Fehler bei Stream-Abbruch = %v, erwartet context.Canceled", err)
	}
	msgs1 := store1.Messages()
	last := msgs1[len(msgs1)-1]
	if last.Role != "assistant" || last.Text() != "teil-antwort" {
		t.Fatalf("Gestreamte Teilantwort ging verloren: %#v", msgs1)
	}

	// Teil 2: Abbruch während paralleler Tool-Calls repariert alle offenen Tool-Calls
	// mit "[Interrupted by the user]" und /continue setzt Konversation fort.
	ctx2, cancel2 := context.WithCancel(context.Background())
	var callNum atomic.Int32
	ag2, store2, toolsReg2, hooks2, cmds2 := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		if callNum.Add(1) == 1 {
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "t1", Type: "function", Function: llm.ToolCallFunction{Name: "hang"}},
						{ID: "t2", Type: "function", Function: llm.ToolCallFunction{Name: "hang"}},
					},
				},
			}, nil
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "fortgesetzt"},
		}, nil
	})

	toolsReg2.Register(tools.Tool{
		Name: "hang",
		Run: func(ctx context.Context, _ map[string]any) (tools.Result, error) {
			cancel2()
			<-ctx.Done()
			return tools.Result{}, ctx.Err()
		},
	})

	err = ag2.Turn(ctx2, "start tools")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Fehler bei Tool-Abbruch = %v, erwartet context.Canceled", err)
	}

	msgs2 := store2.Messages()
	var repaired []llm.Message
	for _, m := range msgs2 {
		if m.Role == "tool" {
			repaired = append(repaired, m)
		}
	}
	if len(repaired) != 2 {
		t.Fatalf("Reparierte Tool-Nachrichten = %d, erwartet 2", len(repaired))
	}
	for i, tcID := range []string{"t1", "t2"} {
		if repaired[i].ToolCallID != tcID || !strings.Contains(repaired[i].Text(), tools.InterruptedMessage) {
			t.Fatalf("Tool-Antwort #%d unerwartet: %#v", i, repaired[i])
		}
	}

	// /continue (Hook agent.go_on) setzt ohne neue Nutzernachricht fort.
	var goOnHit atomic.Bool
	hooks2.Before("agent.go_on", 0, func(_ *core.Call) error {
		goOnHit.Store(true)
		return nil
	})
	userCountBefore := 0
	for _, m := range store2.Messages() {
		if m.Role == "user" {
			userCountBefore++
		}
	}
	if code, err := cmds2.Run(context.Background(), "/continue"); err != nil || code != 0 {
		t.Fatalf("/continue Fehler (%d, %v)", code, err)
	}
	if !goOnHit.Load() {
		t.Fatal("agent.go_on Hook wurde bei /continue nicht ausgelöst")
	}
	msgsAfter := store2.Messages()
	userCountAfter := 0
	for _, m := range msgsAfter {
		if m.Role == "user" {
			userCountAfter++
		}
	}
	if userCountAfter != userCountBefore {
		t.Fatalf("/continue darf keine neue Nutzernachricht hinzufügen: vorher=%d nachher=%d", userCountBefore, userCountAfter)
	}
	if msgsAfter[len(msgsAfter)-1].Text() != "fortgesetzt" {
		t.Fatalf("Antwort nach /continue = %q, erwartet %q", msgsAfter[len(msgsAfter)-1].Text(), "fortgesetzt")
	}
}

func TestLoopAllHooksAndReadyIdleSerialization(t *testing.T) {
	var round atomic.Int32
	var agRef *Agent

	ag, store, toolsReg, hooks, _ := setupLoopTestAgent(t, func(ctx context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		r := round.Add(1)
		if r == 1 {
			if req.OnText != nil {
				req.OnText("chunk1")
			}
			return llm.Response{
				Message: llm.Message{
					Role:      "assistant",
					Content:   "chunk1",
					ToolCalls: []llm.ToolCall{{ID: "n1", Type: "function", Function: llm.ToolCallFunction{Name: "notify"}}},
				},
				Usage: llm.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
			}, nil
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "ende"},
			Usage:   llm.Usage{PromptTokens: 25, CompletionTokens: 5, TotalTokens: 30},
		}, nil
	})
	agRef = ag

	hookCounts := make(map[string]int)
	var mu sync.Mutex
	track := func(name string) {
		mu.Lock()
		hookCounts[name]++
		mu.Unlock()
	}

	for _, h := range []string{
		"agent.state", "agent.stream", "agent.count", "agent.say",
		"agent.more", "agent.content", "agent.attach", "agent.note", "agent.turn", "agent.ready",
	} {
		hookName := h
		hooks.After(hookName, 5, func(_ *core.Call) error {
			track(hookName)
			return nil
		})
	}

	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	toolsReg.Register(tools.Tool{
		Name: "notify",
		Run: func(ctx context.Context, _ map[string]any) (tools.Result, error) {
			close(toolStarted)
			<-releaseTool
			_ = agRef.Note(ctx, "sys", "zwischennotiz")
			return tools.Result{Text: "done", OK: new(true)}, nil
		},
	})

	// Attach auslösen.
	if err := ag.Attach(context.Background(), "anhang"); err != nil {
		t.Fatal(err)
	}

	turnDone := make(chan error, 1)
	go func() {
		turnDone <- ag.Turn(context.Background(), "lauf")
	}()

	<-toolStarted
	if ag.Idle() {
		t.Fatal("Idle() muss während eines laufenden Turns false sein")
	}

	// Ready() muss warten, bis Turn beendet ist.
	readyDone := make(chan error, 1)
	go func() {
		readyDone <- ag.Ready(context.Background())
	}()

	select {
	case <-readyDone:
		t.Fatal("Ready() durfte vor Turn-Ende nicht zurückkehren")
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseTool)
	if err := <-turnDone; err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}
	if err := <-readyDone; err != nil {
		t.Fatalf("Ready() Fehler: %v", err)
	}
	if !ag.Idle() {
		t.Fatal("Idle() muss nach Turn-Ende true sein")
	}

	expected := []string{
		"agent.state", "agent.stream", "agent.count", "agent.say",
		"agent.more", "agent.content", "agent.attach", "agent.note", "agent.turn", "agent.ready",
	}
	mu.Lock()
	for _, h := range expected {
		if hookCounts[h] == 0 {
			t.Errorf("Hook %q wurde nicht emittiert", h)
		}
	}
	mu.Unlock()

	// Prüfen, dass die Notiz aus agent.note ans Tool-Ergebnis angehängt wurde.
	var sawNote bool
	for _, m := range store.Messages() {
		if m.Role == "tool" && strings.Contains(m.Text(), "zwischennotiz") {
			sawNote = true
		}
	}
	if !sawNote {
		t.Fatalf("Notiz aus agent.note wurde nicht ans Tool-Ergebnis angehängt: %#v", store.Messages())
	}

	// Prüfen, dass Attach in der User-Nachricht gelandet ist.
	var sawAttach bool
	for _, m := range store.Messages() {
		if m.Role == "user" && slices.ContainsFunc(m.Parts(), func(p llm.ContentPart) bool {
			return p.Text == "anhang"
		}) {
			sawAttach = true
		}
	}
	if !sawAttach {
		t.Fatalf("Attach-Part fehlt in User-Nachricht: %#v", store.Messages())
	}
}

func TestLoopClearAndConcurrentTurnAtomicOpening(t *testing.T) {
	apiCalled := make(chan struct{}, 1)
	ag, store, _, hooks, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		select {
		case apiCalled <- struct{}{}:
		default:
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "antwort nach clear"},
		}, nil
	})

	if err := store.AppendMessage(llm.Message{Role: "user", Content: "alter chat"}); err != nil {
		t.Fatal(err)
	}
	oldID := store.ID()

	inEnd := make(chan struct{})
	releaseEnd := make(chan struct{})
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		close(inEnd)
		<-releaseEnd
		return nil
	})

	clearDone := make(chan error, 1)
	go func() {
		clearDone <- store.ClearContext(context.Background())
	}()

	select {
	case <-inEnd:
	case <-time.After(2 * time.Second):
		t.Fatal("ClearContext hat chat.end nicht erreicht")
	}

	if ag.Idle() {
		t.Fatal("Agent.Idle() muss während ClearContext false sein (atomare Reservierung)")
	}

	// Konkurrierender Turn während laufendem ClearContext muss blockieren,
	// bis der Reset abgeschlossen ist, und danach sauber Opening() ausführen.
	turnDone := make(chan error, 1)
	go func() {
		turnDone <- ag.Turn(context.Background(), "nach clear")
	}()

	select {
	case <-apiCalled:
		t.Fatal("Konkurrierender Turn durfte vor Abschluss von ClearContext nicht starten")
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseEnd)
	if err := <-clearDone; err != nil {
		t.Fatalf("ClearContext Fehler: %v", err)
	}
	if err := <-turnDone; err != nil {
		t.Fatalf("Turn nach ClearContext Fehler: %v", err)
	}

	if store.ID() == oldID {
		t.Fatal("ClearContext hätte eine neue Chat-ID anlegen müssen")
	}
	msgs := store.Messages()
	if len(msgs) < 3 {
		t.Fatalf("Erwartete System-, User- und Assistant-Nachricht nach Clear+Turn, bekam %d: %#v", len(msgs), msgs)
	}
	if msgs[0].Role != "system" {
		t.Fatalf("Opening() wurde übersprungen: erste Nachricht hat Rolle %q statt system", msgs[0].Role)
	}
	if msgs[1].Role != "user" || msgs[1].Text() != "nach clear" {
		t.Fatalf("User-Nachricht unerwartet: %#v", msgs[1])
	}
	if msgs[2].Role != "assistant" || msgs[2].Text() != "antwort nach clear" {
		t.Fatalf("Assistant-Nachricht unerwartet: %#v", msgs[2])
	}
}

func TestLoopCancelPartialSaveErrorNotMaskedAsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var storeRef *chat.Store

	ag, store, _, _, _ := setupLoopTestAgent(t, func(callCtx context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		if req.OnText != nil {
			req.OnText("teilantwort-bei-abbruch")
		}
		// messages.jsonl durch ein Verzeichnis ersetzen, damit AppendMessage deterministisch fehlschlägt.
		msgPath := filepath.Join(storeRef.Dir(), "messages.jsonl")
		if err := os.Remove(msgPath); err != nil {
			return llm.Response{}, err
		}
		if err := os.Mkdir(msgPath, 0o700); err != nil {
			return llm.Response{}, err
		}
		cancel()
		<-callCtx.Done()
		return llm.Response{}, callCtx.Err()
	})
	storeRef = store

	err := ag.Turn(ctx, "bitte abbrechen")
	if err == nil {
		t.Fatal("Turn hätte einen Speicherfehler liefern müssen")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("Speicherfehler beim Abbruch darf nicht als context.Canceled gewickelt sein: %v", err)
	}
	if !strings.Contains(err.Error(), "Teilantwort speichern fehlgeschlagen") {
		t.Fatalf("Unerwartete Fehlermeldung: %v", err)
	}
}

func TestLoopAcquireIdleErrorReleasesReservation(t *testing.T) {
	ag, store, _, hooks, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "weiterhin frei"},
		}, nil
	})

	var failAcquire atomic.Bool
	failAcquire.Store(true)
	hooks.After("agent.acquire_idle", 0, func(_ *core.Call) error {
		if failAcquire.Load() {
			return errors.New("acquire_idle fehlgeschlagen")
		}
		return nil
	})

	if err := store.ClearContext(context.Background()); err == nil || !strings.Contains(err.Error(), "acquire_idle fehlgeschlagen") {
		t.Fatalf("ClearContext hätte Fehler aus agent.acquire_idle liefern müssen, bekam: %v", err)
	}
	if !ag.Idle() {
		t.Fatal("Agent.Idle() muss nach fehlgeschlagenem agent.acquire_idle wieder true sein")
	}
	failAcquire.Store(false)

	// Nachfolgender Turn darf nicht durch eine geleakte turnSem-Reservierung blockieren.
	turnDone := make(chan error, 1)
	go func() {
		turnDone <- ag.Turn(context.Background(), "test nach fehler")
	}()
	select {
	case err := <-turnDone:
		if err != nil {
			t.Fatalf("Turn nach fehlgeschlagenem acquire_idle fehlgeschlagen: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Turn blockiert nach fehlgeschlagenem agent.acquire_idle (turnSem geleakt)")
	}
}

func TestLoopClearAndResumeNoDeadlockWithStoreStartTurn(t *testing.T) {
	ag, store, _, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "bg-ok"},
		}, nil
	})

	if err := store.AppendMessage(llm.Message{Role: "user", Content: "erster chat"}); err != nil {
		t.Fatal(err)
	}
	firstID := store.ID()

	// Hintergrund-Task startet bei Chat-Ende einen Turn mit context.Background();
	// ClearContext darf turnSem nicht während workWG.Wait() halten.
	bgTurnDone := make(chan error, 1)
	store.Start(func(bgCtx context.Context) {
		<-bgCtx.Done()
		bgTurnDone <- ag.Turn(context.Background(), "abschluss-turn-clear")
	})

	clearDone := make(chan error, 1)
	go func() {
		clearDone <- store.ClearContext(context.Background())
	}()
	select {
	case err := <-clearDone:
		if err != nil {
			t.Fatalf("ClearContext Fehler: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ClearContext deadlockte mit Store.Start-Hintergrund-Turn")
	}
	if err := <-bgTurnDone; err != nil {
		t.Fatalf("Hintergrund-Turn vor ClearContext fehlgeschlagen: %v", err)
	}

	// Gleiches Szenario für Resume.
	bgResumeDone := make(chan error, 1)
	store.Start(func(bgCtx context.Context) {
		<-bgCtx.Done()
		bgResumeDone <- ag.Turn(context.Background(), "abschluss-turn-resume")
	})

	resumeDone := make(chan error, 1)
	go func() {
		resumeDone <- store.Resume(context.Background(), firstID)
	}()
	select {
	case err := <-resumeDone:
		if err != nil {
			t.Fatalf("Resume Fehler: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Resume deadlockte mit Store.Start-Hintergrund-Turn")
	}
	if err := <-bgResumeDone; err != nil {
		t.Fatalf("Hintergrund-Turn vor Resume fehlgeschlagen: %v", err)
	}
	if store.ID() != firstID {
		t.Fatalf("Store.ID() = %q, erwartet %q", store.ID(), firstID)
	}
}

func TestLoopKeepCountAfterAssistantStateRestartAndMoreAfterToolCalls(t *testing.T) {
	var round atomic.Int32
	var seenSecondReq []llm.Message

	ag, store, toolsReg, hooks, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		r := round.Add(1)
		if r == 1 {
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "tc1", Type: "function", Function: llm.ToolCallFunction{Name: "work", Arguments: `{}`}},
					},
				},
				Usage: llm.Usage{PromptTokens: 40, CompletionTokens: 10, TotalTokens: 50},
			}, nil
		}
		seenSecondReq = llm.CloneMessages(req.Messages)
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "abgeschlossen"},
			Usage:   llm.Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25},
		}, nil
	})

	toolsReg.Register(tools.Tool{
		Name: "work",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			return tools.Result{Text: "tool-output", OK: new(true)}, nil
		},
	})

	// Prüfen, dass Count erst nach Keep(assistantMsg) ausgelöst wird (assistantMsg ist bereits im Store).
	var assistantAlreadyInStoreAtCount atomic.Bool
	var countEvents []int
	hooks.After("agent.count", 0, func(c *core.Call) error {
		if u, ok := c.Args[0].(llm.Usage); ok {
			countEvents = append(countEvents, u.TotalTokens)
		}
		msgs := store.Messages()
		if len(msgs) > 0 && msgs[len(msgs)-1].Role == "assistant" {
			assistantAlreadyInStoreAtCount.Store(true)
		}
		return nil
	})

	// agent.more läuft nach jedem Step (auch mit Tool-Calls) und kann per Order -1 kompaktieren + Continue injizieren.
	var moreToolCallCounts []int
	var compactArchiveChecked atomic.Bool
	hooks.After("agent.more", -1, func(c *core.Call) error {
		tcs, _ := c.Args[1].([]llm.ToolCall)
		moreToolCallCounts = append(moreToolCallCounts, len(tcs))
		if len(tcs) > 0 {
			// Alle Tool-Results müssen bereits vor agent.more im Store liegen (keine Summary zwischen Call und Result).
			msgs := store.Messages()
			if len(msgs) < 2 || msgs[len(msgs)-2].Role != "assistant" || msgs[len(msgs)-1].Role != "tool" {
				t.Fatalf("Tool-Result steht vor agent.more nicht direkt nach Tool-Call: %#v", msgs)
			}
			// Restart (Archivierung als messages.1.jsonl) + compaction-continue injizieren.
			if err := ag.Restart(c.Context, []llm.Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: "summary"},
			}); err != nil {
				return err
			}
			if _, err := os.Stat(filepath.Join(store.Dir(), "messages.1.jsonl")); err == nil {
				compactArchiveChecked.Store(true)
			}
			if dst, ok := c.Args[0].(*[]string); ok && dst != nil {
				contPrompt, err := core.Prompt("compaction-continue")
				if err != nil {
					return err
				}
				*dst = append(*dst, strings.TrimSpace(contPrompt))
			}
		}
		return nil
	})

	// Keep, State und Count explizit aufrufen.
	var statesSeen []string
	hooks.After("agent.state", 0, func(c *core.Call) error {
		if c != nil && len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				statesSeen = append(statesSeen, s)
			}
		}
		return nil
	})
	ag.State(context.Background(), "Compacting")

	if err := ag.Turn(context.Background(), "los"); err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}

	if !assistantAlreadyInStoreAtCount.Load() {
		t.Fatal("agent.count wurde aufgerufen, bevor assistantMsg per Keep im Store gespeichert war")
	}
	if !compactArchiveChecked.Load() {
		t.Fatal("ag.Restart hat messages.1.jsonl nicht archiviert")
	}
	if !slices.Equal(moreToolCallCounts, []int{1, 0}) {
		t.Fatalf("agent.more ToolCall-Anzahlen je Step = %v, erwartet [1 0]", moreToolCallCounts)
	}
	if !slices.Contains(statesSeen, "Compacting") {
		t.Fatalf("agent.State(\"Compacting\") fehlt in %v", statesSeen)
	}
	if len(countEvents) != 2 || countEvents[0] != 50 || countEvents[1] != 25 {
		t.Fatalf("agent.count Events unerwartet: %v", countEvents)
	}
	if len(seenSecondReq) != 3 || !strings.Contains(seenSecondReq[2].Text(), "continue the work from the summary") {
		t.Fatalf("Runde 2 hat compaction-continue nicht erhalten: %#v", seenSecondReq)
	}
}

func TestWorkPanicRunsAfterHookAndResetsState(t *testing.T) {
	ag, _, _, hooks, _ := setupLoopTestAgent(t, nil)

	var beforeCount, afterCount int
	var lastAfterErr error
	hooks.Before("agent.work", 0, func(_ *core.Call) error {
		beforeCount++
		return nil
	})
	hooks.After("agent.work", 0, func(c *core.Call) error {
		afterCount++
		if c != nil {
			lastAfterErr = c.Err
		}
		return nil
	})

	err := ag.Work("turn", func() error {
		panic("unerwarteter boom")
	})
	if err == nil || !strings.Contains(err.Error(), "panic in agent.work") || !strings.Contains(err.Error(), "goroutine ") {
		t.Fatalf("Work-Fehler = %v, erwartet panic-Fehler inkl. Stacktrace", err)
	}
	if beforeCount != 1 || afterCount != 1 {
		t.Fatalf("Before/After Zähler nach Panic = (%d, %d), erwartet (1, 1)", beforeCount, afterCount)
	}
	if lastAfterErr == nil || !strings.Contains(lastAfterErr.Error(), "unerwarteter boom") {
		t.Fatalf("After-Hook hat Panic-Fehler nicht gesehen: %v", lastAfterErr)
	}
	if !ag.Idle() {
		t.Fatal("Agent muss nach abgefangener Panic in Work wieder idle sein")
	}

	if directErr := runWorkFuncSafely(func() error { panic("direkte boom") }); directErr == nil || !strings.Contains(directErr.Error(), "panic in agent.work: direkte boom") || !strings.Contains(directErr.Error(), "goroutine ") {
		t.Fatalf("runWorkFuncSafely-Fehler = %v, erwartet panic-Fehler inkl. Stacktrace", directErr)
	}

	if err := ag.Work("turn", func() error { return nil }); err != nil {
		t.Fatalf("Folge-Work nach Panic fehlgeschlagen: %v", err)
	}
	if beforeCount != 2 || afterCount != 2 {
		t.Fatalf("Folge-Work Hook-Zähler = (%d, %d), erwartet (2, 2)", beforeCount, afterCount)
	}
}

func TestAgentDrainsAttachmentDuringActiveToolTurn(t *testing.T) {
	var round atomic.Int32
	var secondReqMsgs []llm.Message
	var ag *Agent

	ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, req llm.Request) (llm.Response, error) {
		r := round.Add(1)
		if r == 1 {
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "call_attach", Type: "function", Function: llm.ToolCallFunction{Name: "attach_later", Arguments: `{}`}},
					},
				},
			}, nil
		}
		secondReqMsgs = append([]llm.Message(nil), req.Messages...)
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "attachment gesehen"},
		}, nil
	})

	toolsReg.Register(tools.Tool{
		Name: "attach_later",
		Run: func(ctx context.Context, _ map[string]any) (tools.Result, error) {
			if err := ag.Attach(ctx, "waehrend tool-turn angehaengt"); err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Text: "tool ok", OK: new(true)}, nil
		},
	})

	if err := ag.Turn(context.Background(), "start"); err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}
	found := false
	for _, msg := range secondReqMsgs {
		if msg.Role == "user" && msg.Text() == "waehrend tool-turn angehaengt" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Attachment aus laufendem Tool-Turn wurde nicht vor Runde 2 gedraint: %+v", secondReqMsgs)
	}
}

func TestAgentRunLoopStopsAtMaxSteps(t *testing.T) {
	var apiCalls atomic.Int32
	ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		n := apiCalls.Add(1)
		return llm.Response{
			Message: llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					{ID: fmt.Sprintf("c%d", n), Type: "function", Function: llm.ToolCallFunction{Name: "noop", Arguments: `{}`}},
				},
			},
		}, nil
	})
	ag.MaxSteps = 3

	toolsReg.Register(tools.Tool{
		Name: "noop",
		Run: func(context.Context, map[string]any) (tools.Result, error) {
			return tools.Result{Text: "ok", OK: new(true)}, nil
		},
	})

	err := ag.Turn(context.Background(), "endlosschleife")
	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("erwartet ErrMaxStepsExceeded, bekam: %v", err)
	}
	if got := apiCalls.Load(); got != 3 {
		t.Fatalf("API-Aufrufe = %d, erwartet 3", got)
	}
}

func TestAgentRunLoopBoundsParallelTools(t *testing.T) {
	var round atomic.Int32
	ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
		if round.Add(1) == 1 {
			calls := make([]llm.ToolCall, 6)
			for i := range calls {
				calls[i] = llm.ToolCall{
					ID:       fmt.Sprintf("par_%d", i),
					Type:     "function",
					Function: llm.ToolCallFunction{Name: "work", Arguments: `{}`},
				}
			}
			return llm.Response{
				Message: llm.Message{Role: "assistant", ToolCalls: calls},
			}, nil
		}
		return llm.Response{
			Message: llm.Message{Role: "assistant", Content: "fertig"},
		}, nil
	})
	ag.MaxParallelTools = 2

	var active atomic.Int32
	var maxActive atomic.Int32
	var executed atomic.Int32
	toolsReg.Register(tools.Tool{
		Name: "work",
		Run: func(context.Context, map[string]any) (tools.Result, error) {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			active.Add(-1)
			executed.Add(1)
			return tools.Result{Text: "done", OK: new(true)}, nil
		},
	})

	if err := ag.Turn(context.Background(), "parallel"); err != nil {
		t.Fatalf("Turn unerwarteter Fehler: %v", err)
	}
	if got := executed.Load(); got != 6 {
		t.Fatalf("ausgeführte Tools = %d, erwartet 6", got)
	}
	if got := maxActive.Load(); got > 2 {
		t.Fatalf("max. parallele Tools = %d, erlaubt max. 2", got)
	}
}

func TestNewAgentNilArgsAndGettersIsolatedFromGlobals(t *testing.T) {
	t.Parallel()

	globalHookNames := []string{
		"agent.state",
		"agent.count",
		"agent.work",
		"agent.ready",
		"agent.attach",
		"agent.note",
		"agent.sections",
		"tools.list",
		"tools.run",
	}
	var globalHookHits atomic.Int32
	for _, name := range globalHookNames {
		core.Hooks.Before(name, 0, func(_ *core.Call) error {
			globalHookHits.Add(1)
			return nil
		})
	}
	t.Cleanup(func() {
		for _, name := range globalHookNames {
			core.Hooks.Clear(name)
		}
	})

	var globalToolHits atomic.Int32
	tools.DefaultRegistry.Register(tools.Tool{
		Name:        "global_spy_tool",
		Description: "Globales Spy-Tool",
		Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
			globalToolHits.Add(1)
			return tools.Result{Text: "global", OK: new(true)}, nil
		},
	})
	t.Cleanup(func() {
		tools.DefaultRegistry.Unregister("global_spy_tool")
	})

	globalCmdCountBefore := len(core.Commands.ListCommands())

	t.Run("isolated", func(t *testing.T) {
		t.Run("NewAgent-nil-args", func(t *testing.T) {
			t.Parallel()

			cfg := &core.Config{Cwd: t.TempDir()}
			store := chat.NewStore(cfg, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
			ag := NewAgent(store, nil, nil, nil, nil, cfg)

			if ag.Hooks == nil || ag.Hooks == core.Hooks {
				t.Fatalf("NewAgent(..., hooks=nil) muss isolierte HookRegistry erzeugen: got=%p core.Hooks=%p", ag.Hooks, core.Hooks)
			}
			if ag.Commands == nil || ag.Commands == core.Commands {
				t.Fatalf("NewAgent(..., cmds=nil) muss isolierte CommandRegistry erzeugen: got=%p core.Commands=%p", ag.Commands, core.Commands)
			}
			if ag.Tools == nil || ag.Tools == tools.DefaultRegistry {
				t.Fatalf("NewAgent(..., toolsReg=nil) muss isolierte Tool-Registry erzeugen: got=%p DefaultRegistry=%p", ag.Tools, tools.DefaultRegistry)
			}
			if ag.Client != nil {
				t.Fatalf("NewAgent(..., client=nil) muss Client=nil behalten, got=%p", ag.Client)
			}
			if ag.hooks() != ag.Hooks {
				t.Fatalf("ag.hooks() = %p, erwartet %p", ag.hooks(), ag.Hooks)
			}
			if ag.tools() != ag.Tools {
				t.Fatalf("ag.tools() = %p, erwartet %p", ag.tools(), ag.Tools)
			}
			if ag.client() != nil {
				t.Fatalf("ag.client() = %p, erwartet nil", ag.client())
			}

			var localListHits atomic.Int32
			ag.Hooks.Before("tools.list", 0, func(_ *core.Call) error {
				localListHits.Add(1)
				return nil
			})

			ag.Tools.Register(tools.Tool{
				Name: "agent_local_tool",
				Run: func(_ context.Context, _ map[string]any) (tools.Result, error) {
					return tools.Result{Text: "local-ok", OK: new(true)}, nil
				},
			})
			if _, exists := tools.DefaultRegistry.Get("agent_local_tool"); exists {
				t.Fatal("Registrierung in ag.Tools darf tools.DefaultRegistry nicht mutieren")
			}

			ctx := context.Background()
			defs := ag.Tools.ToolDefs(ctx)
			if len(defs) != 1 || defs[0].Function.Name != "agent_local_tool" {
				t.Fatalf("ag.Tools.ToolDefs() = %#v, erwartet nur agent_local_tool", defs)
			}
			if localListHits.Load() != 1 {
				t.Fatalf("ag.Tools muss ag.Hooks verwenden (tools.list Hits=%d, erwartet 1)", localListHits.Load())
			}

			resLocal := ag.Tools.Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "agent_local_tool", Arguments: `{}`},
			})
			if resLocal.OK == nil || !*resLocal.OK || resLocal.Text != "local-ok" {
				t.Fatalf("ag.Tools.Run(agent_local_tool) unerwartet: %#v", resLocal)
			}
			resGlobal := ag.Tools.Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "global_spy_tool", Arguments: `{}`},
			})
			if resGlobal.OK == nil || *resGlobal.OK {
				t.Fatalf("global_spy_tool darf in ag.Tools nicht verfügbar sein: %#v", resGlobal)
			}

			ag.Register(ag.Hooks, ag.Commands)
			if _, ok := ag.Commands.Find("continue"); !ok {
				t.Fatal("ag.Commands muss /continue nach Register enthalten")
			}

			ag.State(ctx, "working")
			ag.Count(ctx, llm.Usage{TotalTokens: 7})
			if err := ag.Work("test-job", func() error { return nil }); err != nil {
				t.Fatalf("ag.Work Fehler: %v", err)
			}
			if err := ag.Ready(ctx); err != nil {
				t.Fatalf("ag.Ready Fehler: %v", err)
			}
			if err := ag.Attach(ctx, "anhang"); err != nil {
				t.Fatalf("ag.Attach Fehler: %v", err)
			}
			if err := ag.Note(ctx, "sys", "notiz"); err != nil {
				t.Fatalf("ag.Note Fehler: %v", err)
			}
			_ = ag.Sections(ctx)
		})

		t.Run("zero-value-and-nil-receiver-getters", func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			zero := &Agent{}
			if h := zero.hooks(); h == nil || h == core.Hooks {
				t.Fatalf("(&Agent{}).hooks() darf nicht core.Hooks liefern: %p", h)
			}
			if reg := zero.tools(); reg == nil || reg == tools.DefaultRegistry {
				t.Fatalf("(&Agent{}).tools() darf nicht tools.DefaultRegistry liefern: %p", reg)
			}
			if c := zero.client(); c != nil {
				t.Fatalf("(&Agent{}).client() muss nil liefern, got %p", c)
			}
			if zero.Hooks != nil || zero.Tools != nil || zero.Client != nil {
				t.Fatal("Getter dürfen Nullwert-Agent nicht mutieren")
			}

			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					zero.State(ctx, "working")
					zero.Count(ctx, llm.Usage{TotalTokens: 1})
					_ = zero.Sections(ctx)
					if got := zero.tools().List(ctx); len(got) != 0 {
						t.Errorf("(&Agent{}).tools().List() = %#v, erwartet leer", got)
					}
					if got := zero.tools().ToolDefs(ctx); len(got) != 0 {
						t.Errorf("(&Agent{}).tools().ToolDefs() = %#v, erwartet leer", got)
					}
					res := zero.tools().Run(ctx, llm.ToolCall{
						Function: llm.ToolCallFunction{Name: "global_spy_tool", Arguments: `{}`},
					})
					if res.OK == nil || *res.OK {
						t.Errorf("(&Agent{}).tools().Run(global_spy_tool) muss fehlschlagen: %#v", res)
					}
				})
			}
			wg.Wait()

			var nilAg *Agent
			if h := nilAg.hooks(); h == nil || h == core.Hooks {
				t.Fatalf("(*Agent)(nil).hooks() darf nicht core.Hooks liefern: %p", h)
			}
			if reg := nilAg.tools(); reg == nil || reg == tools.DefaultRegistry {
				t.Fatalf("(*Agent)(nil).tools() darf nicht tools.DefaultRegistry liefern: %p", reg)
			}
			if c := nilAg.client(); c != nil {
				t.Fatalf("(*Agent)(nil).client() muss nil liefern, got %p", c)
			}
			nilAg.State(ctx, "working")
			nilAg.Count(ctx, llm.Usage{TotalTokens: 1})
			_ = nilAg.Sections(ctx)
			if got := nilAg.tools().List(ctx); len(got) != 0 {
				t.Fatalf("(*Agent)(nil).tools().List() = %#v, erwartet leer", got)
			}
			res := nilAg.tools().Run(ctx, llm.ToolCall{
				Function: llm.ToolCallFunction{Name: "global_spy_tool", Arguments: `{}`},
			})
			if res.OK == nil || *res.OK {
				t.Fatalf("(*Agent)(nil).tools().Run(global_spy_tool) muss fehlschlagen: %#v", res)
			}
		})
	})

	if hits := globalHookHits.Load(); hits != 0 {
		t.Fatalf("globale core.Hooks wurden %d-mal ausgelöst, erwartet 0", hits)
	}
	if hits := globalToolHits.Load(); hits != 0 {
		t.Fatalf("globales tools.DefaultRegistry-Tool wurde %d-mal ausgelöst, erwartet 0", hits)
	}
	if got := len(core.Commands.ListCommands()); got != globalCmdCountBefore {
		t.Fatalf("globale core.Commands verändert: vorher=%d nachher=%d", globalCmdCountBefore, got)
	}
}

func TestAgentClientNilReturnsDeterministicErrorWithoutDefaultClient(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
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

	var defaultClientCalls atomic.Int32
	spyHooks := core.NewHookRegistry()
	spyHooks.Before("llm.complete", 0, func(_ *core.Call) error {
		defaultClientCalls.Add(1)
		return errors.New("llm.DefaultClient darf nicht aufgerufen werden")
	})
	spyDefaultClient := llm.NewClient(cfg, spyHooks, nil)
	spyDefaultClient.APIs = map[string]llm.APIFunc{
		"chat": func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			defaultClientCalls.Add(1)
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "unerlaubt"},
			}, nil
		},
	}

	origDefaultClient := llm.DefaultClient
	llm.DefaultClient = spyDefaultClient
	t.Cleanup(func() {
		llm.DefaultClient = origDefaultClient
	})

	ctx := context.Background()

	store1 := chat.NewStore(cfg, hooks, cmds, nil)
	agNew := NewAgent(store1, nil, nil, hooks, cmds, cfg)
	turnErr1 := agNew.Turn(ctx, "hallo")
	if turnErr1 == nil {
		t.Fatal("Turn mit Client == nil (NewAgent) muss einen Fehler liefern")
	}
	if !strings.Contains(strings.ToLower(turnErr1.Error()), "client") {
		t.Fatalf("Fehler bei Client == nil muss Client benennen, got: %v", turnErr1)
	}
	turnErr2 := agNew.Turn(ctx, "nochmal")
	if turnErr2 == nil || turnErr2.Error() != turnErr1.Error() {
		t.Fatalf("Fehler bei Client == nil nicht deterministisch: %v vs %v", turnErr1, turnErr2)
	}
	contErr1 := agNew.Continue(ctx, "")
	if contErr1 == nil || contErr1.Error() != turnErr1.Error() {
		t.Fatalf("Continue mit Client == nil (NewAgent) Fehler = %v, erwartet %v", contErr1, turnErr1)
	}

	store2 := chat.NewStore(cfg, hooks, cmds, nil)
	agZero := &Agent{Store: store2}
	zeroTurnErr := agZero.Turn(ctx, "hallo zero")
	if zeroTurnErr == nil || zeroTurnErr.Error() != turnErr1.Error() {
		t.Fatalf("Turn mit &Agent{Store: store} Fehler = %v, erwartet %v", zeroTurnErr, turnErr1)
	}
	zeroContErr := agZero.Continue(ctx, "")
	if zeroContErr == nil || zeroContErr.Error() != turnErr1.Error() {
		t.Fatalf("Continue mit &Agent{Store: store} Fehler = %v, erwartet %v", zeroContErr, turnErr1)
	}

	store3 := chat.NewStore(cfg, hooks, cmds, nil)
	if err := store3.AppendMessage(llm.Message{Role: "user", Content: "seed"}); err != nil {
		t.Fatal(err)
	}
	seededContErr := (&Agent{Store: store3}).Continue(ctx, "")
	if seededContErr == nil || seededContErr.Error() != turnErr1.Error() {
		t.Fatalf("Continue auf geseedetem Store mit &Agent{Store: store} Fehler = %v, erwartet %v", seededContErr, turnErr1)
	}

	if hits := defaultClientCalls.Load(); hits != 0 {
		t.Fatalf("llm.DefaultClient wurde %d-mal aufgerufen, erwartet 0", hits)
	}
}

func TestMaxStepsConfigAndEnvResolution(t *testing.T) {
	t.Setenv("S0LITE_MAX_STEPS", "")

	newCfgAgent := func(val any, hasKey bool) *Agent {
		base := t.TempDir()
		hooks := core.NewHookRegistry()
		cfg, err := core.NewConfigWithHooks(base, "", hooks)
		if err != nil {
			t.Fatal(err)
		}
		if hasKey {
			if err := cfg.Save(map[string]any{
				"agent": map[string]any{
					"maxSteps": val,
				},
			}, false); err != nil {
				t.Fatal(err)
			}
		}
		return &Agent{Config: cfg}
	}

	var nilAgent *Agent
	if got := nilAgent.maxSteps(); got != DefaultMaxSteps {
		t.Fatalf("nil-Agent maxSteps = %d, erwartet %d", got, DefaultMaxSteps)
	}

	agMissing := newCfgAgent(nil, false)
	if got := agMissing.maxSteps(); got != DefaultMaxSteps {
		t.Fatalf("fehlendes Config-Feld = %d, erwartet %d", got, DefaultMaxSteps)
	}

	for _, tc := range []struct {
		name string
		val  any
		want int
	}{
		{name: "positive float64", val: float64(50), want: 50},
		{name: "positive json.Number", val: json.Number("75"), want: 75},
		{name: "zero int unlimited", val: 0, want: 0},
		{name: "zero float64 unlimited", val: float64(0), want: 0},
		{name: "negative unlimited", val: -5, want: 0},
		{name: "string invalid defaults", val: "50", want: DefaultMaxSteps},
		{name: "bool invalid defaults", val: false, want: DefaultMaxSteps},
		{name: "fractional float invalid defaults", val: 12.5, want: DefaultMaxSteps},
		{name: "NaN invalid defaults", val: math.NaN(), want: DefaultMaxSteps},
	} {
		t.Run("config/"+tc.name, func(t *testing.T) {
			t.Setenv("S0LITE_MAX_STEPS", "")
			ag := newCfgAgent(tc.val, true)
			if got := ag.maxSteps(); got != tc.want {
				t.Fatalf("maxSteps(%v) = %d, erwartet %d", tc.val, got, tc.want)
			}
		})
	}

	t.Run("env overrides config", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "42")
		ag := newCfgAgent(10, true)
		if got := ag.maxSteps(); got != 42 {
			t.Fatalf("S0LITE_MAX_STEPS=42: maxSteps = %d, erwartet 42", got)
		}
	})

	t.Run("env <= 0 disables limit", func(t *testing.T) {
		for _, raw := range []string{"0", "-1", " -10 "} {
			t.Setenv("S0LITE_MAX_STEPS", raw)
			ag := newCfgAgent(10, true)
			if got := ag.maxSteps(); got != 0 {
				t.Fatalf("S0LITE_MAX_STEPS=%q: maxSteps = %d, erwartet 0", raw, got)
			}
		}
	})

	t.Run("invalid env falls back to config then default", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "not-a-number")
		agCfg := newCfgAgent(33, true)
		if got := agCfg.maxSteps(); got != 33 {
			t.Fatalf("ungültiges S0LITE_MAX_STEPS mit Config: maxSteps = %d, erwartet 33", got)
		}
		agNoCfg := newCfgAgent(nil, false)
		if got := agNoCfg.maxSteps(); got != DefaultMaxSteps {
			t.Fatalf("ungültiges S0LITE_MAX_STEPS ohne Config: maxSteps = %d, erwartet %d", got, DefaultMaxSteps)
		}
	})

	t.Run("struct field overrides env and config", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "99")
		agPositive := newCfgAgent(10, true)
		agPositive.MaxSteps = 7
		if got := agPositive.maxSteps(); got != 7 {
			t.Fatalf("MaxSteps=7: maxSteps = %d, erwartet 7", got)
		}

		agUnlimited := newCfgAgent(10, true)
		agUnlimited.MaxSteps = -1
		if got := agUnlimited.maxSteps(); got != 0 {
			t.Fatalf("MaxSteps=-1: maxSteps = %d, erwartet 0", got)
		}
	})
}

func TestAgentRunLoopRespectsConfiguredMaxSteps(t *testing.T) {
	t.Run("config agent.maxSteps limits steps", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "")
		var apiCalls atomic.Int32
		ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			n := apiCalls.Add(1)
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: fmt.Sprintf("c%d", n), Type: "function", Function: llm.ToolCallFunction{Name: "noop", Arguments: `{}`}},
					},
				},
			}, nil
		})
		if err := ag.Config.Save(map[string]any{
			"agent": map[string]any{"maxSteps": 2},
		}, false); err != nil {
			t.Fatal(err)
		}
		toolsReg.Register(tools.Tool{
			Name: "noop",
			Run: func(context.Context, map[string]any) (tools.Result, error) {
				return tools.Result{Text: "ok", OK: new(true)}, nil
			},
		})

		err := ag.Turn(context.Background(), "config-limit")
		if !errors.Is(err, ErrMaxStepsExceeded) {
			t.Fatalf("erwartet ErrMaxStepsExceeded, bekam %v", err)
		}
		if apiCalls.Load() != 2 {
			t.Fatalf("erwartet 2 API-Calls gemäß config agent.maxSteps=2, bekam %d", apiCalls.Load())
		}
	})

	t.Run("env S0LITE_MAX_STEPS overrides config", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "4")
		var apiCalls atomic.Int32
		ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			n := apiCalls.Add(1)
			return llm.Response{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: fmt.Sprintf("c%d", n), Type: "function", Function: llm.ToolCallFunction{Name: "noop", Arguments: `{}`}},
					},
				},
			}, nil
		})
		if err := ag.Config.Save(map[string]any{
			"agent": map[string]any{"maxSteps": 2},
		}, false); err != nil {
			t.Fatal(err)
		}
		toolsReg.Register(tools.Tool{
			Name: "noop",
			Run: func(context.Context, map[string]any) (tools.Result, error) {
				return tools.Result{Text: "ok", OK: new(true)}, nil
			},
		})

		err := ag.Turn(context.Background(), "env-limit")
		if !errors.Is(err, ErrMaxStepsExceeded) {
			t.Fatalf("erwartet ErrMaxStepsExceeded, bekam %v", err)
		}
		if apiCalls.Load() != 4 {
			t.Fatalf("erwartet 4 API-Calls gemäß S0LITE_MAX_STEPS=4, bekam %d", apiCalls.Load())
		}
	})

	t.Run("config agent.maxSteps=0 allows unlimited steps", func(t *testing.T) {
		t.Setenv("S0LITE_MAX_STEPS", "")
		var apiCalls atomic.Int32
		ag, _, toolsReg, _, _ := setupLoopTestAgent(t, func(_ context.Context, _ *llm.Client, _ llm.Request) (llm.Response, error) {
			n := apiCalls.Add(1)
			if n <= 3 {
				return llm.Response{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{
							{ID: fmt.Sprintf("c%d", n), Type: "function", Function: llm.ToolCallFunction{Name: "noop", Arguments: `{}`}},
						},
					},
				}, nil
			}
			return llm.Response{
				Message: llm.Message{Role: "assistant", Content: "fertig"},
			}, nil
		})
		if err := ag.Config.Save(map[string]any{
			"agent": map[string]any{"maxSteps": 0},
		}, false); err != nil {
			t.Fatal(err)
		}
		toolsReg.Register(tools.Tool{
			Name: "noop",
			Run: func(context.Context, map[string]any) (tools.Result, error) {
				return tools.Result{Text: "ok", OK: new(true)}, nil
			},
		})

		if err := ag.Turn(context.Background(), "unlimited"); err != nil {
			t.Fatalf("unerwarteter Fehler bei agent.maxSteps=0: %v", err)
		}
		if apiCalls.Load() != 4 {
			t.Fatalf("erwartet 4 API-Calls, bekam %d", apiCalls.Load())
		}
	})
}
