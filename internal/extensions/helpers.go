package extensions

import (
	"strings"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
)

func defaultExtensionDeps(hooks *core.HookRegistry, cmds *core.CommandRegistry, ui *core.UI) (*core.HookRegistry, *core.CommandRegistry, *core.UI) {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if cmds == nil {
		cmds = core.NewCommandRegistry()
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return hooks, cmds, ui
}

func LoadPromptTemplate(cfg *core.Config, promptName, assetPath, fallback string) string {
	if cfg != nil {
		if content, err := cfg.Prompt(promptName); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt(promptName); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile(assetPath); err == nil {
		return string(raw)
	}
	return fallback
}

func appendRenderedSection(call *core.Call, name string, order int, tmpl, placeholder, value string) {
	if call == nil || len(call.Args) == 0 {
		return
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil || strings.TrimSpace(value) == "" {
		return
	}
	rendered := strings.ReplaceAll(strings.TrimRight(tmpl, "\r\n"), placeholder, value)
	*dst = append(*dst, agent.Section{
		Name:  name,
		Text:  rendered,
		Order: order,
	})
}
