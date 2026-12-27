package extensions

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

func (i *InputExtension) historyInputs() []string {
	if i == nil || i.Store == nil {
		return nil
	}
	return i.Store.Inputs()
}

func (i *InputExtension) historyUp(box *Box) bool {
	inputs := i.historyInputs()
	if len(inputs) == 0 {
		return false
	}
	if box.histIdx == -1 {
		box.draft = box.Text
		box.histIdx = len(inputs) - 1
	} else if box.histIdx > 0 {
		box.histIdx--
	} else {
		return false
	}
	box.Text = sanitizeBoxText(inputs[box.histIdx])
	box.Pos = utf8.RuneCountInString(box.Text)
	box.Anchor = -1
	box.GoalCol = -1
	return true
}

func (i *InputExtension) historyDown(box *Box) bool {
	inputs := i.historyInputs()
	if box.histIdx == -1 {
		return false
	}
	if box.histIdx < len(inputs)-1 {
		box.histIdx++
		box.Text = sanitizeBoxText(inputs[box.histIdx])
	} else {
		box.histIdx = -1
		box.Text = sanitizeBoxText(box.draft)
	}
	box.Pos = utf8.RuneCountInString(box.Text)
	box.Anchor = -1
	box.GoalCol = -1
	return true
}

func (i *InputExtension) invokeKeyHook(ctx context.Context, box *Box, key KeyEvent) bool {
	hooks := i.hooks()
	if hooks == nil {
		return false
	}
	res, err := hooks.InvokeContext(ctx, "input.key", func(_ context.Context, _ *core.Call) (any, error) {
		return false, nil
	}, box, key)
	if err != nil {
		return false
	}
	handled, _ := res.(bool)
	return handled
}

func (i *InputExtension) invokePasteHook(ctx context.Context, text string) (string, error) {
	res, err := i.hooks().InvokeContext(ctx, "input.paste", func(_ context.Context, _ *core.Call) (any, error) {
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

// ProcessKey wendet ein KeyEvent auf box an und liefert (done, submittedText, err).
// Dispatch-Reihenfolge: 1. box.OnKey, 2. Hook "input.key" (z. B. s0lite/voice, paste, update),
// 3. keyHandler-Map (Input.On / global KEYS, z. B. steer), 4. Standard-Box-Handling.
func (i *InputExtension) ProcessKey(ctx context.Context, box *Box, key KeyEvent, cols int) (done bool, result string, err error) {
	box.ensureInit()
	box.syncPendingChoices()
	box.syncPendingText()
	contentWidth := boxContentWidth(cols)

	if box.OnKey != nil && box.OnKey(ctx, box, key) {
		box.syncPendingText()
		return false, "", nil
	}
	if i.invokeKeyHook(ctx, box, key) {
		box.syncPendingText()
		return false, "", nil
	}
	if fn := i.keyHandler(key.Name); fn != nil && fn(ctx, box, key) {
		box.syncPendingText()
		return false, "", nil
	}

	items, isChoiceMenu := i.menuItemsForBox(box)
	if len(items) > 0 {
		box.menuIdx = max(0, min(box.menuIdx, len(items)-1))
	}

	if box.KeysOnly {
		return processKeysOnlyKey(box, key, items)
	}

	switch key.Name {
	case "ctrl+c", "ctrl+d":
		return processCancelKey(box)
	case "esc":
		if !box.Session {
			return true, "", ErrDialogCancelled
		}
		return false, "", nil
	case "enter":
		return processEnterKey(box, items, isChoiceMenu)
	}

	if !i.processEditKey(ctx, box, key, items) {
		i.processNavigationKey(box, key, items, isChoiceMenu, contentWidth)
	}
	return false, "", nil
}

func processKeysOnlyKey(box *Box, key KeyEvent, items []menuItem) (bool, string, error) {
	switch key.Name {
	case "esc", "ctrl+c", "ctrl+d":
		return true, "", ErrDialogCancelled
	case "up":
		if len(items) > 0 && box.menuIdx > 0 {
			box.menuIdx--
			return false, "", nil
		}
	case "down":
		if len(items) > 0 && box.menuIdx < len(items)-1 {
			box.menuIdx++
			return false, "", nil
		}
	case "enter":
		if len(items) > 0 {
			return true, items[box.menuIdx].submitText, nil
		}
		if box.AllowEmpty {
			return true, box.Text, nil
		}
	}
	if box.AnyKey && key.Name != "" {
		return true, key.Name, nil
	}
	return false, "", nil
}

func processCancelKey(box *Box) (bool, string, error) {
	if !box.Session {
		return true, "", ErrDialogCancelled
	}
	if box.Text != "" {
		box.pushUndo("clear")
		box.Text = ""
		box.Pos = 0
		box.Anchor = -1
		box.GoalCol = -1
		box.histIdx = -1
		return false, "", nil
	}
	return true, "", io.EOF
}

func processEnterKey(box *Box, items []menuItem, isChoiceMenu bool) (bool, string, error) {
	if len(items) > 0 && (isChoiceMenu || strings.HasPrefix(box.Text, "/")) {
		return true, items[box.menuIdx].submitText, nil
	}
	if box.FreeInput && strings.TrimSpace(box.Text) != "" {
		return true, strings.TrimSpace(box.Text), nil
	}
	choices, _ := box.Snapshot()
	if len(choices) > 0 && len(items) == 0 && !box.FreeInput {
		box.setValidationNote("Keine Treffer (Filter anpassen oder Esc zum Abbrechen)")
		return false, "", nil
	}
	if box.Session && strings.TrimSpace(box.Text) == "" {
		return false, "", nil
	}
	if !box.Session && box.Validate != nil {
		if msg := box.Validate(box.Text); msg != "" {
			box.setValidationNote(msg)
			return false, "", nil
		}
	}
	return true, box.Text, nil
}

func (i *InputExtension) processEditKey(ctx context.Context, box *Box, key KeyEvent, items []menuItem) bool {
	switch key.Name {
	case "shift+enter", "alt+enter", "ctrl+j":
		choices, _ := box.Snapshot()
		if box.Session || len(choices) == 0 {
			box.clearValidationNote()
			box.Insert("\n")
		}
	case "tab":
		if len(items) > 0 {
			box.clearValidationNote()
			ins := sanitizeBoxText(items[box.menuIdx].insertText)
			box.pushUndo("complete")
			box.Text = ins
			box.Pos = utf8.RuneCountInString(ins)
			box.Anchor = -1
			box.GoalCol = -1
		}
	case "paste":
		box.clearValidationNote()
		if box.Session {
			replaced, pasteErr := i.invokePasteHook(ctx, key.Text)
			if pasteErr != nil {
				box.setValidationNote(fmt.Sprintf("Einfügen fehlgeschlagen: %s", pasteErr.Error()))
			} else if replaced != "" {
				box.Paste(replaced)
			}
		} else {
			box.Paste(key.Text)
		}
	case "char":
		box.clearValidationNote()
		box.Insert(string(key.Rune))
		box.menuIdx = 0
		box.menuScroll = 0
	case "backspace":
		box.clearValidationNote()
		box.Backspace()
		box.menuIdx = 0
		box.menuScroll = 0
	case "delete":
		box.clearValidationNote()
		box.Delete()
		box.menuIdx = 0
		box.menuScroll = 0
	case "ctrl+backspace", "alt+backspace", "ctrl+w":
		box.clearValidationNote()
		box.DeleteWordLeft()
		box.menuIdx = 0
		box.menuScroll = 0
	case "ctrl+delete", "alt+d":
		box.clearValidationNote()
		box.DeleteWordRight()
		box.menuIdx = 0
		box.menuScroll = 0
	case "ctrl+z":
		box.clearValidationNote()
		box.Undo()
	case "ctrl+y", "ctrl+shift+z":
		box.clearValidationNote()
		box.Redo()
	default:
		return false
	}
	return true
}

func (i *InputExtension) processNavigationKey(box *Box, key KeyEvent, items []menuItem, isChoiceMenu bool, contentWidth int) {
	switch key.Name {
	case "left":
		box.MoveLeft(false)
	case "shift+left":
		box.MoveLeft(true)
	case "right":
		box.MoveRight(false)
	case "shift+right":
		box.MoveRight(true)
	case "ctrl+left", "alt+left", "alt+b":
		box.MoveWordLeft(false)
	case "ctrl+shift+left":
		box.MoveWordLeft(true)
	case "ctrl+right", "alt+right", "alt+f":
		box.MoveWordRight(false)
	case "ctrl+shift+right":
		box.MoveWordRight(true)
	case "home":
		box.MoveHome(contentWidth, false)
	case "shift+home":
		box.MoveHome(contentWidth, true)
	case "end":
		box.MoveEnd(contentWidth, false)
	case "shift+end":
		box.MoveEnd(contentWidth, true)
	default:
		i.processVerticalKey(box, key, items, isChoiceMenu, contentWidth)
	}
}

func (i *InputExtension) processVerticalKey(box *Box, key KeyEvent, items []menuItem, isChoiceMenu bool, contentWidth int) {
	switch key.Name {
	case "ctrl+home", "ctrl+up":
		if len(items) > 0 && isChoiceMenu {
			box.menuIdx = 0
		} else {
			box.MoveStart(false)
		}
	case "ctrl+shift+home", "ctrl+shift+up":
		box.MoveStart(true)
	case "ctrl+end", "ctrl+down":
		if len(items) > 0 && isChoiceMenu {
			box.menuIdx = len(items) - 1
		} else {
			box.MoveFinish(false)
		}
	case "ctrl+shift+end", "ctrl+shift+down":
		box.MoveFinish(true)
	case "up":
		if len(items) > 0 {
			if box.menuIdx > 0 {
				box.menuIdx--
			}
			return
		}
		if !box.MoveUp(contentWidth, false) && box.Session {
			i.historyUp(box)
		}
	case "shift+up":
		box.MoveUp(contentWidth, true)
	case "down":
		if len(items) > 0 {
			if box.menuIdx < len(items)-1 {
				box.menuIdx++
			}
			return
		}
		if !box.MoveDown(contentWidth, false) && box.Session {
			i.historyDown(box)
		}
	case "shift+down":
		box.MoveDown(contentWidth, true)
	}
}

type readChunk struct {
	data []byte
	err  error
}

type stdinPump struct {
	mu       sync.Mutex
	r        io.Reader
	reqCh    chan struct{}
	resCh    chan readChunk
	inFlight bool
	closed   bool
	leftover []byte
}
