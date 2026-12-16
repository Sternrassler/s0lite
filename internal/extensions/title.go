package extensions

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

// TitleExtension stellt den Befehl /title [<text>] zum Lesen und Setzen von meta["title"] bereit.
type TitleExtension struct {
	Store *chat.Store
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
	if t != nil && t.UI != nil {
		return t.UI
	}
	return core.DefaultUI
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

	if text == "" {
		title := strings.TrimSpace(t.Store.Title())
		if title == "" {
			ui.Write("No title\n", core.WriteOptions{})
			return 0, nil
		}
		ui.Write(title+"\n", core.WriteOptions{})
		return 0, nil
	}

	if err := t.Store.Update("title", text); err != nil {
		return 1, err
	}
	ui.Write(fmt.Sprintf("Title: %s\n", text), core.WriteOptions{})
	return 0, nil
}

func (t *TitleExtension) titleCommand() core.Command {
	return core.Command{
		Name:        "title",
		Description: "Zeigt oder setzt den Titel des aktuellen Chats (<text>)",
		Run:         t.runTitleCommand,
	}
}

// RegisterCommands registriert /title in cmds.
func (t *TitleExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(t.titleCommand())
}

// Register registriert Commands der TitleExtension.
func (t *TitleExtension) Register(_ *core.HookRegistry, cmds *core.CommandRegistry) {
	t.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte title-Plugin für die PluginRegistry.
func (t *TitleExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "title",
		Meta: core.PluginMeta{
			Description: "Chat-Titel setzen und anzeigen (/title)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.RegisterCommand(t.titleCommand())
		},
	}
}
