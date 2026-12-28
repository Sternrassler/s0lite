package agent

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

// CUTS ist die maximale Anzahl aufeinanderfolgender Wiederholungen bei llm.ErrStreamLost.
const (
	CUTS = 3
	// DefaultMaxSteps begrenzt die maximale Anzahl Loop-Iterationen pro Turn (NFR-B3).
	DefaultMaxSteps = 200
	// DefaultMaxParallelTools begrenzt die maximale Anzahl gleichzeitiger Tool-Goroutinen (NFR-B3).
	DefaultMaxParallelTools = 16
	// DefaultMaxRepeatedToolErrors begrenzt identische aufeinanderfolgende Tool-Fehlaufrufe pro Turn (D3).
	DefaultMaxRepeatedToolErrors = 3
)

// ErrMaxStepsExceeded signalisiert das Erreichen der maximalen Schrittzahl im Agent-Loop.
var ErrMaxStepsExceeded = errors.New("Maximale Agent-Schrittzahl erreicht")

// ErrRepeatedToolCallLoop signalisiert den Abbruch nach wiederholten identischen Tool-Fehlaufrufen trotz Kurzschluss.
var ErrRepeatedToolCallLoop = errors.New("Wiederholte identische Tool-Fehlaufrufe abgebrochen")

// Agent steuert den vollständigen Turn- und Tool-Ausführungszyklus ohne eigene UI-Logik.
type Agent struct {
	Store                 *chat.Store
	Client                *llm.Client
	Tools                 *tools.Registry
	Hooks                 *core.HookRegistry
	Commands              *core.CommandRegistry
	Config                *core.Config
	MaxSteps              int // 0 = Env/Config/DefaultMaxSteps, <0 = unbegrenzt
	MaxParallelTools      int // 0 = DefaultMaxParallelTools, <0 = unbegrenzt
	MaxRepeatedToolErrors int // 0 = Config/DefaultMaxRepeatedToolErrors, <0 = deaktiviert

	turnSem chan struct{}

	mu          sync.Mutex
	working     bool
	jobs        map[string]int
	idleCh      chan struct{}
	attachments []llm.ContentPart
	activeNotes []string
}

// NewAgent erzeugt einen konfigurierten Agent-Loop.
// Fehlende Registries (hooks, cmds, toolsReg) werden als frische isolierte Instanzen
// initialisiert; client bleibt nil, wenn nil übergeben wird.
func NewAgent(
	store *chat.Store,
	client *llm.Client,
	toolsReg *tools.Registry,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	cfg *core.Config,
) *Agent {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if cmds == nil {
		cmds = core.NewCommandRegistry()
	}
	if toolsReg == nil {
		toolsReg = tools.NewRegistry(hooks)
	}
	return &Agent{
		Store:    store,
		Client:   client,
		Tools:    toolsReg,
		Hooks:    hooks,
		Commands: cmds,
		Config:   cfg,
		turnSem:  make(chan struct{}, 1),
		jobs:     make(map[string]int),
	}
}

func (a *Agent) hooks() *core.HookRegistry {
	if a != nil && a.Hooks != nil {
		return a.Hooks
	}
	return core.NewHookRegistry()
}

func (a *Agent) tools() *tools.Registry {
	if a != nil && a.Tools != nil {
		return a.Tools
	}
	return tools.NewRegistry(a.hooks())
}

func (a *Agent) client() *llm.Client {
	if a != nil && a.Client != nil {
		return a.Client
	}
	return nil
}

func (a *Agent) config() *core.Config {
	if a == nil {
		return core.ResolveConfig(nil, nil)
	}
	return core.ResolveConfig(a.Config, nil)
}

func (a *Agent) ensureTurnSem() chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turnSem == nil {
		a.turnSem = make(chan struct{}, 1)
	}
	return a.turnSem
}

// Idle meldet, ob aktuell kein Work-Job (Turn/Continue) läuft.
func (a *Agent) Idle() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.working
}

func runWorkFuncSafely(fn func() error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic in agent.work: %v\n%s", rec, debug.Stack())
		}
	}()
	return fn()
}

// Work führt fn innerhalb eines benannten Work-Trackers aus und aktualisiert den Idle-Zustand.
func (a *Agent) Work(job string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if strings.TrimSpace(job) == "" {
		job = "work"
	}

	a.mu.Lock()
	if a.jobs == nil {
		a.jobs = make(map[string]int)
	}
	a.jobs[job]++
	if !a.working {
		a.working = true
		a.idleCh = make(chan struct{})
	}
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		if a.jobs[job] > 1 {
			a.jobs[job]--
		} else {
			delete(a.jobs, job)
		}
		if len(a.jobs) == 0 {
			a.working = false
			if a.idleCh != nil {
				close(a.idleCh)
				a.idleCh = nil
			}
		}
		a.mu.Unlock()
	}()

	if hooks := a.hooks(); hooks != nil {
		_, err := hooks.Invoke(core.HookAgentWork, func(_ *core.Call) (any, error) {
			return nil, runWorkFuncSafely(fn)
		}, job)
		return err
	}
	return runWorkFuncSafely(fn)
}

// Ready wartet, bis der Agent idle ist und der Hook agent.ready true liefert.
func (a *Agent) Ready(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		a.mu.Lock()
		busy := a.working
		waitCh := a.idleCh
		a.mu.Unlock()

		if busy && waitCh != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-waitCh:
				continue
			}
		}

		ready := true
		if hooks := a.hooks(); hooks != nil {
			res, err := hooks.InvokeContext(ctx, core.HookAgentReady, func(_ context.Context, _ *core.Call) (any, error) {
				return a.Idle(), nil
			})
			if err != nil {
				return err
			}
			if b, ok := res.(bool); ok {
				ready = b
			}
		}
		if ready && a.Idle() {
			return nil
		}

		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (a *Agent) onAgentReady(call *core.Call) error {
	if call == nil {
		return nil
	}
	if !a.Idle() {
		call.SetResult(false)
	}
	return nil
}

// TryLockIdle reserviert den Agenten atomar, sofern aktuell kein Turn/Continue/Work läuft.
// Während die Reservierung aktiv ist, blockieren konkurrierende Turn-/Continue-Aufrufe
// an turnSem und Idle() liefert false, bis release aufgerufen wird.
func (a *Agent) TryLockIdle() (func(), bool) {
	if a == nil {
		return func() {}, true
	}
	sem := a.ensureTurnSem()
	select {
	case sem <- struct{}{}:
	default:
		return nil, false
	}

	a.mu.Lock()
	if a.working {
		a.mu.Unlock()
		<-sem
		return nil, false
	}
	if a.jobs == nil {
		a.jobs = make(map[string]int)
	}
	a.jobs["switch"]++
	a.working = true
	a.idleCh = make(chan struct{})
	a.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			if a.jobs["switch"] > 1 {
				a.jobs["switch"]--
			} else {
				delete(a.jobs, "switch")
			}
			if len(a.jobs) == 0 {
				a.working = false
				if a.idleCh != nil {
					close(a.idleCh)
					a.idleCh = nil
				}
			}
			a.mu.Unlock()
			<-sem
		})
	}, true
}

func (a *Agent) onAgentAcquireIdle(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	if b, ok := call.Result.(bool); ok && !b {
		return nil
	}
	if fn, ok := call.Result.(func()); ok && fn != nil {
		return nil
	}
	release, ok := a.TryLockIdle()
	if !ok {
		call.SetResult(false)
		return nil
	}
	call.SetResult(release)
	return nil
}

// Attach reiht einen Nachrichtenbestandteil (string oder llm.ContentPart) über den Hook
// agent.attach für die nächste Nutzernachricht ein.
func (a *Agent) Attach(ctx context.Context, part any) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var cp llm.ContentPart
	switch v := part.(type) {
	case llm.ContentPart:
		cp = v
	case *llm.ContentPart:
		if v == nil {
			return nil
		}
		cp = *v
	case string:
		cp = llm.ContentPart{Type: llm.ContentTypeText, Text: v}
	default:
		return fmt.Errorf("nicht unterstützter Attach-Typ %T", part)
	}

	res, err := a.hooks().InvokeContext(ctx, core.HookAgentAttach, func(_ context.Context, _ *core.Call) (any, error) {
		return cp, nil
	}, cp)
	if err != nil {
		return err
	}
	if res == nil {
		return nil
	}
	switch out := res.(type) {
	case llm.ContentPart:
		cp = out
	case *llm.ContentPart:
		if out == nil {
			return nil
		}
		cp = *out
	case string:
		cp = llm.ContentPart{Type: llm.ContentTypeText, Text: out}
	}

	a.mu.Lock()
	a.attachments = append(a.attachments, cp)
	a.mu.Unlock()
	return nil
}

func (a *Agent) drainAttachments() []llm.ContentPart {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.attachments) == 0 {
		return nil
	}
	out := make([]llm.ContentPart, len(a.attachments))
	copy(out, a.attachments)
	a.attachments = nil
	return out
}

// AttachmentsSnapshot liefert eine Kopie der aktuell vorgemerkten Attachments.
func (a *Agent) AttachmentsSnapshot() []llm.ContentPart {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]llm.ContentPart, len(a.attachments))
	copy(out, a.attachments)
	return out
}

// Note emittiert den Hook agent.note und hängt die Notiz an laufende Tool-Calls an.
func (a *Agent) Note(ctx context.Context, cmd, result string) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	defaultNote := strings.TrimSpace(result)
	if cmd != "" && defaultNote != "" {
		defaultNote = fmt.Sprintf("[%s] %s", cmd, defaultNote)
	} else if cmd != "" {
		defaultNote = fmt.Sprintf("[%s]", cmd)
	}

	res, err := a.hooks().InvokeContext(ctx, core.HookAgentNote, func(_ context.Context, _ *core.Call) (any, error) {
		return defaultNote, nil
	}, cmd, result)
	if err != nil {
		return err
	}

	note := defaultNote
	if s, ok := res.(string); ok {
		note = s
	}
	if strings.TrimSpace(note) == "" {
		return nil
	}

	a.mu.Lock()
	a.activeNotes = append(a.activeNotes, note)
	a.mu.Unlock()
	return nil
}

func (a *Agent) clearNotes() {
	a.mu.Lock()
	a.activeNotes = nil
	a.mu.Unlock()
}

func (a *Agent) consumeNotes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.activeNotes) == 0 {
		return nil
	}
	out := append([]string(nil), a.activeNotes...)
	a.activeNotes = nil
	return out
}

// State emittiert den Hook agent.state zur Statussignalisierung (z. B. "working", "thinking", "tools", "Compacting", "").
func (a *Agent) State(ctx context.Context, state string, extra ...any) {
	if a == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if hooks := a.hooks(); hooks != nil {
		args := make([]any, 0, 1+len(extra))
		args = append(args, state)
		args = append(args, extra...)
		_, _ = hooks.InvokeContext(ctx, core.HookAgentState, nil, args...)
	}
}

// Keep hängt Nachrichten über den Hook agent.keep an den Chat-Store an.
func (a *Agent) Keep(ctx context.Context, msgs ...llm.Message) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if len(msgs) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := a.hooks().InvokeContext(ctx, core.HookAgentKeep, func(_ context.Context, c *core.Call) (any, error) {
		toKeep := msgs
		if len(c.Args) > 0 {
			switch passed := c.Args[0].(type) {
			case []llm.Message:
				toKeep = passed
			case llm.Message:
				toKeep = []llm.Message{passed}
			}
		}
		if len(toKeep) == 0 {
			return toKeep, nil
		}
		if err := a.Store.AppendMessage(toKeep...); err != nil {
			return nil, err
		}
		return toKeep, nil
	}, msgs)
	return err
}

// Count emittiert den Hook agent.count zur Erfassung der Token-Nutzung.
func (a *Agent) Count(ctx context.Context, usage llm.Usage) {
	if a == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if hooks := a.hooks(); hooks != nil {
		_, _ = hooks.InvokeContext(ctx, core.HookAgentCount, nil, usage)
	}
}

// Restart archiviert den bisherigen Verlauf über Store.Restart (messages.<n>.jsonl)
// und ersetzt die Nachrichtenliste atomar über den Hook agent.restart.
func (a *Agent) Restart(ctx context.Context, msgs []llm.Message) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := a.hooks().InvokeContext(ctx, core.HookAgentRestart, func(_ context.Context, c *core.Call) (any, error) {
		nextMsgs := msgs
		if len(c.Args) > 0 {
			if passed, ok := c.Args[0].([]llm.Message); ok {
				nextMsgs = passed
			}
		}
		if err := a.Store.Restart(nextMsgs); err != nil {
			return nil, err
		}
		return nextMsgs, nil
	}, msgs)
	return err
}
