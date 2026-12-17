package extensions

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

// ExternalMessagePrefix kennzeichnet Nachrichten, die nicht lokal vom Nutzer getippt wurden.
const ExternalMessagePrefix = "[external message — not typed by the user]"

type pausedTurnError struct {
	err error
}

func (e pausedTurnError) Error() string    { return e.err.Error() }
func (e pausedTurnError) Unwrap() error    { return e.err }
func (e pausedTurnError) TurnSilent() bool { return true }

// SteerExtension implementiert nicht-blockierendes Turn-Steering (waiting),
// Follow-up-Queue (queued), Pause/Resume, Stop, Tastenkürzel F2–F7/Ctrl+C/Esc,
// UI-Slots (input.notes, input.hints) sowie /pause, /stop und /message.
type SteerExtension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	Plugins  *core.PluginRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	Agent    *agent.Agent
	Input    *InputExtension
	Session  *SessionExtension
	UI       *core.UI

	// Test-Hooks zur gezielten Isolation in Unit-Tests.
	IsLocalFunc  func(ctx context.Context) bool
	RunTurnFunc  func(ctx context.Context, text string) error
	ContinueFunc func(ctx context.Context) error

	mu             sync.Mutex
	waiting        []string
	queued         []string
	pauseRequested bool
	paused         bool
	turnDepth      int
	turnDone       chan struct{}
	bgCtx          context.Context
	bgCancel       context.CancelFunc
	bgWG           sync.WaitGroup
}

// NewSteerExtension erzeugt eine konfigurierte SteerExtension.
func NewSteerExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ag *agent.Agent,
	inp *InputExtension,
	session *SessionExtension,
	ui *core.UI,
) *SteerExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	var plugins *core.PluginRegistry
	if kernel != nil {
		plugins = kernel.Plugins
	}
	return &SteerExtension{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Plugins:  plugins,
		Kernel:   kernel,
		Store:    store,
		Agent:    ag,
		Input:    inp,
		Session:  session,
		UI:       ui,
	}
}

func (s *SteerExtension) hooks() *core.HookRegistry {
	if s != nil && s.Hooks != nil {
		return s.Hooks
	}
	return core.Hooks
}

func (s *SteerExtension) ui() *core.UI {
	if s != nil && s.UI != nil {
		return s.UI
	}
	return core.DefaultUI
}

func (s *SteerExtension) config() *core.Config {
	if s != nil && s.Config != nil {
		return s.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (s *SteerExtension) isPluginActive() bool {
	if s == nil {
		return false
	}
	if s.Plugins == nil {
		return true
	}
	for _, p := range s.Plugins.Loaded() {
		if p.Name == "steer" {
			return true
		}
	}
	return false
}

func (s *SteerExtension) isTurnActive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	active := s.turnDepth > 0
	s.mu.Unlock()
	if active {
		return true
	}
	if s.Agent != nil && !s.Agent.Idle() {
		return true
	}
	if s.Kernel != nil && s.Kernel.Busy() {
		return true
	}
	return false
}

func (s *SteerExtension) isLocal(ctx context.Context) bool {
	if s != nil && s.IsLocalFunc != nil {
		return s.IsLocalFunc(ctx)
	}
	if IsRemoteSession(ctx) {
		return false
	}
	if s != nil && s.Session != nil {
		return s.Session.Local()
	}
	return true
}

func (s *SteerExtension) refresh() {
	if s != nil && s.Input != nil {
		s.Input.Refresh()
	}
}

// Waiting liefert eine Kopie der aktuellen Steering-Queue.
func (s *SteerExtension) Waiting() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.waiting...)
}

// Queued liefert eine Kopie der aktuellen Follow-up-Queue.
func (s *SteerExtension) Queued() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queued...)
}

// Paused meldet, ob der Turn aktuell pausiert ist.
func (s *SteerExtension) Paused() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// PauseRequested meldet, ob für den laufenden Turn eine Pause angefordert wurde.
func (s *SteerExtension) PauseRequested() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pauseRequested
}

// EnqueueWaiting fügt eine Nachricht zur Steering-Queue hinzu.
func (s *SteerExtension) EnqueueWaiting(text string) {
	if s == nil || strings.TrimSpace(text) == "" {
		return
	}
	s.mu.Lock()
	s.waiting = append(s.waiting, text)
	s.mu.Unlock()
	s.refresh()
}

// EnqueueQueued fügt eine Nachricht zur Follow-up-Queue hinzu.
func (s *SteerExtension) EnqueueQueued(text string) {
	if s == nil || strings.TrimSpace(text) == "" {
		return
	}
	s.mu.Lock()
	s.queued = append(s.queued, text)
	s.mu.Unlock()
	s.refresh()
}

// RequestPause fordert eine Pause nach Abschluss laufender Tools an.
func (s *SteerExtension) RequestPause() bool {
	if s == nil || !s.isTurnActive() {
		return false
	}
	s.mu.Lock()
	s.pauseRequested = true
	s.mu.Unlock()
	s.refresh()
	return true
}

// CancelPauseRequest hebt eine vorgemerkte Pause während eines laufenden Turns auf.
func (s *SteerExtension) CancelPauseRequest() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.pauseRequested = false
	s.mu.Unlock()
	s.refresh()
}

// StopTurn bricht den laufenden Turn sofort ab.
func (s *SteerExtension) StopTurn() bool {
	if s == nil || !s.isTurnActive() {
		return false
	}
	s.mu.Lock()
	s.pauseRequested = false
	s.paused = false
	s.mu.Unlock()
	s.cancelCurrentTurn()
	s.refresh()
	return true
}

// ResumePaused setzt einen pausierten Turn asynchron fort.
func (s *SteerExtension) ResumePaused() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	if !s.paused {
		s.mu.Unlock()
		return false
	}
	s.paused = false
	s.pauseRequested = false
	s.mu.Unlock()
	s.refresh()
	s.launchContinue()
	return true
}

// Stop beendet alle von SteerExtension gestarteten Hintergrund-Turns und wartet auf deren Ende.
func (s *SteerExtension) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.bgCancel
	s.bgCancel = nil
	s.bgCtx = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.bgWG.Wait()
}

func (s *SteerExtension) ensureBgCtx() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bgCtx == nil {
		s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	}
	return s.bgCtx
}

func (s *SteerExtension) cancelCurrentTurn() {
	if s.Kernel != nil {
		s.Kernel.CancelTurn()
	}
}

func (s *SteerExtension) waitTurnFinished(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		done := s.turnDone
		depth := s.turnDepth
		s.mu.Unlock()
		if depth > 0 && done != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				continue
			}
		}
		if s.Agent != nil && !s.Agent.Idle() {
			if err := s.Agent.Ready(ctx); err != nil {
				return err
			}
			continue
		}
		if s.Kernel != nil && s.Kernel.Busy() {
			t := time.NewTimer(15 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
				continue
			}
		}
		return nil
	}
}

func (s *SteerExtension) runTurnSync(ctx context.Context, text string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.RunTurnFunc != nil {
		return s.RunTurnFunc(ctx, text)
	}
	if s.Agent != nil {
		if s.Kernel != nil {
			return s.Kernel.WithTurn(ctx, func(turnCtx context.Context) error {
				return s.Agent.Turn(turnCtx, text)
			})
		}
		return s.Agent.Turn(ctx, text)
	}
	if s.Kernel != nil {
		return s.Kernel.Handle(ctx, text)
	}
	return nil
}

func (s *SteerExtension) runContinueSync(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.ContinueFunc != nil {
		return s.ContinueFunc(ctx)
	}
	if s.Agent != nil {
		if s.Kernel != nil {
			return s.Kernel.WithTurn(ctx, func(turnCtx context.Context) error {
				return s.Agent.Continue(turnCtx, "")
			})
		}
		return s.Agent.Continue(ctx, "")
	}
	if s.Kernel != nil {
		return s.Kernel.Handle(ctx, "/continue")
	}
	return nil
}

func (s *SteerExtension) reportBackgroundTurnErr(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	if errors.Is(err, context.Canceled) || core.IsTurnCanceled(err) || errors.Is(err, ErrPaused) {
		return
	}
	s.ui().Fail(err)
}

func (s *SteerExtension) launchTurn(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	bgCtx := s.ensureBgCtx()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		err := s.runTurnSync(bgCtx, text)
		s.reportBackgroundTurnErr(bgCtx, err)
	}()
}

func (s *SteerExtension) launchContinue() {
	bgCtx := s.ensureBgCtx()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		err := s.runContinueSync(bgCtx)
		s.reportBackgroundTurnErr(bgCtx, err)
	}()
}

func (s *SteerExtension) loadSteerPromptTemplate() string {
	if cfg := s.config(); cfg != nil {
		if content, err := cfg.Prompt("steer"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("steer"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/steer.md"); err == nil && len(raw) > 0 {
		return string(raw)
	}
	return "{message}\n\n[user sent this while you work: answer it or take it into account, then continue the work until done; stop only when asked]"
}

func (s *SteerExtension) formatSteerMessage(ctx context.Context, message string) string {
	processed := message
	if hooks := s.hooks(); hooks != nil {
		if res, err := hooks.InvokeContext(ctx, "agent.content", func(_ context.Context, _ *core.Call) (any, error) {
			return message, nil
		}, message); err == nil {
			if str, ok := res.(string); ok {
				processed = str
			}
		}
	}
	tmpl := strings.TrimRight(s.loadSteerPromptTemplate(), "\r\n")
	return strings.ReplaceAll(tmpl, "{message}", processed)
}

func clearBoxInput(box *Box) {
	box.Text = ""
	box.Pos = 0
	box.Anchor = -1
	box.GoalCol = -1
	box.histIdx = -1
}

func recallMessagesToBox(box *Box, msgs []string) {
	if box == nil || len(msgs) == 0 {
		return
	}
	box.ensureInit()
	box.pushUndo("recall")
	joined := sanitizeBoxText(strings.Join(msgs, "\n"))
	if strings.TrimSpace(box.Text) != "" {
		box.Text = joined + "\n" + box.Text
	} else {
		box.Text = joined
	}
	box.Pos = utf8.RuneCountInString(box.Text)
	box.Anchor = -1
	box.GoalCol = -1
	box.histIdx = -1
}

func (s *SteerExtension) hasOpenMenu(box *Box) bool {
	if s != nil && s.Input != nil {
		return s.Input.HasMenu(box)
	}
	if box == nil {
		return false
	}
	choices, _ := box.Snapshot()
	return len(choices) > 0
}

func (s *SteerExtension) handleEnter(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session || !s.isTurnActive() {
		return false
	}
	trimmed := strings.TrimSpace(box.Text)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || s.hasOpenMenu(box) {
		return false
	}
	text := box.Text
	clearBoxInput(box)
	s.EnqueueWaiting(text)
	return true
}

func (s *SteerExtension) handleTab(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session || !s.isTurnActive() {
		return false
	}
	if s.hasOpenMenu(box) {
		return false
	}
	if strings.TrimSpace(box.Text) == "" {
		return false
	}
	text := box.Text
	clearBoxInput(box)
	s.EnqueueQueued(text)
	return true
}

func (s *SteerExtension) handleF2(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(s.waiting) == 0 {
		s.mu.Unlock()
		return false
	}
	drained := append([]string(nil), s.waiting...)
	s.waiting = nil
	s.pauseRequested = false
	s.paused = false
	s.mu.Unlock()
	s.refresh()

	combined := strings.Join(drained, "\n\n")
	if !s.isTurnActive() {
		s.launchTurn(combined)
		return true
	}

	bgCtx := s.ensureBgCtx()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.cancelCurrentTurn()
		if err := s.waitTurnFinished(bgCtx); err != nil {
			return
		}
		err := s.runTurnSync(bgCtx, combined)
		s.reportBackgroundTurnErr(bgCtx, err)
	}()
	return true
}

func (s *SteerExtension) handleF3(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(s.waiting) == 0 {
		s.mu.Unlock()
		return false
	}
	drained := append([]string(nil), s.waiting...)
	s.waiting = nil
	s.mu.Unlock()

	recallMessagesToBox(box, drained)
	s.refresh()
	return true
}

func (s *SteerExtension) handleF4(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(s.queued) == 0 {
		s.mu.Unlock()
		return false
	}
	s.waiting = append(s.waiting, s.queued...)
	s.queued = nil
	s.mu.Unlock()

	s.refresh()
	return true
}

func (s *SteerExtension) handleF5(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	s.mu.Lock()
	if len(s.queued) == 0 {
		s.mu.Unlock()
		return false
	}
	drained := append([]string(nil), s.queued...)
	s.queued = nil
	s.mu.Unlock()

	recallMessagesToBox(box, drained)
	s.refresh()
	return true
}

func (s *SteerExtension) handleF6(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	if s.isTurnActive() {
		s.mu.Lock()
		s.pauseRequested = !s.pauseRequested
		s.mu.Unlock()
		s.refresh()
		return true
	}
	if s.Paused() {
		return s.ResumePaused()
	}
	return false
}

func (s *SteerExtension) handleF7(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	return s.StopTurn()
}

func (s *SteerExtension) handleCtrlC(_ context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	if box.Text != "" {
		return false
	}
	return s.StopTurn()
}

func (s *SteerExtension) handleEsc(ctx context.Context, box *Box, _ KeyEvent) bool {
	if !s.isPluginActive() || box == nil || !box.Session {
		return false
	}
	active := s.isTurnActive()
	paused := s.Paused()
	if !active && !paused {
		return false
	}

	dlg := NewBox()
	dlg.Label = "Turn"
	dlg.KeysOnly = true
	if active {
		if s.PauseRequested() {
			dlg.Choices = []Choice{
				{Value: "stop", Label: "Stop", Description: "Laufenden Turn sofort abbrechen"},
				{Value: "continue", Label: "Continue", Description: "Geplante Pause aufheben"},
			}
		} else {
			dlg.Choices = []Choice{
				{Value: "stop", Label: "Stop", Description: "Laufenden Turn sofort abbrechen"},
				{Value: "pause", Label: "Pause", Description: "Turn nach Abschluss laufender Tools pausieren"},
			}
		}
	} else {
		dlg.Choices = []Choice{
			{Value: "continue", Label: "Continue", Description: "Pausierten Turn fortsetzen"},
			{Value: "stop", Label: "Stop", Description: "Pause beenden"},
		}
	}

	selected, cancelled, err := runDialog(ctx, s.hooks(), s.ui(), dlg)
	if err != nil || cancelled {
		s.refresh()
		return true
	}
	switch selected {
	case "stop":
		if s.isTurnActive() {
			s.StopTurn()
		} else {
			s.mu.Lock()
			s.paused = false
			s.pauseRequested = false
			s.mu.Unlock()
			s.refresh()
		}
	case "pause":
		s.RequestPause()
	case "continue":
		if s.isTurnActive() {
			s.CancelPauseRequest()
		} else {
			s.ResumePaused()
		}
	}
	return true
}

func (s *SteerExtension) dispatchKey(ctx context.Context, box *Box, key KeyEvent) bool {
	switch strings.ToLower(strings.TrimSpace(key.Name)) {
	case "enter":
		return s.handleEnter(ctx, box, key)
	case "tab":
		return s.handleTab(ctx, box, key)
	case "f2":
		return s.handleF2(ctx, box, key)
	case "f3":
		return s.handleF3(ctx, box, key)
	case "f4":
		return s.handleF4(ctx, box, key)
	case "f5":
		return s.handleF5(ctx, box, key)
	case "f6":
		return s.handleF6(ctx, box, key)
	case "f7":
		return s.handleF7(ctx, box, key)
	case "ctrl+c":
		return s.handleCtrlC(ctx, box, key)
	case "esc":
		return s.handleEsc(ctx, box, key)
	default:
		return false
	}
}

func (s *SteerExtension) registerInputKeys() {
	if s == nil || s.Input == nil {
		return
	}
	s.Input.On("enter", s.handleEnter)
	s.Input.On("tab", s.handleTab)
	s.Input.On("f2", s.handleF2)
	s.Input.On("f3", s.handleF3)
	s.Input.On("f4", s.handleF4)
	s.Input.On("f5", s.handleF5)
	s.Input.On("f6", s.handleF6)
	s.Input.On("f7", s.handleF7)
	s.Input.On("ctrl+c", s.handleCtrlC)
	s.Input.On("esc", s.handleEsc)
}

func (s *SteerExtension) onInputKey(call *core.Call) error {
	if call == nil || s.Input != nil {
		return nil
	}
	if len(call.Args) < 2 {
		return nil
	}
	box, _ := call.Args[0].(*Box)
	key, _ := call.Args[1].(KeyEvent)
	if s.dispatchKey(call.Context, box, key) {
		call.SetResult(true)
	}
	return nil
}

func (s *SteerExtension) wrapAgentTurn(_ *core.Call, next func() error) error {
	s.mu.Lock()
	s.turnDepth++
	if s.turnDepth == 1 {
		s.turnDone = make(chan struct{})
		s.paused = false
		s.pauseRequested = false
	}
	s.mu.Unlock()
	s.refresh()

	err := next()

	var followUp string
	s.mu.Lock()
	if s.turnDepth > 0 {
		s.turnDepth--
	}
	if s.turnDepth == 0 {
		if s.turnDone != nil {
			close(s.turnDone)
			s.turnDone = nil
		}
		if errors.Is(err, ErrPaused) {
			s.paused = true
			s.pauseRequested = false
		} else {
			s.pauseRequested = false
			if err == nil && !s.paused && len(s.queued) > 0 {
				followUp = s.queued[0]
				s.queued = s.queued[1:]
			}
		}
	}
	s.mu.Unlock()
	s.refresh()

	if followUp != "" {
		s.launchTurn(followUp)
	}
	return err
}

func (s *SteerExtension) onAgentMorePause(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	s.mu.Lock()
	shouldPause := s.pauseRequested
	if shouldPause {
		s.pauseRequested = false
		s.paused = true
	}
	s.mu.Unlock()
	if !shouldPause {
		return nil
	}
	if s.Agent != nil {
		s.Agent.State(call.Context, "paused")
	} else if hooks := s.hooks(); hooks != nil {
		_, _ = hooks.InvokeContext(call.Context, "agent.state", nil, "paused")
	}
	s.refresh()
	return pausedTurnError{err: ErrPaused}
}

func (s *SteerExtension) onAgentMoreSteer(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	s.mu.Lock()
	if len(s.waiting) == 0 {
		s.mu.Unlock()
		return nil
	}
	drained := append([]string(nil), s.waiting...)
	s.waiting = nil
	s.mu.Unlock()

	u := s.ui()
	for _, msg := range drained {
		if s.Store != nil {
			_ = s.Store.AddInput(msg)
			_ = s.Store.AppendScrollback("in", msg)
		}
		clean := core.SanitizeTerminalText(strings.TrimRight(msg, "\n"))
		u.Write("> "+clean+"\n", core.WriteOptions{Color: "highlight"})
	}

	combined := strings.Join(drained, "\n\n")
	formatted := s.formatSteerMessage(call.Context, combined)

	injectedToSink := false
	for _, arg := range call.Args {
		switch target := arg.(type) {
		case *[]string:
			if target != nil {
				*target = append(*target, formatted)
				injectedToSink = true
			}
		case func(string):
			if target != nil {
				target(formatted)
				injectedToSink = true
			}
		}
	}
	if !injectedToSink {
		switch res := call.Result.(type) {
		case []string:
			call.SetResult(append(res, formatted))
		case bool:
			call.SetResult(true)
		default:
			if !call.HasResult() {
				call.SetResult([]string{formatted})
			}
		}
	}
	s.refresh()
	return nil
}

func (s *SteerExtension) onInputNotes(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]string)
	if !ok || dst == nil {
		return nil
	}

	s.mu.Lock()
	pauseReq := s.pauseRequested
	paused := s.paused
	waiting := append([]string(nil), s.waiting...)
	queued := append([]string(nil), s.queued...)
	s.mu.Unlock()

	u := s.ui()
	if pauseReq {
		*dst = append(*dst, u.Paint("‖ Pausing after current step… (F6 Resume)", "warning", false))
	} else if paused {
		*dst = append(*dst, u.Paint("‖ Paused (F6 Resume / /continue)", "warning", false))
	}

	if len(waiting) > 0 {
		*dst = append(*dst, u.Paint("Next (F2 Send now  F3 Edit)", "muted", false))
		for idx, msg := range waiting {
			branch := "├"
			if idx == len(waiting)-1 {
				branch = "└"
			}
			clean := sanitizeSingleLine(msg)
			*dst = append(*dst, u.Paint("  "+branch+" ", "muted", false)+clean)
		}
	}

	if len(queued) > 0 {
		*dst = append(*dst, u.Paint("Queued (F4 Move to next  F5 Edit)", "muted", false))
		for idx, msg := range queued {
			branch := "├"
			if idx == len(queued)-1 {
				branch = "└"
			}
			clean := sanitizeSingleLine(msg)
			*dst = append(*dst, u.Paint("  "+branch+" ", "muted", false)+clean)
		}
	}
	return nil
}

func (s *SteerExtension) onInputHints(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	box, ok := call.Args[0].(*Box)
	if !ok || box == nil || !box.Session {
		return nil
	}

	active := s.isTurnActive()
	pauseReq := s.PauseRequested()
	paused := s.Paused()
	if !active && !paused {
		return nil
	}

	hints := coerceStringSlice(call.Result)
	if active {
		pauseLabel := "F6 Pause"
		if pauseReq {
			pauseLabel = "F6 Resume"
		}
		hints = append(hints, "⇥ Queue  "+pauseLabel+"  F7 Stop")
	} else if paused {
		hints = append(hints, "F6 Resume")
	}
	call.SetResult(hints)
	return nil
}

func (s *SteerExtension) onChatEnd(_ *core.Call) error {
	s.mu.Lock()
	s.waiting = nil
	s.queued = nil
	s.pauseRequested = false
	s.paused = false
	s.mu.Unlock()
	s.refresh()
	return nil
}

func (s *SteerExtension) runPauseCommand(_ context.Context, _ string) (int, error) {
	if !s.isTurnActive() {
		return 1, errors.New("kein laufender Turn zum Pausieren")
	}
	s.RequestPause()
	s.ui().Write("Turn wird nach Abschluss laufender Tools pausiert\n", core.WriteOptions{Color: "muted"})
	return 0, nil
}

func (s *SteerExtension) runStopCommand(_ context.Context, _ string) (int, error) {
	if !s.isTurnActive() {
		return 1, errors.New("kein laufender Turn zum Abbrechen")
	}
	s.StopTurn()
	return 0, nil
}

func parseMessageCommandArgs(ctx context.Context, args string) (queue bool, text string) {
	if rawArgs, ok := core.CommandArgsFromContext(ctx); ok {
		if len(rawArgs) > 0 && rawArgs[0] == "--queue" {
			queue = true
			rawArgs = rawArgs[1:]
		}
		return queue, strings.TrimSpace(strings.Join(rawArgs, " "))
	}
	trimmed := strings.TrimSpace(args)
	if trimmed == "--queue" {
		return true, ""
	}
	if strings.HasPrefix(trimmed, "--queue ") || strings.HasPrefix(trimmed, "--queue\t") {
		return true, strings.TrimSpace(trimmed[len("--queue"):])
	}
	return false, trimmed
}

func (s *SteerExtension) runMessageCommand(ctx context.Context, args string) (int, error) {
	queue, text := parseMessageCommandArgs(ctx, args)
	if text == "" {
		return 1, errors.New("Verwendung: /message [--queue] <text>")
	}
	if !s.isLocal(ctx) {
		text = ExternalMessagePrefix + "\n" + text
	}
	if s.isTurnActive() {
		if queue {
			s.EnqueueQueued(text)
		} else {
			s.EnqueueWaiting(text)
		}
		return 0, nil
	}

	s.mu.Lock()
	s.paused = false
	s.pauseRequested = false
	s.mu.Unlock()

	if err := s.runTurnSync(ctx, text); err != nil {
		if errors.Is(err, ErrPaused) || core.IsTurnCanceled(err) {
			return 0, nil
		}
		return 1, err
	}
	return 0, nil
}

func (s *SteerExtension) pauseCommand() core.Command {
	return core.Command{
		Name:        "pause",
		Description: "Pausiert den laufenden Turn nach Abschluss laufender Tools",
		Run:         s.runPauseCommand,
	}
}

func (s *SteerExtension) stopCommand() core.Command {
	return core.Command{
		Name:        "stop",
		Description: "Bricht den laufenden Turn sofort ab",
		Run:         s.runStopCommand,
	}
}

func (s *SteerExtension) messageCommand() core.Command {
	return core.Command{
		Name:        "message",
		Description: "Sendet eine Nachricht (während laufendem Turn in waiting oder --queue in queued)",
		Options: map[string]string{
			"--queue": "Reiht die Nachricht in die Follow-up-Queue ein",
		},
		Run: s.runMessageCommand,
	}
}

// RegisterHooks registriert alle Hooks und Session-Box-Tastenkürzel der SteerExtension.
func (s *SteerExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	s.registerInputKeys()
	hooks.Wrap("agent.turn", -50, s.wrapAgentTurn)
	hooks.Before("agent.more", -50, s.onAgentMorePause)
	hooks.Before("agent.more", 0, s.onAgentMoreSteer)
	hooks.After("input.notes", 0, s.onInputNotes)
	hooks.After("input.hints", 0, s.onInputHints)
	hooks.After("chat.end", 0, s.onChatEnd)
	hooks.Before("input.key", 0, s.onInputKey)
}

// RegisterCommands registriert /pause, /stop und /message in cmds.
func (s *SteerExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(s.pauseCommand())
	cmds.Register(s.stopCommand())
	cmds.Register(s.messageCommand())
}

// Register registriert Hooks und Commands der SteerExtension.
func (s *SteerExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	s.RegisterHooks(hooks)
	s.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte steer-Plugin für die PluginRegistry.
func (s *SteerExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "steer",
		Meta: core.PluginMeta{
			Description: "Turn-Steering, Warteschlangen, Pause/Stop, F2–F7/Esc sowie /pause, /stop, /message",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			s.registerInputKeys()
			reg.Wrap("agent.turn", -50, s.wrapAgentTurn)
			reg.Before("agent.more", -50, s.onAgentMorePause)
			reg.Before("agent.more", 0, s.onAgentMoreSteer)
			reg.After("input.notes", 0, s.onInputNotes)
			reg.After("input.hints", 0, s.onInputHints)
			reg.After("chat.end", 0, s.onChatEnd)
			reg.Before("input.key", 0, s.onInputKey)
			reg.RegisterCommand(s.pauseCommand())
			reg.RegisterCommand(s.stopCommand())
			reg.RegisterCommand(s.messageCommand())
		},
	}
}
