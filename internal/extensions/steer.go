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
	llmWaiting     bool
	llmWaitAttempt int
	llmWaitReason  string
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

var _ core.SteerPort = (*SteerExtension)(nil)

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
