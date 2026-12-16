package extensions

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
)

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

	mu     sync.Mutex
	gen    uint64
	cancel context.CancelFunc
	done   chan struct{}
}

// NewWaitExtension erzeugt eine konfigurierte WaitExtension.
func NewWaitExtension(hooks *core.HookRegistry, kernel *core.Kernel, ag *agent.Agent, ui *core.UI) *WaitExtension {
	if hooks == nil {
		hooks = core.Hooks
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
	return core.Hooks
}

func (w *WaitExtension) ui() *core.UI {
	if w != nil && w.UI != nil {
		return w.UI
	}
	return core.DefaultUI
}

func (w *WaitExtension) unit() time.Duration {
	if w != nil && w.Unit > 0 {
		return w.Unit
	}
	return time.Minute
}

// Stop bricht einen eventuell laufenden Wait-Timer ab und wartet auf dessen Ende.
func (w *WaitExtension) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.cancel = nil
	w.done = nil
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (w *WaitExtension) waitReady(ctx context.Context) error {
	if w.Agent != nil {
		return w.Agent.Ready(ctx)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready := true
		if hooks := w.hooks(); hooks != nil {
			res, err := hooks.InvokeContext(ctx, "agent.ready", func(_ context.Context, _ *core.Call) (any, error) {
				if w.Kernel != nil && w.Kernel.Busy() {
					return false, nil
				}
				return true, nil
			})
			if err != nil {
				return err
			}
			if b, ok := res.(bool); ok {
				ready = b
			}
		} else if w.Kernel != nil && w.Kernel.Busy() {
			ready = false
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

func (w *WaitExtension) triggerTurn(ctx context.Context, msg string) error {
	if w.TriggerFunc != nil {
		return w.TriggerFunc(ctx, msg)
	}
	if w.Kernel != nil {
		return w.Kernel.Message(ctx, msg)
	}
	if w.Agent != nil {
		return w.Agent.Turn(ctx, msg)
	}
	return nil
}

func (w *WaitExtension) runWaitCommand(ctx context.Context, args string) (int, error) {
	ui := w.ui()
	fields := commandFieldArgs(ctx, args)
	if len(fields) == 0 {
		return 1, fmt.Errorf("Verwendung: /wait <minutes>")
	}

	minutes, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
	if err != nil || math.IsNaN(minutes) || math.IsInf(minutes, 0) || minutes < 0 {
		return 1, fmt.Errorf("ungültige Minutenangabe %q", fields[0])
	}

	w.mu.Lock()
	hadActive := w.cancel != nil
	prevCancel := w.cancel
	prevDone := w.done
	w.cancel = nil
	w.done = nil
	w.gen++
	myGen := w.gen
	w.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}
	if prevDone != nil {
		<-prevDone
	}

	if minutes == 0 {
		if hadActive {
			ui.Write("Wait cancelled\n", core.WriteOptions{})
		} else {
			ui.Write("No active wait\n", core.WriteOptions{})
		}
		return 0, nil
	}

	nStr := strconv.FormatFloat(minutes, 'f', -1, 64)
	dur := time.Duration(minutes * float64(w.unit()))
	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	w.mu.Lock()
	w.cancel = cancel
	w.done = done
	w.mu.Unlock()

	go func() {
		defer func() {
			w.mu.Lock()
			if w.gen == myGen {
				w.cancel = nil
				w.done = nil
			}
			w.mu.Unlock()
			close(done)
		}()

		timer := time.NewTimer(dur)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if err := w.waitReady(waitCtx); err != nil {
			return
		}
		msg := fmt.Sprintf("Waited %s minutes", nStr)
		ui.Write(msg+"\n", core.WriteOptions{})
		_ = w.triggerTurn(waitCtx, msg)
	}()

	ui.Write(fmt.Sprintf("Waiting %s minutes\n", nStr), core.WriteOptions{})
	return 0, nil
}

func (w *WaitExtension) waitCommand() core.Command {
	return core.Command{
		Name:        "wait",
		Description: "Wartet <minutes> und startet danach einen Turn (0 bricht ab)",
		Run:         w.runWaitCommand,
	}
}

// RegisterHooks registriert chat.end zum Stoppen aktiver Timer.
func (w *WaitExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("chat.end", 0, func(_ *core.Call) error {
		w.Stop()
		return nil
	})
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
			reg.After("chat.end", 0, func(_ *core.Call) error {
				w.Stop()
				return nil
			})
			reg.RegisterCommand(w.waitCommand())
		},
	}
}
