package session

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
)

const maxWaitNS = float64(1 << 62)

// WaitExtension stellt /wait <minutes> bereit (0 bricht aktiven Timer ab).
// Nach Ablauf wird auf agent.Ready() gewartet, "Waited <N> minutes" ausgegeben
// und ein Turn mit dieser Nachricht gestartet.
type WaitExtension struct {
	Hooks       *core.HookRegistry
	Kernel      *core.Kernel
	Agent       *agent.Agent
	UI          *core.UI
	Unit        time.Duration
	TriggerFunc func(ctx context.Context, msg string) error

	mu         sync.Mutex
	gen        uint64
	cancel     context.CancelFunc
	turnCancel context.CancelFunc
	done       chan struct{}
	deadline   time.Time
}

// NewWaitExtension erzeugt eine konfigurierte WaitExtension.
func NewWaitExtension(hooks *core.HookRegistry, kernel *core.Kernel, ag *agent.Agent, ui *core.UI) *WaitExtension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &WaitExtension{
		Hooks:  hooks,
		Kernel: kernel,
		Agent:  ag,
		UI:     ui,
		Unit:   time.Minute,
	}
}

func (w *WaitExtension) hooks() *core.HookRegistry {
	if w != nil && w.Hooks != nil {
		return w.Hooks
	}
	return nil
}

func (w *WaitExtension) ui() *core.UI {
	if w == nil {
		return core.DefaultUI
	}
	return core.ResolveUI(w.UI)
}

func (w *WaitExtension) unit() time.Duration {
	if w != nil && w.Unit > 0 {
		return w.Unit
	}
	return time.Minute
}

// Wait wartet auf den Abschluss eines laufenden Wait-Timers bzw. dessen Turns, ohne ihn abzubrechen.
func (w *WaitExtension) Wait() {
	if w == nil {
		return
	}
	w.mu.Lock()
	done := w.done
	w.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Stop bricht einen eventuell laufenden Wait-Timer ab und wartet auf dessen Ende.
func (w *WaitExtension) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.cancel
	turnCancel := w.turnCancel
	done := w.done
	w.cancel = nil
	w.turnCancel = nil
	w.done = nil
	w.deadline = time.Time{}
	w.mu.Unlock()

	if turnCancel != nil {
		turnCancel()
	}
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (w *WaitExtension) cancelActiveTurn() {
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.turnCancel
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (w *WaitExtension) waitReady(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := w.checkReadyOnce(ctx)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}

		t := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (w *WaitExtension) checkReadyOnce(ctx context.Context) (bool, error) {
	if w.Agent != nil {
		if err := w.Agent.Ready(ctx); err != nil {
			return false, err
		}
		return w.Kernel == nil || !w.Kernel.Busy(), nil
	}
	hooks := w.hooks()
	if hooks == nil {
		return w.Kernel == nil || !w.Kernel.Busy(), nil
	}
	res, err := hooks.InvokeContext(ctx, core.HookAgentReady, func(_ context.Context, _ *core.Call) (any, error) {
		return w.Kernel == nil || !w.Kernel.Busy(), nil
	})
	if err != nil {
		return false, err
	}
	if b, ok := res.(bool); ok {
		return b, nil
	}
	return true, nil
}

func (w *WaitExtension) triggerTurn(ctx context.Context, msg string) error {
	if w.TriggerFunc != nil {
		return w.TriggerFunc(ctx, msg)
	}
	if w.Kernel != nil {
		return w.Kernel.Handle(ctx, msg)
	}
	if w.Agent != nil {
		return w.Agent.Turn(ctx, msg)
	}
	return nil
}

func (w *WaitExtension) runWaitCommand(ctx context.Context, args string) (int, error) {
	ui := w.ui()
	fields := core.CommandFieldArgs(ctx, args)
	if len(fields) == 0 {
		return 1, errors.New("Verwendung: /wait <minutes>")
	}

	minutes, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
	if err != nil || math.IsNaN(minutes) || math.IsInf(minutes, 0) || minutes < 0 {
		return 1, fmt.Errorf("ungültige Minutenangabe %q", fields[0])
	}

	var dur time.Duration
	if minutes > 0 {
		ns := minutes * float64(w.unit())
		if math.IsNaN(ns) || math.IsInf(ns, 0) || ns > maxWaitNS {
			return 1, fmt.Errorf("Wartezeit %q ist zu groß", fields[0])
		}
		if ns < 1 {
			return 1, fmt.Errorf("Wartezeit %q ist zu klein", fields[0])
		}
		dur = time.Duration(ns)
	}

	w.mu.Lock()
	hadActive := w.cancel != nil
	prevCancel := w.cancel
	prevTurnCancel := w.turnCancel
	prevDone := w.done
	w.cancel = nil
	w.turnCancel = nil
	w.done = nil
	w.gen++
	myGen := w.gen
	w.mu.Unlock()

	if prevTurnCancel != nil {
		prevTurnCancel()
	}
	if prevCancel != nil {
		prevCancel()
	}
	if prevDone != nil {
		<-prevDone
	}

	if minutes == 0 {
		if hadActive {
			ui.Write("Warten abgebrochen\n", core.WriteOptions{})
		} else {
			ui.Write("Kein aktiver Timer\n", core.WriteOptions{})
		}
		return 0, nil
	}

	nStr := strconv.FormatFloat(minutes, 'f', -1, 64)
	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	w.mu.Lock()
	w.cancel = cancel
	w.done = done
	w.deadline = time.Now().Add(dur)
	w.mu.Unlock()

	go func() {
		defer func() {
			w.mu.Lock()
			if w.gen == myGen {
				w.cancel = nil
				w.turnCancel = nil
				w.done = nil
				w.deadline = time.Time{}
			}
			close(done)
			w.mu.Unlock()
		}()

		timer := time.NewTimer(dur)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
			w.mu.Lock()
			if w.gen == myGen {
				w.deadline = time.Time{}
			}
			w.mu.Unlock()
		}

		if err := w.waitReady(waitCtx); err != nil {
			return
		}
		if waitCtx.Err() != nil {
			return
		}
		msg := fmt.Sprintf("Waited %s minutes", nStr)
		ui.Write(msg+"\n", core.WriteOptions{})

		turnCtx, turnCancel := context.WithCancel(waitCtx)
		w.mu.Lock()
		if w.gen == myGen {
			w.turnCancel = turnCancel
		}
		w.mu.Unlock()

		turnErr := w.triggerTurn(turnCtx, msg)
		turnCancel()

		w.mu.Lock()
		if w.gen == myGen {
			w.turnCancel = nil
		}
		w.mu.Unlock()

		if turnErr != nil && !errors.Is(turnErr, context.Canceled) {
			ui.Fail(turnErr)
		}
	}()

	ui.Write(fmt.Sprintf("Warte %s Minuten\n", nStr), core.WriteOptions{})
	return 0, nil
}

func (w *WaitExtension) waitCommand() core.Command {
	return core.Command{
		Name:        "wait",
		Description: "Wartet <minutes> und startet danach einen Turn (0 bricht ab)",
		Run:         w.runWaitCommand,
	}
}

var _ core.WaitPort = (*WaitExtension)(nil)

// Active meldet, ob aktuell ein Wait-Timer auf seinen Ablauf bzw. Turn-Start wartet.
func (w *WaitExtension) Active() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cancel != nil && w.turnCancel == nil
}

// StatusItem liefert "⏳ <m>m", solange ein Timer aktiv wartet, sonst "".
func (w *WaitExtension) StatusItem() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	deadline := w.deadline
	w.mu.Unlock()
	if deadline.IsZero() {
		return ""
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return ""
	}
	mins := max(int(math.Ceil(float64(rem)/float64(w.unit()))), 1)
	return fmt.Sprintf("⏳ %dm", mins)
}

func (w *WaitExtension) onStatuslineItems(call *core.Call) error {
	core.AppendStatusItem(call, core.StatusItem{
		Title: "wait",
		Text:  w.StatusItem(),
	})
	return nil
}

// RegisterHooks registriert chat.end zum Stoppen aktiver Timer, kernel.cancel_turn
// sowie das Statusline-core.StatusItem "wait" an statusline.items (Order -2).
func (w *WaitExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After(core.HookChatEnd, 0, func(_ *core.Call) error {
		w.Stop()
		return nil
	})
	hooks.After(core.HookKernelCancelTurn, 0, func(_ *core.Call) error {
		w.cancelActiveTurn()
		return nil
	})
	hooks.After(core.HookStatuslineItems, -2, w.onStatuslineItems)
}

// RegisterCommands registriert /wait in cmds.
func (w *WaitExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(w.waitCommand())
}

// Register registriert Hooks und Commands der WaitExtension.
func (w *WaitExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	w.RegisterHooks(hooks)
	w.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte wait-Plugin für die PluginRegistry.
func (w *WaitExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "wait",
		Meta: core.PluginMeta{
			Description: "Timer-gesteuerte Turn-Fortsetzung (/wait)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookChatEnd, 0, func(_ *core.Call) error {
				w.Stop()
				return nil
			})
			reg.After(core.HookKernelCancelTurn, 0, func(_ *core.Call) error {
				w.cancelActiveTurn()
				return nil
			})
			reg.After(core.HookStatuslineItems, -2, w.onStatuslineItems)
			reg.RegisterCommand(w.waitCommand())
		},
	}
}
