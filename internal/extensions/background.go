//go:build linux

package extensions

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/terminal"
)

// DefaultPollInterval ist das Standard-Abfrageintervall des Background-Watchers.
const DefaultPollInterval = 500 * time.Millisecond

// BackgroundExtension überwacht im Hintergrund laufende Terminal-Sessions,
// speist fertige Ergebnisse nach agent.more ein, startet bei agent.turn einen
// Background-Watcher (agent.ready -> muted Ausgabe -> kernel.Answer) und liefert
// das Statusline-Item "terminals".
type BackgroundExtension struct {
	Manager      *terminal.Manager
	Hooks        *core.HookRegistry
	Kernel       *core.Kernel
	UI           *core.UI
	PollInterval time.Duration

	mu       sync.Mutex
	watching bool
	cancel   context.CancelFunc
	done     chan struct{}
}

// NewBackgroundExtension erzeugt eine konfigurierte BackgroundExtension.
func NewBackgroundExtension(mgr *terminal.Manager, hooks *core.HookRegistry, kernel *core.Kernel, ui *core.UI) *BackgroundExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &BackgroundExtension{
		Manager:      mgr,
		Hooks:        hooks,
		Kernel:       kernel,
		UI:           ui,
		PollInterval: DefaultPollInterval,
	}
}

// Ended liefert alle beendeten Background-Sessions jeweils genau einmal als
// "[system] Background session <n> has finished\n<output>".
func (b *BackgroundExtension) Ended() []string {
	if b == nil || b.Manager == nil {
		return nil
	}
	completed := b.Manager.DrainEnded()
	if len(completed) == 0 {
		return nil
	}
	out := make([]string, len(completed))
	for i, item := range completed {
		out[i] = fmt.Sprintf("[system] Background session %d has finished\n%s", item.Session, item.Output)
	}
	return out
}

// StatusItem liefert bei laufenden Terminal-Sessions einen kompakten Statusline-Text
// ("❯ bg:<bg>" bei reinen Background-Sessions, "❯ <n> (bg:<bg>)" gemischt, sonst "❯ <n>")
// oder "" bei 0.
func (b *BackgroundExtension) StatusItem() string {
	if b == nil || b.Manager == nil {
		return ""
	}
	sessions := b.Manager.RunningSessions()
	n := len(sessions)
	if n <= 0 {
		return ""
	}
	bg := 0
	for _, s := range sessions {
		if s.Background {
			bg++
		}
	}
	if bg > 0 {
		if bg == n {
			return fmt.Sprintf("❯ bg:%d", bg)
		}
		return fmt.Sprintf("❯ %d (bg:%d)", n, bg)
	}
	return fmt.Sprintf("❯ %d", n)
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

func (b *BackgroundExtension) onAgentMore(call *core.Call) error {
	msgs := b.Ended()
	if len(msgs) == 0 || call == nil {
		return nil
	}

	injectedToSink := false
	for _, arg := range call.Args {
		switch target := arg.(type) {
		case *[]string:
			if target != nil {
				*target = append(*target, msgs...)
				injectedToSink = true
			}
		case func(string):
			if target != nil {
				for _, m := range msgs {
					target(m)
				}
				injectedToSink = true
			}
		}
	}

	if call.Extras != nil {
		if fn, ok := call.Extras["inject"].(func(string)); ok && fn != nil {
			for _, m := range msgs {
				fn(m)
			}
			injectedToSink = true
		}
		if dst, ok := call.Extras["messages"].(*[]string); ok && dst != nil {
			*dst = append(*dst, msgs...)
			injectedToSink = true
		} else {
			if existing, ok := call.Extras["messages"].([]string); ok {
				call.Extras["messages"] = append(existing, msgs...)
			} else {
				call.Extras["messages"] = append([]string(nil), msgs...)
			}
		}
	}

	switch res := call.Result.(type) {
	case []string:
		call.SetResult(append(res, msgs...))
	case bool:
		call.SetResult(true)
	default:
		if !injectedToSink && !call.HasResult() {
			call.SetResult(append([]string(nil), msgs...))
		}
	}
	return nil
}

func (b *BackgroundExtension) onAgentTurn(_ *core.Call) error {
	if b == nil || b.Manager == nil {
		return nil
	}
	if b.Manager.HasBackgroundSessions() || b.Manager.EndedCount() > 0 {
		b.startWatcher()
	}
	return nil
}

func (b *BackgroundExtension) onStatusline(call *core.Call) error {
	if call == nil {
		return nil
	}
	item := b.StatusItem()
	if call.Extras != nil {
		if item != "" {
			call.Extras["terminals"] = item
		} else {
			delete(call.Extras, "terminals")
		}
	}
	if len(call.Args) > 0 {
		if m, ok := call.Args[0].(map[string]string); ok && m != nil {
			if item != "" {
				m["terminals"] = item
			} else {
				delete(m, "terminals")
			}
		}
	}
	switch res := call.Result.(type) {
	case map[string]string:
		if item != "" && res != nil {
			res["terminals"] = item
		}
	case []string:
		if item != "" {
			call.SetResult(append(res, item))
		}
	default:
		if !call.HasResult() {
			call.SetResult(item)
		}
	}
	return nil
}

func (b *BackgroundExtension) pollInterval() time.Duration {
	if b != nil && b.PollInterval > 0 {
		return b.PollInterval
	}
	return DefaultPollInterval
}

func (b *BackgroundExtension) startWatcher() {
	b.mu.Lock()
	if b.watching {
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	b.watching = true
	b.cancel = cancel
	b.done = done
	b.mu.Unlock()

	go b.watchLoop(ctx, done)
}

// Stop beendet einen laufenden Background-Watcher und wartet auf dessen Abschluss.
func (b *BackgroundExtension) Stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	cancel := b.cancel
	done := b.done
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (b *BackgroundExtension) waitAgentReady(ctx context.Context, interval time.Duration) bool {
	retryWait := 50 * time.Millisecond
	if interval > 0 && interval < retryWait {
		retryWait = interval
	}
	for {
		if ctx.Err() != nil {
			return false
		}
		ready := true
		if b.Hooks != nil {
			res, err := b.Hooks.InvokeContext(ctx, "agent.ready", func(_ context.Context, _ *core.Call) (any, error) {
				if b.Kernel != nil && b.Kernel.Busy() {
					return false, nil
				}
				return true, nil
			})
			if err != nil {
				return false
			}
			if v, ok := res.(bool); ok {
				ready = v
			}
		} else if b.Kernel != nil && b.Kernel.Busy() {
			ready = false
		}
		if ready {
			return true
		}

		t := time.NewTimer(retryWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

func (b *BackgroundExtension) watchLoop(ctx context.Context, done chan struct{}) {
	defer func() {
		b.mu.Lock()
		if b.done == done {
			b.watching = false
			b.cancel = nil
			b.done = nil
		}
		b.mu.Unlock()
		close(done)
	}()

	interval := b.pollInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if b.Manager != nil && b.Manager.EndedCount() > 0 {
			if !b.waitAgentReady(ctx, interval) {
				return
			}
			msgs := b.Ended()
			if len(msgs) > 0 {
				for _, msg := range msgs {
					line := firstLine(msg)
					if line != "" && b.UI != nil {
						b.UI.Write(line+"\n", core.WriteOptions{Color: "muted"})
					}
				}
				if b.Kernel != nil {
					_, _ = b.Kernel.Answer(ctx, strings.Join(msgs, "\n\n"), false)
				}
			}
		}

		b.mu.Lock()
		more := b.Manager != nil && (b.Manager.HasBackgroundSessions() || b.Manager.EndedCount() > 0)
		if !more {
			if b.done == done {
				b.watching = false
				b.cancel = nil
				b.done = nil
			}
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (b *BackgroundExtension) onStatuslineItems(call *core.Call) error {
	appendStatuslineItem(call, Item{
		Title: "terminals",
		Text:  b.StatusItem(),
	})
	return nil
}

// RegisterHooks registriert die Hooks agent.more, agent.turn, statusline, statusline.items und chat.end.
func (b *BackgroundExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.more", 0, b.onAgentMore)
	hooks.After("agent.turn", 0, b.onAgentTurn)
	hooks.After("statusline", 0, b.onStatusline)
	hooks.After("statusline.items", -2, b.onStatuslineItems)
	hooks.After("chat.end", 10, func(_ *core.Call) error {
		b.Stop()
		return nil
	})
}

// Plugin liefert das gebündelte background-Plugin für die PluginRegistry.
func (b *BackgroundExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "background",
		Meta: core.PluginMeta{
			Description: "Überwacht Background-Terminal-Sessions und speist Ergebnisse ein",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.more", 0, b.onAgentMore)
			reg.After("agent.turn", 0, b.onAgentTurn)
			reg.After("statusline", 0, b.onStatusline)
			reg.After("statusline.items", -2, b.onStatuslineItems)
			reg.After("chat.end", 10, func(_ *core.Call) error {
				b.Stop()
				return nil
			})
		},
	}
}
