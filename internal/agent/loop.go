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
)

// ErrMaxStepsExceeded signalisiert das Erreichen der maximalen Schrittzahl im Agent-Loop.
var ErrMaxStepsExceeded = errors.New("Maximale Agent-Schrittzahl erreicht")

// Agent steuert den vollständigen Turn- und Tool-Ausführungszyklus ohne eigene UI-Logik.
type Agent struct {
	Store            *chat.Store
	Client           *llm.Client
	Tools            *tools.Registry
	Hooks            *core.HookRegistry
	Commands         *core.CommandRegistry
	Config           *core.Config
	MaxSteps         int // 0 = DefaultMaxSteps, <0 = unbegrenzt
	MaxParallelTools int // 0 = DefaultMaxParallelTools, <0 = unbegrenzt

	turnSem chan struct{}

	mu          sync.Mutex
	working     bool
	jobs        map[string]int
	idleCh      chan struct{}
	attachments []llm.ContentPart
	activeNotes []string
}

// NewAgent erzeugt einen konfigurierten Agent-Loop.
func NewAgent(
	store *chat.Store,
	client *llm.Client,
	toolsReg *tools.Registry,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	cfg *core.Config,
) *Agent {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if toolsReg == nil {
		toolsReg = tools.DefaultRegistry
	}
	if client == nil {
		client = llm.DefaultClient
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
	return core.Hooks
}

func (a *Agent) tools() *tools.Registry {
	if a != nil && a.Tools != nil {
		return a.Tools
	}
	return tools.DefaultRegistry
}

func (a *Agent) client() *llm.Client {
	if a != nil && a.Client != nil {
		return a.Client
	}
	return llm.DefaultClient
}

func (a *Agent) config() *core.Config {
	if a != nil && a.Config != nil {
		return a.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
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
		_, err := hooks.Invoke("agent.work", func(_ *core.Call) (any, error) {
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
			res, err := hooks.InvokeContext(ctx, "agent.ready", func(_ context.Context, _ *core.Call) (any, error) {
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
		cp = llm.ContentPart{Type: "text", Text: v}
	default:
		return fmt.Errorf("nicht unterstützter Attach-Typ %T", part)
	}

	res, err := a.hooks().InvokeContext(ctx, "agent.attach", func(_ context.Context, _ *core.Call) (any, error) {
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
		cp = llm.ContentPart{Type: "text", Text: out}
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

	res, err := a.hooks().InvokeContext(ctx, "agent.note", func(_ context.Context, _ *core.Call) (any, error) {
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
		_, _ = hooks.InvokeContext(ctx, "agent.state", nil, args...)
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
	_, err := a.hooks().InvokeContext(ctx, "agent.keep", func(_ context.Context, c *core.Call) (any, error) {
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
		_, _ = hooks.InvokeContext(ctx, "agent.count", nil, usage)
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
	_, err := a.hooks().InvokeContext(ctx, "agent.restart", func(_ context.Context, c *core.Call) (any, error) {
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

func (a *Agent) applyContentHook(ctx context.Context, text string) (string, error) {
	res, err := a.hooks().InvokeContext(ctx, "agent.content", func(_ context.Context, _ *core.Call) (any, error) {
		return text, nil
	}, text)
	if err != nil {
		return "", err
	}
	if s, ok := res.(string); ok {
		return s, nil
	}
	return text, nil
}

// Turn führt einen vollständigen Nutzernachrichten-Turn inklusive Opening/Renew,
// Stream-Lost-Retries (CUTS=3) und parallelen Tool-Calls aus.
func (a *Agent) Turn(ctx context.Context, text string) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}

	sem := a.ensureTurnSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	return a.Work("turn", func() error {
		_, err := a.hooks().InvokeContext(ctx, "agent.turn", func(turnCtx context.Context, c *core.Call) (any, error) {
			input := text
			if len(c.Args) > 0 {
				if s, ok := c.Args[0].(string); ok {
					input = s
				}
			}

			a.State(turnCtx, "working")
			defer a.State(context.Background(), "")

			if err := a.Store.AddInput(input); err != nil {
				return nil, err
			}
			if err := a.Store.AppendScrollback("in", input); err != nil {
				return nil, err
			}

			if len(a.Store.Messages()) == 0 {
				if err := a.Opening(turnCtx); err != nil {
					return nil, err
				}
			} else {
				if err := a.Renew(turnCtx); err != nil {
					return nil, err
				}
			}

			processed, err := a.applyContentHook(turnCtx, input)
			if err != nil {
				return nil, err
			}

			attached := a.drainAttachments()
			var userMsg llm.Message
			if len(attached) > 0 {
				parts := make([]llm.ContentPart, 0, len(attached)+1)
				parts = append(parts, attached...)
				parts = append(parts, llm.ContentPart{Type: "text", Text: processed})
				userMsg = llm.Message{Role: "user", Content: parts}
			} else {
				userMsg = llm.Message{Role: "user", Content: processed}
			}
			if err := a.Keep(turnCtx, userMsg); err != nil {
				return nil, err
			}

			return nil, a.runLoop(turnCtx)
		}, text)
		return err
	})
}

// Continue setzt die bestehende Konversation ohne neue Nutzernachricht fort (/continue, Hook agent.go_on).
func (a *Agent) Continue(ctx context.Context, args string) error {
	if a == nil || a.Store == nil {
		return errors.New("Agent oder Store darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sem := a.ensureTurnSem()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	return a.Work("continue", func() error {
		_, err := a.hooks().InvokeContext(ctx, "agent.turn", func(turnCtx context.Context, _ *core.Call) (any, error) {
			a.State(turnCtx, "working")
			defer a.State(context.Background(), "")

			msgs := a.Store.Messages()
			if len(msgs) == 0 {
				return nil, nil
			}
			if err := a.Renew(turnCtx); err != nil {
				return nil, err
			}
			if err := a.repairDanglingToolCalls(turnCtx, msgs); err != nil {
				return nil, err
			}
			if attached := a.drainAttachments(); len(attached) > 0 {
				if err := a.Keep(turnCtx, llm.Message{Role: "user", Content: attached}); err != nil {
					return nil, err
				}
			}

			return nil, a.runLoop(turnCtx)
		}, args)
		return err
	})
}

func (a *Agent) repairDanglingToolCalls(ctx context.Context, msgs []llm.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	lastAssistantIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			lastAssistantIdx = i
			break
		}
		if msgs[i].Role == "user" || msgs[i].Role == "system" {
			break
		}
	}
	if lastAssistantIdx < 0 || len(msgs[lastAssistantIdx].ToolCalls) == 0 {
		return nil
	}

	answered := make(map[string]bool)
	for i := lastAssistantIdx + 1; i < len(msgs); i++ {
		if msgs[i].Role == "tool" && msgs[i].ToolCallID != "" {
			answered[msgs[i].ToolCallID] = true
		}
	}
	for _, tc := range msgs[lastAssistantIdx].ToolCalls {
		if answered[tc.ID] {
			continue
		}
		if err := a.Keep(ctx, llm.Message{
			Role:       "tool",
			ToolCallID: tc.ID,
			Name:       tc.Function.Name,
			Content:    tools.InterruptedMessage,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) maxSteps() int {
	if a == nil || a.MaxSteps == 0 {
		return DefaultMaxSteps
	}
	if a.MaxSteps < 0 {
		return 0
	}
	return a.MaxSteps
}

func (a *Agent) maxParallelTools() int {
	if a == nil || a.MaxParallelTools == 0 {
		return DefaultMaxParallelTools
	}
	if a.MaxParallelTools < 0 {
		return 0
	}
	return a.MaxParallelTools
}

func (a *Agent) runLoop(ctx context.Context) error {
	maxSteps := a.maxSteps()
	for step := 0; ; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if maxSteps > 0 && step >= maxSteps {
			return fmt.Errorf("%w (%d)", ErrMaxStepsExceeded, maxSteps)
		}
		a.State(ctx, "thinking")

		toolDefs := a.tools().ToolDefs(ctx)
		msgs := a.Store.Messages()

		var (
			resp        llm.Response
			completeErr error
			streamed    strings.Builder
		)

		for cuts := 0; ; cuts++ {
			streamed.Reset()
			req := llm.Request{
				Messages: msgs,
				Tools:    toolDefs,
				OnText: func(chunk string) {
					streamed.WriteString(chunk)
					_, _ = a.hooks().InvokeContext(ctx, "agent.stream", nil, chunk)
				},
			}
			resp, completeErr = a.client().Complete(ctx, req)
			if completeErr == nil {
				break
			}
			if errors.Is(completeErr, llm.ErrStreamLost) {
				if cuts < CUTS {
					a.State(ctx, "retry", cuts+1, CUTS)
					continue
				}
				return completeErr
			}
			if errors.Is(completeErr, context.Canceled) || ctx.Err() != nil {
				cancelErr := completeErr
				if ctx.Err() != nil {
					cancelErr = ctx.Err()
				}
				if partial := streamed.String(); partial != "" {
					if appendErr := a.Keep(context.Background(), llm.Message{
						Role:    "assistant",
						Content: partial,
					}); appendErr != nil {
						return fmt.Errorf("Teilantwort speichern fehlgeschlagen (nach Abbruch: %v): %w", cancelErr, appendErr)
					}
					_, _ = a.hooks().InvokeContext(context.Background(), "agent.say", nil, partial)
				}
				return cancelErr
			}
			return completeErr
		}

		assistantMsg := resp.Message
		if assistantMsg.Role == "" {
			assistantMsg.Role = "assistant"
		}
		if sayText := assistantMsg.Text(); sayText != "" {
			_, _ = a.hooks().InvokeContext(ctx, "agent.say", nil, sayText)
		}
		if err := a.Keep(ctx, assistantMsg); err != nil {
			return err
		}
		a.Count(ctx, resp.Usage)

		hasToolCalls := len(assistantMsg.ToolCalls) > 0
		if hasToolCalls {
			a.State(ctx, "tools")
			a.clearNotes()

			calls := assistantMsg.ToolCalls
			if hooks := a.hooks(); hooks != nil {
				_, _ = hooks.InvokeContext(ctx, "tools.group", nil, len(calls))
			}
			results := make([]tools.Result, len(calls))
			maxPar := a.maxParallelTools()
			var sem chan struct{}
			if maxPar > 0 && len(calls) > maxPar {
				sem = make(chan struct{}, maxPar)
			}
			var wg sync.WaitGroup
			for i, tc := range calls {
				if sem != nil {
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						results[i] = tools.Result{Text: tools.InterruptedMessage}
						continue
					}
				}
				wg.Add(1)
				go func(idx int, call llm.ToolCall) {
					defer wg.Done()
					if sem != nil {
						defer func() { <-sem }()
					}
					results[idx] = a.tools().Run(ctx, call)
				}(i, tc)
			}
			wg.Wait()

			notes := a.consumeNotes()
			noteText := strings.Join(notes, "\n")

			for i, tc := range calls {
				res := results[i]
				if ctx.Err() != nil && !strings.Contains(res.Text, tools.InterruptedMessage) {
					if res.Text == "" {
						res.Text = tools.InterruptedMessage
					} else {
						res.Text = strings.TrimRight(res.Text, "\n") + "\n" + tools.InterruptedMessage
					}
				}
				if noteText != "" {
					if res.Text == "" {
						res.Text = noteText
					} else {
						res.Text = strings.TrimRight(res.Text, "\n") + "\n" + noteText
					}
				}
				toolMsg := llm.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    res.Text,
				}
				if err := a.Keep(ctx, toolMsg); err != nil {
					return err
				}
			}

			if err := ctx.Err(); err != nil {
				return err
			}
		}

		var injected []string
		moreRes, moreErr := a.hooks().InvokeContext(ctx, "agent.more", func(_ context.Context, _ *core.Call) (any, error) {
			return len(injected) > 0, nil
		}, &injected, assistantMsg.ToolCalls)
		if moreErr != nil {
			return moreErr
		}
		if extraList, ok := moreRes.([]string); ok && len(extraList) > 0 {
			injected = append(injected, extraList...)
		}
		continued := hasToolCalls
		if len(injected) > 0 {
			for _, m := range injected {
				if strings.TrimSpace(m) == "" {
					continue
				}
				if err := a.Keep(ctx, llm.Message{Role: "user", Content: m}); err != nil {
					return err
				}
				continued = true
			}
		}
		if attached := a.drainAttachments(); len(attached) > 0 {
			if err := a.Keep(ctx, llm.Message{Role: "user", Content: attached}); err != nil {
				return err
			}
			continued = true
		}
		if continued {
			continue
		}
		return nil
	}
}

func (a *Agent) runContinueCommand(ctx context.Context, args string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := a.hooks().InvokeContext(ctx, "agent.go_on", func(goCtx context.Context, c *core.Call) (any, error) {
		reason := args
		if len(c.Args) > 0 {
			if s, ok := c.Args[0].(string); ok {
				reason = s
			}
		}
		return nil, a.Continue(goCtx, reason)
	}, args)
	if err != nil {
		return 1, err
	}
	if code, ok := res.(int); ok {
		return code, nil
	}
	return 0, nil
}

func (a *Agent) continueCommand() core.Command {
	return core.Command{
		Name:        "continue",
		Description: "Setzt die Konversation ohne neue Nutzernachricht fort",
		Run:         a.runContinueCommand,
	}
}

// RegisterHooks registriert agent.ready und agent.acquire_idle für atomare Idle/Ready-Serialisierung.
func (a *Agent) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("agent.ready", -10, a.onAgentReady)
	hooks.Before("agent.acquire_idle", -10, a.onAgentAcquireIdle)
}

// RegisterCommands registriert /continue in cmds.
func (a *Agent) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(a.continueCommand())
}

// Register registriert Hooks und Commands des Agent-Loops.
func (a *Agent) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	a.RegisterHooks(hooks)
	a.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte agent-Plugin für die PluginRegistry.
func (a *Agent) Plugin() core.Plugin {
	return core.Plugin{
		Name: "agent",
		Meta: core.PluginMeta{
			Description: "Agent-Loop, System-Prompt-Sections und /continue",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("agent.ready", -10, a.onAgentReady)
			reg.Before("agent.acquire_idle", -10, a.onAgentAcquireIdle)
			reg.RegisterCommand(a.continueCommand())
		},
	}
}
