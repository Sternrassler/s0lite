package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
)

// TitleExtension stellt den Befehl /title [<text>] zum Lesen und Setzen von meta["title"] bereit.
type TitleExtension struct {
	Store *chat.Store
	Hooks *core.HookRegistry
	UI    *core.UI
}

// NewTitleExtension erzeugt eine konfigurierte TitleExtension.
func NewTitleExtension(store *chat.Store, ui *core.UI) *TitleExtension {
	if ui == nil {
		ui = core.DefaultUI
	}
	return &TitleExtension{
		Store: store,
		UI:    ui,
	}
}

func (t *TitleExtension) ui() *core.UI {
	if t == nil {
		return core.DefaultUI
	}
	return core.ResolveUI(t.UI)
}

func (t *TitleExtension) hooks() *core.HookRegistry {
	if t != nil && t.Hooks != nil {
		return t.Hooks
	}
	if t != nil && t.Store != nil && t.Store.Hooks != nil {
		return t.Store.Hooks
	}
	return nil
}

func (t *TitleExtension) runTitleCommand(ctx context.Context, args string) (int, error) {
	if t == nil || t.Store == nil {
		return 1, errors.New("kein aktiver Chat-Store verfügbar")
	}
	ui := t.ui()

	var text string
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		text = strings.TrimSpace(strings.Join(raw, " "))
	} else {
		text = strings.TrimSpace(args)
	}

	if text != "" {
		return t.applyTitle(ui, text)
	}

	title := strings.TrimSpace(t.Store.Title())
	if !core.Asking(ctx, t.hooks(), ui) {
		if title == "" {
			ui.Write("No title\n", core.WriteOptions{})
			return 0, nil
		}
		ui.Write(title+"\n", core.WriteOptions{})
		return 0, nil
	}

	box := tui.NewBox()
	box.Label = "Title"
	box.Text = title
	box.Pos = utf8.RuneCountInString(title)
	box.AllowEmpty = true
	entered, cancelled, err := tui.RunHookDialog(ctx, t.hooks(), ui, box)
	if err != nil {
		return 1, err
	}
	if cancelled {
		return 0, nil
	}
	return t.applyTitle(ui, strings.TrimSpace(entered))
}

func (t *TitleExtension) applyTitle(ui *core.UI, title string) (int, error) {
	if title == "" {
		if err := t.Store.Update("title", nil); err != nil {
			return 1, err
		}
		ui.Write("No title\n", core.WriteOptions{})
		return 0, nil
	}
	if err := t.Store.Update("title", title); err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Title: %s\n", title), core.WriteOptions{})
	return 0, nil
}

func (t *TitleExtension) titleCommand() core.Command {
	return core.Command{
		Name:        "title",
		Description: "Zeigt oder setzt den Titel des aktuellen Chats (<text>)",
		Run:         t.runTitleCommand,
	}
}

func (t *TitleExtension) onStatuslineItems(call *core.Call) error {
	text := ""
	if t != nil && t.Store != nil {
		if title := strings.TrimSpace(t.Store.Title()); title != "" {
			text = "T " + title
		}
	}
	core.AppendStatusItem(call, core.StatusItem{
		Title: "title",
		Text:  text,
	})
	return nil
}

// Plugin liefert das gebündelte title-Plugin für die PluginRegistry.
func (t *TitleExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "title",
		Meta: core.PluginMeta{
			Description: "Chat-Titel setzen und anzeigen (/title)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After(core.HookStatuslineItems, 0, t.onStatuslineItems)
			reg.RegisterCommand(t.titleCommand())
		},
	}
}
