package goal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

const (
	// PluginName ist der kanonische Name des gebündelten Goal-Plugins.
	PluginName = "s0lite/goal"
	// DefaultLimit ist das Standard-Rundenlimit für automatische Zielrunden.
	DefaultLimit = 50
	// STALLED ist die maximale Anzahl aufeinanderfolgender Runden ohne Tool-Aufruf.
	STALLED = 2

	// StateActive kennzeichnet ein aktives Gesprächsziel.
	StateActive = "active"
	// StatePaused kennzeichnet ein pausiertes Gesprächsziel.
	StatePaused = "paused"
	// StateFinished kennzeichnet ein abgeschlossenes Gesprächsziel.
	StateFinished = "finished"
	// StateFailed kennzeichnet ein fehlgeschlagenes Gesprächsziel.
	StateFailed = "failed"

	defaultBusyWaitTimeout = 30 * time.Second
	maxStatusWidth         = 32
)

// Goal repräsentiert das persistierte Gesprächsziel in chat.meta["goal"].
type Goal struct {
	Text  string `json:"text"`
	State string `json:"state"`
}

type asyncGoalTask struct {
	cancel  context.CancelFunc
	done    chan struct{}
	running bool
}

// Extension verwaltet dauerhafte Gesprächsziele (/goal), automatische Folgerunden
// nach agent.turn, Stall-/Limit-/Abbruch-Pausen sowie das Statusline-Item "goal".
type Extension struct {
	Config          *core.Config
	Hooks           *core.HookRegistry
	Kernel          *core.Kernel
	Store           *chat.Store
	Agent           *agent.Agent
	Input           *extensions.InputExtension
	Wait            *extensions.WaitExtension
	Steer           *extensions.SteerExtension
	UI              *core.UI
	BusyWaitTimeout time.Duration
	waitIdleHook    func()
	TriggerFunc     func(ctx context.Context, prompt string) error

	opMu        sync.Mutex
	runRoundMu  sync.Mutex
	mu          sync.Mutex
	round       int
	stalled     int
	inTurn      bool
	turnHadTool bool
	goalGen     uint64
	turnGen     uint64
	stopped     bool
	activeTasks map[*asyncGoalTask]struct{}
	pendingTask *asyncGoalTask
	bgWG        sync.WaitGroup
}

// NewExtension erzeugt eine konfigurierte Goal-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ag *agent.Agent,
	inp *extensions.InputExtension,
	wait *extensions.WaitExtension,
	steer *extensions.SteerExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config: cfg,
		Hooks:  hooks,
		Kernel: kernel,
		Store:  store,
		Agent:  ag,
		Input:  inp,
		Wait:   wait,
		Steer:  steer,
		UI:     ui,
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) config() *core.Config {
	if e != nil && e.Config != nil {
		return e.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

// Stop bricht alle ausstehenden oder laufenden Hintergrund-Runden ab und wartet auf deren Ende.
func (e *Extension) Stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = true
	task := e.pendingTask
	e.pendingTask = nil
	var cancels []context.CancelFunc
	if task != nil && task.cancel != nil {
		cancels = append(cancels, task.cancel)
	}
	for t := range e.activeTasks {
		if t != nil && t.cancel != nil {
			cancels = append(cancels, t.cancel)
		}
	}
	e.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	e.bgWG.Wait()
}

// cancelPendingAsync bricht nur noch nicht gestartete Folgerunden ab, sodass eine
// bereits laufende Goal-Runde bei /goal pause|finish|fail sauber zu Ende berichten kann.
func (e *Extension) cancelPendingAsync() {
	if e == nil {
		return
	}
	e.mu.Lock()
	task := e.pendingTask
	if task != nil && !task.running {
		e.pendingTask = nil
	} else {
		task = nil
	}
	e.mu.Unlock()
	if task != nil && task.cancel != nil {
		task.cancel()
	}
}

// Goal liest das aktuelle Gesprächsziel aus chat.meta["goal"].
func (e *Extension) Goal() (Goal, bool) {
	if e == nil || e.Store == nil {
		return Goal{}, false
	}
	meta := e.Store.Meta()
	raw, ok := meta["goal"]
	if !ok || raw == nil {
		return Goal{}, false
	}
	switch v := raw.(type) {
	case Goal:
		if strings.TrimSpace(v.Text) == "" {
			return Goal{}, false
		}
		if v.State == "" {
			v.State = StateActive
		}
		return v, true
	case map[string]any:
		text, _ := v["text"].(string)
		state, _ := v["state"].(string)
		if strings.TrimSpace(text) == "" {
			return Goal{}, false
		}
		if state == "" {
			state = StateActive
		}
		return Goal{Text: text, State: state}, true
	case map[string]string:
		text := v["text"]
		state := v["state"]
		if strings.TrimSpace(text) == "" {
			return Goal{}, false
		}
		if state == "" {
			state = StateActive
		}
		return Goal{Text: text, State: state}, true
	default:
		return Goal{}, false
	}
}

func (e *Extension) saveGoal(g Goal) error {
	if e == nil || e.Store == nil {
		return errors.New("kein aktiver Chat-Store verfügbar")
	}
	return e.Store.Update("goal", map[string]any{
		"text":  g.Text,
		"state": g.State,
	})
}

// Limit liefert das konfigurierte Rundenlimit (goal.limit) mit Standardwert 50.
func (e *Extension) Limit() int {
	cfg := e.config()
	if cfg == nil {
		return DefaultLimit
	}
	for _, lookup := range [][]string{{"goal", "limit"}, {"goal.limit"}} {
		if val, ok := cfg.Get(lookup...); ok {
			if n, valid := parsePositiveInt(val); valid {
				return n
			}
		}
	}
	return DefaultLimit
}

func parsePositiveInt(v any) (int, bool) {
	switch val := v.(type) {
	case int:
		return val, val > 0
	case int64:
		if val <= 0 || val > int64(math.MaxInt) {
			return 0, false
		}
		return int(val), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 || val > float64(math.MaxInt) {
			return 0, false
		}
		return int(math.Round(val)), true
	case json.Number:
		if n, err := val.Int64(); err == nil && n > 0 && n <= int64(math.MaxInt) {
			return int(n), true
		}
		return 0, false
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(val))
		return n, err == nil && n > 0
	default:
		return 0, false
	}
}

func (e *Extension) busyWaitTimeout() time.Duration {
	if e != nil && e.BusyWaitTimeout > 0 {
		return e.BusyWaitTimeout
	}
	if cfg := e.config(); cfg != nil {
		for _, lookup := range [][]string{{"goal", "busy_wait_timeout"}, {"goal", "busyWaitTimeout"}, {"goal.busy_wait_timeout"}} {
			if val, ok := cfg.Get(lookup...); ok {
				switch v := val.(type) {
				case string:
					if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
						return d
					}
					if secs, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && secs > 0 {
						return time.Duration(secs * float64(time.Second))
					}
				case float64:
					if v > 0 {
						return time.Duration(v * float64(time.Second))
					}
				case int:
					if v > 0 {
						return time.Duration(v) * time.Second
					}
				}
			}
		}
	}
	return defaultBusyWaitTimeout
}

func (e *Extension) loadGoalPrompt(goalText string) string {
	tmpl := ""
	if cfg := e.config(); cfg != nil {
		if content, err := cfg.Prompt("goal"); err == nil && strings.TrimSpace(content) != "" {
			tmpl = content
		}
	}
	if tmpl == "" {
		if content, err := core.Prompt("goal"); err == nil && strings.TrimSpace(content) != "" {
			tmpl = content
		}
	}
	if tmpl == "" {
		if raw, err := assets.FS.ReadFile("prompts/goal.md"); err == nil && strings.TrimSpace(string(raw)) != "" {
			tmpl = string(raw)
		}
	}
	if tmpl == "" {
		tmpl = "Go on working toward this goal:\n\n<goal>\n{goal}\n</goal>"
	}
	return strings.ReplaceAll(strings.TrimRight(tmpl, "\r\n"), "{goal}", goalText)
}

func (e *Extension) deferReason() string {
	if e.Wait != nil && e.Wait.Active() {
		return "Wait-Timer aktiv"
	}
	if e.Steer != nil {
		if len(e.Steer.Waiting()) > 0 {
			return "Steer-Warteschlange nicht leer"
		}
		if len(e.Steer.Queued()) > 0 {
			return "Follow-up-Warteschlange nicht leer"
		}
		if e.Steer.Paused() {
			return "Turn pausiert"
		}
	}
	return ""
}

func (e *Extension) pauseGoalIfGen(reason string, gen uint64) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	e.mu.Lock()
	if e.goalGen != gen {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	e.pauseGoalWithReason(reason)
}

func (e *Extension) pauseGoalWithReason(reason string) {
	if g, ok := e.Goal(); ok && g.State == StateActive {
		g.State = StatePaused
		_ = e.saveGoal(g)
	}
	e.mu.Lock()
	e.round = 0
	e.stalled = 0
	e.mu.Unlock()
	e.ui().Write(fmt.Sprintf("Ziel pausiert: %s\n", core.SanitizeTerminalText(reason)), core.WriteOptions{Color: "warning"})
}

func (e *Extension) onBeforeTurn(_ *core.Call) error {
	e.mu.Lock()
	e.inTurn = true
	e.turnHadTool = false
	e.turnGen = e.goalGen
	e.mu.Unlock()
	return nil
}

func (e *Extension) onToolsStart(_ *core.Call) error {
	e.mu.Lock()
	if e.inTurn {
		e.turnHadTool = true
	}
	e.mu.Unlock()
	return nil
}

func (e *Extension) onChatReset(_ *core.Call) error {
	e.cancelPendingAsync()
	e.mu.Lock()
	e.round = 0
	e.stalled = 0
	e.inTurn = false
	e.turnHadTool = false
	e.goalGen++
	e.mu.Unlock()
	return nil
}

func (e *Extension) onAfterTurn(call *core.Call) error {
	e.mu.Lock()
	hadTool := e.turnHadTool
	turnGen := e.turnGen
	goalGen := e.goalGen
	e.inTurn = false
	e.turnHadTool = false
	e.mu.Unlock()

	if turnGen != goalGen {
		return nil
	}

	g, ok := e.Goal()
	if !ok || g.State != StateActive {
		e.mu.Lock()
		e.round = 0
		e.stalled = 0
		e.mu.Unlock()
		return nil
	}

	if call != nil && call.Err != nil {
		reason := call.Err.Error()
		switch {
		case errors.Is(call.Err, context.Canceled) || core.IsTurnCanceled(call.Err):
			reason = "Turn abgebrochen"
		case errors.Is(call.Err, extensions.ErrPaused):
			reason = "Turn pausiert"
		}
		e.pauseGoalIfGen(reason, turnGen)
		return nil
	}

	if reason := e.deferReason(); reason != "" {
		e.ui().Write(fmt.Sprintf("Ziel zurückgestellt: %s\n", core.SanitizeTerminalText(reason)), core.WriteOptions{Color: "muted"})
		return nil
	}

	e.mu.Lock()
	if e.goalGen != turnGen {
		e.mu.Unlock()
		return nil
	}
	if !hadTool {
		e.stalled++
	} else {
		e.stalled = 0
	}
	stalledCount := e.stalled
	curRound := e.round
	e.mu.Unlock()

	if stalledCount >= STALLED {
		e.pauseGoalIfGen(fmt.Sprintf("%d aufeinanderfolgende Runden ohne Tool-Aufruf", STALLED), turnGen)
		return nil
	}

	limit := e.Limit()
	if curRound >= limit {
		e.pauseGoalIfGen(fmt.Sprintf("Rundenlimit %d erreicht", limit), turnGen)
		return nil
	}

	e.launchGoalRoundForGen(curRound+1, g.Text, turnGen)
	return nil
}

func (e *Extension) waitForIdle(ctx context.Context) error {
	deadline := time.Now().Add(e.busyWaitTimeout())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.Agent != nil {
			rem := time.Until(deadline)
			if rem <= 0 {
				return errors.New("Zeitüberschreitung beim Warten auf aktiven Turn")
			}
			waitCtx, cancel := context.WithTimeout(ctx, rem)
			err := e.Agent.Ready(waitCtx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return errors.New("Zeitüberschreitung beim Warten auf aktiven Turn")
			}
		}
		if e.Kernel == nil || !e.Kernel.Busy() {
			return nil
		}
		if e.waitIdleHook != nil {
			e.waitIdleHook()
		}
		if time.Now().After(deadline) {
			return errors.New("Zeitüberschreitung beim Warten auf aktiven Turn")
		}
		t := time.NewTimer(15 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (e *Extension) runRoundTurn(ctx context.Context, prompt string) error {
	if e.TriggerFunc != nil {
		return e.TriggerFunc(ctx, prompt)
	}
	if e.Agent != nil {
		if e.Kernel != nil {
			return e.Kernel.WithTurn(ctx, func(turnCtx context.Context) error {
				return e.Agent.Turn(turnCtx, prompt)
			})
		}
		return e.Agent.Turn(ctx, prompt)
	}
	if e.Kernel != nil {
		return e.Kernel.Handle(ctx, prompt)
	}
	return nil
}

func (e *Extension) launchGoalRoundForGen(nextRound int, goalText string, gen uint64) {
	asyncCtx, cancel := context.WithCancel(context.Background())
	task := &asyncGoalTask{
		cancel: cancel,
		done:   make(chan struct{}),
	}

	e.mu.Lock()
	if e.stopped || e.goalGen != gen {
		e.mu.Unlock()
		cancel()
		return
	}
	prev := e.pendingTask
	if prev != nil && !prev.running {
		e.pendingTask = nil
	}
	e.pendingTask = task
	if e.activeTasks == nil {
		e.activeTasks = make(map[*asyncGoalTask]struct{})
	}
	e.activeTasks[task] = struct{}{}
	e.bgWG.Add(1)
	e.mu.Unlock()
	if prev != nil && !prev.running && prev.cancel != nil {
		prev.cancel()
	}
	go func() {
		defer e.bgWG.Done()
		defer close(task.done)
		defer cancel()
		defer func() {
			e.mu.Lock()
			if e.pendingTask == task {
				e.pendingTask = nil
			}
			delete(e.activeTasks, task)
			e.mu.Unlock()
		}()

		if err := e.waitForIdle(asyncCtx); err != nil {
			if asyncCtx.Err() != nil {
				return
			}
			e.pauseGoalIfGen(err.Error(), gen)
			return
		}
		if asyncCtx.Err() != nil {
			return
		}

		g, ok := e.Goal()
		if !ok || g.State != StateActive {
			return
		}
		if reason := e.deferReason(); reason != "" {
			e.ui().Write(fmt.Sprintf("Ziel zurückgestellt: %s\n", core.SanitizeTerminalText(reason)), core.WriteOptions{Color: "muted"})
			return
		}

		e.mu.Lock()
		if e.pendingTask != task || e.goalGen != gen || asyncCtx.Err() != nil {
			e.mu.Unlock()
			return
		}
		task.running = true
		e.round = nextRound
		e.mu.Unlock()

		prompt := e.loadGoalPrompt(g.Text)
		if strings.TrimSpace(goalText) != "" && g.Text == "" {
			prompt = e.loadGoalPrompt(goalText)
		}
		e.ui().Write(fmt.Sprintf("Goal round %d\n", nextRound), core.WriteOptions{Color: "muted"})

		e.runRoundMu.Lock()
		defer e.runRoundMu.Unlock()
		e.mu.Lock()
		if e.stopped || e.goalGen != gen {
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
		if err := e.runRoundTurn(asyncCtx, prompt); err != nil {
			if asyncCtx.Err() != nil || errors.Is(err, context.Canceled) || core.IsTurnCanceled(err) || errors.Is(err, extensions.ErrPaused) {
				return
			}
			e.ui().Fail(err)
		}
	}()
}

// StatusItem liefert den formatierten Statusleisten-Text für das aktive/gespeicherte Ziel.
func (e *Extension) StatusItem() string {
	g, ok := e.Goal()
	if !ok {
		return ""
	}
	clean := strings.Join(strings.Fields(core.SanitizeTerminalText(g.Text)), " ")
	if clean == "" {
		return ""
	}
	const prefix = "◎ "
	suffix := ""
	if g.State != StateActive {
		suffix = " [" + g.State + "]"
	}
	avail := maxStatusWidth - extensions.Cells(prefix) - extensions.Cells(suffix)
	if avail < 1 {
		avail = 1
	}
	short := extensions.Cut(clean, avail)
	return prefix + short + suffix
}

func (e *Extension) onStatuslineItems(call *core.Call) error {
	extensions.AppendItem(call, extensions.Item{
		Title: "goal",
		Text:  e.StatusItem(),
	})
	return nil
}

func parseCommandArgs(ctx context.Context, args string) (fields []string, rawText string) {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out, strings.TrimSpace(strings.Join(raw, " "))
	}
	trimmed := strings.TrimSpace(args)
	return strings.Fields(trimmed), trimmed
}

func isGoalSubcommandKeyword(word string) bool {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "pause", "finish", "fail", "resume", "clear", "edit", "limit":
		return true
	default:
		return false
	}
}

func (e *Extension) updateStateCommand(newState, msg string) (int, error) {
	e.opMu.Lock()
	defer e.opMu.Unlock()
	return e.updateStateCommandLocked(newState, msg)
}

func (e *Extension) updateStateCommandLocked(newState, msg string) (int, error) {
	g, ok := e.Goal()
	if !ok {
		return 1, errors.New("kein Ziel gesetzt")
	}
	g.State = newState
	if err := e.saveGoal(g); err != nil {
		return 1, err
	}
	e.cancelPendingAsync()
	e.mu.Lock()
	e.stalled = 0
	if newState != StateActive {
		e.round = 0
		e.goalGen++
	}
	e.mu.Unlock()
	e.ui().Write(msg+"\n", core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runGoalCommand(ctx context.Context, args string) (int, error) {
	if e == nil || e.Store == nil {
		return 1, errors.New("kein aktiver Chat-Store verfügbar")
	}
	ui := e.ui()
	fields, rawText := parseCommandArgs(ctx, args)

	if len(fields) == 0 {
		g, ok := e.Goal()
		if !ok {
			ui.Write("Kein Ziel gesetzt\n", core.WriteOptions{})
			return 0, nil
		}
		ui.Write(fmt.Sprintf("Ziel [%s]: %s\n", g.State, core.SanitizeTerminalText(g.Text)), core.WriteOptions{})
		return 0, nil
	}

	if len(fields) == 1 {
		switch strings.ToLower(fields[0]) {
		case "pause":
			return e.updateStateCommand(StatePaused, "Ziel pausiert")
		case "finish":
			return e.updateStateCommand(StateFinished, "Ziel abgeschlossen")
		case "fail":
			return e.updateStateCommand(StateFailed, "Ziel fehlgeschlagen")
		case "resume":
			e.opMu.Lock()
			e.mu.Lock()
			e.goalGen++
			gen := e.goalGen
			e.round = 0
			e.stalled = 0
			e.mu.Unlock()
			code, err := e.updateStateCommandLocked(StateActive, "Ziel fortgesetzt")
			e.opMu.Unlock()
			if code == 0 && err == nil && e.canAutoLaunch() {
				g, _ := e.Goal()
				e.launchGoalRoundForGen(1, g.Text, gen)
			}
			return code, err
		case "clear":
			e.opMu.Lock()
			e.mu.Lock()
			e.goalGen++
			e.round = 0
			e.stalled = 0
			e.mu.Unlock()
			e.cancelPendingAsync()
			err := e.Store.Update("goal", nil)
			e.opMu.Unlock()
			if err != nil {
				return 1, err
			}
			ui.Write("Ziel gelöscht\n", core.WriteOptions{})
			return 0, nil
		case "edit":
			g, ok := e.Goal()
			if !ok {
				return 1, errors.New("kein Ziel gesetzt")
			}
			if e.Input == nil {
				return 1, errors.New("keine Eingabebox verfügbar")
			}
			e.Input.Prefill("/goal " + g.Text)
			ui.Write("Ziel ins Eingabefeld übernommen\n", core.WriteOptions{Color: "muted"})
			return 0, nil
		case "limit":
			ui.Write(fmt.Sprintf("Rundenlimit: %d\n", e.Limit()), core.WriteOptions{})
			return 0, nil
		}
	}

	if len(fields) == 2 && strings.ToLower(fields[0]) == "limit" {
		if n, err := strconv.Atoi(fields[1]); err == nil {
			if n <= 0 {
				return 1, fmt.Errorf("ungültiges Rundenlimit %q (erwartet ganze Zahl > 0)", fields[1])
			}
			cfg := e.config()
			if cfg == nil {
				return 1, errors.New("keine Konfiguration verfügbar")
			}
			if err := cfg.Save(map[string]any{
				"goal": map[string]any{
					"limit": n,
				},
			}, true); err != nil {
				return 1, err
			}
			ui.Write(fmt.Sprintf("Rundenlimit gesetzt: %d\n", n), core.WriteOptions{})
			return 0, nil
		}
	}

	e.opMu.Lock()
	e.mu.Lock()
	e.goalGen++
	gen := e.goalGen
	e.round = 0
	e.stalled = 0
	e.mu.Unlock()
	err := e.saveGoal(Goal{Text: rawText, State: StateActive})
	e.opMu.Unlock()
	if err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Ziel gesetzt (%s): %s\n", StateActive, core.SanitizeTerminalText(rawText)), core.WriteOptions{})
	if isGoalSubcommandKeyword(fields[0]) {
		ui.Write("Hinweis: Als Zieltext übernommen (Unterbefehle: pause, resume, finish, fail, clear, edit, limit <Runden>)\n", core.WriteOptions{Color: "muted"})
	}
	if e.canAutoLaunch() {
		e.launchGoalRoundForGen(1, rawText, gen)
	}
	return 0, nil
}

func (e *Extension) canAutoLaunch() bool {
	return e != nil && (e.TriggerFunc != nil || e.Agent != nil || e.Kernel != nil)
}

func (e *Extension) goalCommand() core.Command {
	return core.Command{
		Name:        "goal",
		Description: "Verwaltet ein dauerhaftes Gesprächsziel (<text>, pause, finish, fail, resume, clear, edit, limit)",
		Options: map[string]string{
			"pause":  "Pausiert das aktuelle Ziel",
			"finish": "Markiert das Ziel als abgeschlossen",
			"fail":   "Markiert das Ziel als fehlgeschlagen",
			"resume": "Setzt ein pausiertes Ziel fort",
			"clear":  "Entfernt das Ziel aus dem Chat",
			"edit":   "Übernimmt /goal <text> ins Eingabefeld",
			"limit":  "Zeigt oder setzt das Rundenlimit (<Runden>, Standard 50)",
		},
		Run: e.runGoalCommand,
	}
}

// RegisterHooks registriert alle Lifecycle-, Tool-, Turn- und Statusline-Hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("agent.turn", 0, e.onBeforeTurn)
	hooks.After("tools.start", 0, e.onToolsStart)
	hooks.After("agent.turn", 10, e.onAfterTurn)
	hooks.After("chat.new", 0, e.onChatReset)
	hooks.After("chat.start", 0, e.onChatReset)
	hooks.After("chat.end", 0, e.onChatReset)
	hooks.After("statusline.items", 1, e.onStatuslineItems)
}

// RegisterCommands registriert /goal in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.goalCommand())
}

// Register registriert Hooks und Commands der Goal-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/goal für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Goal",
			Description: "Dauerhafte Gesprächsziele mit automatischen Runden (/goal)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("agent.turn", 0, e.onBeforeTurn)
			reg.After("tools.start", 0, e.onToolsStart)
			reg.After("agent.turn", 10, e.onAfterTurn)
			reg.After("chat.new", 0, e.onChatReset)
			reg.After("chat.start", 0, e.onChatReset)
			reg.After("chat.end", 0, e.onChatReset)
			reg.After("statusline.items", 1, e.onStatuslineItems)
			reg.RegisterCommand(e.goalCommand())
		},
	}
}
