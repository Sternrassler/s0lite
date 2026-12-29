package core

import (
	"context"
	"errors"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"strings"
	"sync"
)

// ErrDialogCancelled wird zurückgegeben, wenn ein interaktiver Dialog per Esc/Ctrl+C/Ctrl+D abgebrochen wurde.
var ErrDialogCancelled = errors.New("Dialog abgebrochen")

// Choice beschreibt eine auswählbare Option in einem interaktiven Dialog.
type Choice struct {
	Value       string
	Label       string
	Description string
	Current     bool
}

// DialogLabeler liefert das Label einer Dialog-Box (z. B. *core.DialogBox oder *extensions.Box).
type DialogLabeler interface {
	DialogLabel() string
}

// DialogBox (alias Box) beschreibt den schmalen, paketübergreifenden Zustand eines interaktiven Dialogs.
type DialogBox struct {
	Label      string
	Text       string
	Secret     bool
	KeysOnly   bool
	AllowEmpty bool
	AnyKey     bool
	FreeInput  bool
	Choices    []Choice
	Note       string
	OnResize   func(cols, rows int)
	Validate   func(value string) string

	mu                sync.Mutex
	refreshCh         chan struct{}
	pendingChoiceSync bool
	pendingText       string
	hasPendingText    bool
}

// Box ist ein Alias für DialogBox.
type Box = DialogBox

// NewDialogBox erzeugt eine initialisierte DialogBox-Instanz.
func NewDialogBox() *DialogBox {
	return &DialogBox{
		refreshCh: make(chan struct{}, 1),
	}
}

// NewBox erzeugt eine initialisierte Box-Instanz.
func NewBox() *Box {
	return NewDialogBox()
}

func sanitizeDialogText(s string) string {
	cleaned := termtext.SanitizeTerminalText(s)
	cleaned = strings.ReplaceAll(cleaned, "\t", "    ")
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// DialogLabel liefert das bereinigte Label der DialogBox threadsicher.
func (b *DialogBox) DialogLabel() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	label := b.Label
	b.mu.Unlock()
	return sanitizeDialogText(label)
}

func sanitizeDialogChoices(choices []Choice) []Choice {
	if len(choices) == 0 {
		return nil
	}
	out := make([]Choice, len(choices))
	for i, ch := range choices {
		ch.Label = sanitizeDialogText(ch.Label)
		ch.Description = sanitizeDialogText(ch.Description)
		out[i] = ch
	}
	return out
}

// ConsumeInitialText liefert den Starttext (oder einen bereits gesetzten SetText-Wert) threadsicher.
func (b *DialogBox) ConsumeInitialText() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hasPendingText {
		text := b.pendingText
		b.pendingText = ""
		b.hasPendingText = false
		return text
	}
	return sanitizeDialogText(b.Text)
}

// Snapshot liefert eine threadsichere Kopie von Choices und Note.
func (b *DialogBox) Snapshot() ([]Choice, string) {
	if b == nil {
		return nil, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var choices []Choice
	if len(b.Choices) > 0 {
		choices = make([]Choice, len(b.Choices))
		copy(choices, b.Choices)
	}
	return choices, b.Note
}

// SetText aktualisiert den Eingabetext einer laufenden DialogBox threadsicher und signalisiert ein Refresh.
func (b *DialogBox) SetText(text string) {
	if b == nil {
		return
	}
	clean := sanitizeDialogText(text)
	b.mu.Lock()
	b.pendingText = clean
	b.hasPendingText = true
	if b.refreshCh == nil {
		b.refreshCh = make(chan struct{}, 1)
	}
	ch := b.refreshCh
	b.mu.Unlock()

	select {
	case ch <- struct{}{}:
	default:
	}
}

// SetUpdate aktualisiert Choices und Note einer laufenden DialogBox threadsicher und signalisiert ein Refresh.
func (b *DialogBox) SetUpdate(choices []Choice, note string) {
	if b == nil {
		return
	}
	cleanNote := sanitizeDialogText(note)
	var cleanChoices []Choice
	if choices != nil {
		cleanChoices = sanitizeDialogChoices(choices)
	}
	b.mu.Lock()
	if choices != nil {
		b.Choices = cleanChoices
		b.pendingChoiceSync = true
	}
	b.Note = cleanNote
	if b.refreshCh == nil {
		b.refreshCh = make(chan struct{}, 1)
	}
	ch := b.refreshCh
	b.mu.Unlock()

	select {
	case ch <- struct{}{}:
	default:
	}
}

// RefreshNotify liefert einen Kanal, der bei threadsicheren Updates signalisiert wird.
func (b *DialogBox) RefreshNotify() <-chan struct{} {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.refreshCh == nil {
		b.refreshCh = make(chan struct{}, 1)
	}
	ch := b.refreshCh
	b.mu.Unlock()
	return ch
}

// ConsumePendingText liefert und löscht einen ausstehenden SetText-Wert.
func (b *DialogBox) ConsumePendingText() (string, bool) {
	if b == nil {
		return "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasPendingText {
		return "", false
	}
	text := b.pendingText
	b.pendingText = ""
	b.hasPendingText = false
	return text, true
}

// ConsumePendingChoices liefert und löscht eine ausstehende SetUpdate-Auswahlliste.
func (b *DialogBox) ConsumePendingChoices() ([]Choice, string, bool) {
	if b == nil {
		return nil, "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.pendingChoiceSync {
		return nil, b.Note, false
	}
	b.pendingChoiceSync = false
	var choices []Choice
	if len(b.Choices) > 0 {
		choices = make([]Choice, len(b.Choices))
		copy(choices, b.Choices)
	}
	return choices, b.Note, true
}

type suppressAskingContextKey struct{}

// WithAskingSuppressed markiert ctx so, dass interaktive Rückfragen (input.asking) deaktiviert sind.
func WithAskingSuppressed(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, suppressAskingContextKey{}, true)
}

// IsAskingSuppressed meldet, ob interaktive Rückfragen für ctx unterdrückt sind.
func IsAskingSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(suppressAskingContextKey{}).(bool)
	return v
}

// Asking prüft über den Hook "input.asking" (oder bei hooks == nil über den UI-Asking-Callback),
// ob interaktive Dialoge möglich sind.
func Asking(ctx context.Context, hooks *HookRegistry, ui *UI) bool {
	if IsAskingSuppressed(ctx) {
		return false
	}
	if hooks == nil {
		if ui == nil {
			return false
		}
		if fn := ui.askingFunc(); fn != nil {
			return fn()
		}
		return ui.TTY() && ui.StdinIsTTY()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := hooks.InvokeContext(ctx, HookInputAsking, func(_ context.Context, _ *Call) (any, error) {
		return false, nil
	}, ui)
	if err != nil {
		return false
	}
	b, _ := res.(bool)
	return b
}

// RunDialog führt box über den Hook "input.run" (oder bei hooks == nil über den UI-Dialog-Callback) aus
// und liefert (Ergebnis, Abgebrochen, Fehler).
func RunDialog(ctx context.Context, hooks *HookRegistry, ui *UI, box *DialogBox) (string, bool, error) {
	if box == nil {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if hooks == nil {
		if ui != nil && ui.HasRunDialogFunc() {
			res, err := ui.RunDialog(ctx, box)
			if err != nil {
				if errors.Is(err, ErrDialogCancelled) || errors.Is(err, io.EOF) {
					return "", true, nil
				}
				return "", false, err
			}
			return res, false, nil
		}
		return "", false, nil
	}
	res, err := hooks.InvokeContext(ctx, HookInputRun, func(_ context.Context, _ *Call) (any, error) {
		return "", ErrDialogCancelled
	}, box, ui)
	if err != nil {
		if errors.Is(err, ErrDialogCancelled) || errors.Is(err, io.EOF) {
			return "", true, nil
		}
		return "", false, err
	}
	s, _ := res.(string)
	return s, false, nil
}
