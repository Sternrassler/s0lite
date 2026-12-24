package extensions

import (
	"context"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

type InputExtension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	UI       *core.UI

	// Live enthält veränderliche Zeilen über der Box. SGR- und Cut-Sequenzen bleiben
	// beim Rendern erhalten; Aufrufer müssen nicht vertrauenswürdigen Text vorab
	// (z. B. via core.SanitizeTerminalText) bereinigen.
	Live       []string
	Keys       map[string]KeyHandler
	AskingFunc func() bool

	installMu      sync.Mutex
	mu             sync.Mutex
	screen         *Screen
	activeBox      *Box
	installed      bool
	origStdout     io.Writer
	origStderr     io.Writer
	lastCols       int
	lastRows       int
	winchStop      func()
	refreshCh      chan struct{}
	pump           *stdinPump
	rawModeDepth   int
	rawModeEnable  func(uintptr) (*termiosState, error)
	rawModeRestore func(uintptr, *termiosState) error
	suppressAsking atomic.Int32
	prefillText    string
	hasPrefill     bool
}

// NewInputExtension erzeugt eine konfigurierte InputExtension.
func NewInputExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ui *core.UI,
) *InputExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &InputExtension{
		Config:    cfg,
		Hooks:     hooks,
		Commands:  cmds,
		Kernel:    kernel,
		Store:     store,
		UI:        ui,
		Keys:      make(map[string]KeyHandler),
		refreshCh: make(chan struct{}, 4),
	}
}

func (i *InputExtension) hooks() *core.HookRegistry {
	if i != nil && i.Hooks != nil {
		return i.Hooks
	}
	return core.Hooks
}

func (i *InputExtension) commands() *core.CommandRegistry {
	if i != nil && i.Commands != nil {
		return i.Commands
	}
	if i != nil && i.Kernel != nil && i.Kernel.Commands != nil {
		return i.Kernel.Commands
	}
	return core.Commands
}

func (i *InputExtension) ui() *core.UI {
	if i != nil && i.UI != nil {
		return i.UI
	}
	return core.DefaultUI
}

var _ core.InputPort = (*InputExtension)(nil)

// On registriert einen benutzerdefinierten Key-Handler auf dieser InputExtension.
func (i *InputExtension) On(keyName string, handler KeyHandler) {
	if i == nil || handler == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(keyName))
	if name == "" {
		return
	}
	i.mu.Lock()
	if i.Keys == nil {
		i.Keys = make(map[string]KeyHandler)
	}
	i.Keys[name] = handler
	i.mu.Unlock()
}

// OnKey registriert einen box-unabhängigen Key-Handler auf dieser InputExtension.
func (i *InputExtension) OnKey(keyName string, handler core.KeyHandler) {
	if i == nil || handler == nil {
		return
	}
	i.On(keyName, func(ctx context.Context, _ *Box, key KeyEvent) bool {
		return handler(ctx, key)
	})
}

func (i *InputExtension) keyHandler(keyName string) KeyHandler {
	name := strings.ToLower(strings.TrimSpace(keyName))
	if name == "" {
		return nil
	}
	if i != nil {
		i.mu.Lock()
		fn := i.Keys[name]
		i.mu.Unlock()
		if fn != nil {
			return fn
		}
	}
	return getGlobalKeyHandler(name)
}

// SuppressAsking unterdrückt Asking() referenzgezählt (z. B. während Remote-IPC-Befehlen)
// und liefert eine Restore-Funktion.
func (i *InputExtension) SuppressAsking() func() {
	if i == nil {
		return func() {}
	}
	i.suppressAsking.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			i.suppressAsking.Add(-1)
		})
	}
}

// ActiveBox liefert die aktuell laufende Eingabe- oder Dialog-Box.
func (i *InputExtension) ActiveBox() *Box {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.activeBox
}

// HasMenu meldet, ob für box aktuell ein offenes Command- oder Choice-Menü vorliegt.
func (i *InputExtension) HasMenu(box *Box) bool {
	if i == nil || box == nil {
		return false
	}
	items, _ := i.menuItemsForBox(box)
	return len(items) > 0
}

// Asking meldet, ob interaktive Dialoge über Terminal-Eingabe möglich sind.
func (i *InputExtension) Asking() bool {
	if i == nil || i.suppressAsking.Load() > 0 {
		return false
	}
	if i.AskingFunc != nil {
		return i.AskingFunc()
	}
	u := i.ui()
	return u != nil && u.TTY() && u.StdinIsTTY()
}

// Screen gibt den aktiven Screen-Wrapper zurück (oder legt ihn bei Bedarf an).
func (i *InputExtension) Screen() *Screen {
	if i == nil {
		return NewScreen(io.Discard)
	}
	i.mu.Lock()
	if i.screen != nil {
		s := i.screen
		i.mu.Unlock()
		return s
	}
	i.mu.Unlock()

	out := io.Writer(io.Discard)
	if u := i.ui(); u != nil {
		if stdout, _ := u.Writers(); stdout != nil {
			out = stdout
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.screen == nil {
		s := NewScreen(out)
		s.onRedraw = i.Refresh
		s.onLayout = i.layoutForScreen
		i.screen = s
	} else if i.screen.onLayout == nil {
		i.screen.onLayout = i.layoutForScreen
	}
	return i.screen
}

func (i *InputExtension) layoutForScreen(text, mark string) string {
	return i.LayoutMarked(text, mark, i.ui().Columns())
}

// LayoutMarked formatiert markierte Ausgaben über den Hook "input.layout" auf die Zielbreite.
func (i *InputExtension) LayoutMarked(text, mark string, width int) string {
	if i == nil {
		return text
	}
	if width <= 0 {
		width = i.ui().Columns()
	}
	res, err := i.hooks().Invoke("input.layout", func(c *core.Call) (any, error) {
		t, _ := c.Args[0].(string)
		w, _ := c.Args[2].(int)
		if w <= 0 {
			w = width
		}
		if t == "" {
			return "", nil
		}
		trailingNL := strings.HasSuffix(t, "\n")
		trimmed := strings.TrimSuffix(t, "\n")
		wrapped := Wrap(trimmed, w)
		out := strings.Join(wrapped, "\n")
		if trailingNL {
			out += "\n"
		}
		return out, nil
	}, text, mark, width)
	if err != nil {
		return text
	}
	if s, ok := res.(string); ok {
		return s
	}
	return text
}

// SetLive setzt die veränderlichen Live-Zeilen über der Box threadsicher und stößt ein Refresh an.
func (i *InputExtension) SetLive(lines []string) {
	if i == nil {
		return
	}
	var cp []string
	if len(lines) > 0 {
		cp = make([]string, len(lines))
		copy(cp, lines)
	}
	i.mu.Lock()
	i.Live = cp
	i.mu.Unlock()
	i.Refresh()
}

// ClearLive leert die Live-Zeilen threadsicher und stößt ein Refresh an.
func (i *InputExtension) ClearLive() {
	i.SetLive(nil)
}

// LiveLines liefert eine threadsichere Kopie der aktuellen Live-Zeilen.
func (i *InputExtension) LiveLines() []string {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.Live) == 0 {
		return nil
	}
	cp := make([]string, len(i.Live))
	copy(cp, i.Live)
	return cp
}

// Above sammelt optionale Zeilen über der Box über den Hook "input.above".
// SGR- und Cut-Sequenzen bleiben beim Rendern erhalten; Hook-Geber sind dafür
// verantwortlich, nicht vertrauenswürdigen Text vorab zu bereinigen (z. B. via core.SanitizeTerminalText).
func (i *InputExtension) Above(box *Box) []string {
	return i.collectHookLines("input.above", box)
}

// Notes sammelt optionale Notiz-Zeilen über der Box über den Hook "input.notes".
// SGR- und Cut-Sequenzen bleiben beim Rendern erhalten; Hook-Geber sind dafür
// verantwortlich, nicht vertrauenswürdigen Text vorab zu bereinigen (z. B. via core.SanitizeTerminalText).
func (i *InputExtension) Notes() []string {
	return i.collectHookLines("input.notes", nil)
}

// Hints liefert Hinweiszeilen unter der Box über den Hook "input.hints".
func (i *InputExtension) Hints(box *Box) []string {
	var defaults []string
	var hasChoices bool
	if box != nil {
		choices, _ := box.Snapshot()
		hasChoices = len(choices) > 0
	}
	if box != nil && box.Session {
		defaults = []string{"↵ Send  ⇧↵ Line  / Commands  ↑ Previous  ^Z Undo  ^Y Redo"}
	} else if box != nil && box.KeysOnly && box.AnyKey {
		defaults = []string{"Press any key to exit"}
	} else if box != nil && box.FreeInput {
		if hasChoices {
			defaults = []string{"↵ Select  ↑↓ Navigate  Type custom ID  Esc Cancel"}
		} else {
			defaults = []string{"Type ID  ↵ Confirm  Esc Cancel"}
		}
	} else if hasChoices {
		defaults = []string{"↵ Select  ↑↓ Navigate  Esc Cancel"}
	} else {
		defaults = []string{"↵ Confirm  Esc Cancel"}
	}
	res, err := i.hooks().Invoke("input.hints", func(c *core.Call) (any, error) {
		if len(c.Args) > 1 {
			if passed, ok := c.Args[1].([]string); ok {
				return passed, nil
			}
		}
		return defaults, nil
	}, box, defaults)
	if err != nil {
		return defaults
	}
	return coerceStringSlice(res)
}

func (i *InputExtension) collectHookLines(hookName string, arg any) []string {
	var initial []string
	var args []any
	if arg != nil {
		args = []any{arg, &initial}
	} else {
		args = []any{&initial}
	}
	res, err := i.hooks().Invoke(hookName, func(_ *core.Call) (any, error) {
		return nil, nil
	}, args...)
	if err != nil {
		return initial
	}
	lines := coerceStringSlice(res)
	if len(lines) == 0 {
		return initial
	}
	if len(initial) > 0 {
		return append(initial, lines...)
	}
	return lines
}

func coerceStringSlice(v any) []string {
	switch val := v.(type) {
	case nil:
		return nil
	case []string:
		return append([]string(nil), val...)
	case string:
		if val == "" {
			return nil
		}
		return []string{val}
	default:
		return nil
	}
}

// Refresh signalisiert dem aktiven Input-/Dialog-Loop eine Neuzeichnung.
func (i *InputExtension) Refresh() {
	if i == nil {
		return
	}
	i.mu.Lock()
	ch := i.refreshCh
	ab := i.activeBox
	i.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if ab != nil && ab.refreshCh != nil {
		select {
		case ab.refreshCh <- struct{}{}:
		default:
		}
	}
}

// Prefill setzt text als Vorbelegung für die laufende oder nächste Session-Eingabebox.
func (i *InputExtension) Prefill(text string) {
	if i == nil {
		return
	}
	clean := sanitizeBoxText(text)
	i.mu.Lock()
	ab := i.activeBox
	if ab != nil && ab.Session {
		i.mu.Unlock()
		ab.SetText(clean)
		i.Refresh()
		return
	}
	i.prefillText = clean
	i.hasPrefill = true
	i.mu.Unlock()
}

// Resized zeichnet den gespeicherten Scrollback via Store.Redraw (oder box.OnResize) neu und aktualisiert die Box.
func (i *InputExtension) Resized() {
	if i == nil {
		return
	}
	if ab := i.ActiveBox(); ab != nil && ab.OnResize != nil {
		cols, rows := i.ui().Size()
		ab.OnResize(cols, rows)
		i.Refresh()
		return
	}
	if i.Store != nil {
		i.Store.Redraw()
	}
	i.Refresh()
}

// HandleResize klassifiziert eine Größenänderung:
// Breitenänderung oder Box höher als Fenster -> Resized(), reine Höhenänderung -> Refresh().
func (i *InputExtension) HandleResize(newCols, newRows, boxHeight int) (didRedraw bool) {
	if i == nil {
		return false
	}
	i.mu.Lock()
	prevCols := i.lastCols
	prevRows := i.lastRows
	i.lastCols = newCols
	i.lastRows = newRows
	ab := i.activeBox
	i.mu.Unlock()

	if prevCols != newCols || (newRows > 0 && boxHeight > newRows) {
		if ab != nil && ab.OnResize != nil {
			ab.OnResize(newCols, newRows)
			i.Refresh()
			return true
		}
		i.Resized()
		return true
	}
	if prevRows != newRows {
		if ab != nil && ab.OnResize != nil {
			ab.OnResize(newCols, newRows)
		}
		i.Refresh()
	}
	return false
}

func (i *InputExtension) startResizeWatcher(ctx context.Context, boxHeightFn func() int) func() {
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGWINCH)
	done := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
			signal.Stop(sigCh)
		}()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-sigCh:
				if timer == nil {
					timer = time.NewTimer(SETTLE)
					timerC = timer.C
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(SETTLE)
				}
			case <-timerC:
				timer = nil
				timerC = nil
				cols, rows := i.ui().Size()
				bh := 0
				if boxHeightFn != nil {
					bh = boxHeightFn()
				}
				i.HandleResize(cols, rows, bh)
			}
		}
	}()

	return func() {
		stopOnce.Do(func() {
			close(done)
		})
	}
}
