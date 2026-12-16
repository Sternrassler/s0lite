package extensions

import (
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
)

// TodayExtension registriert die System-Prompt-Section "date" über prompts/date.md
// mit dem aktuellen Datum im Format YYYY-MM-DD.
type TodayExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Now    func() time.Time
}

// NewTodayExtension erzeugt eine konfigurierte TodayExtension.
func NewTodayExtension(cfg *core.Config, hooks *core.HookRegistry) *TodayExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	return &TodayExtension{
		Config: cfg,
		Hooks:  hooks,
		Now:    time.Now,
	}
}

func (t *TodayExtension) config() *core.Config {
	if t != nil && t.Config != nil {
		return t.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (t *TodayExtension) now() time.Time {
	if t != nil && t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *TodayExtension) loadPromptTemplate() string {
	if cfg := t.config(); cfg != nil {
		if content, err := cfg.Prompt("date"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("date"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/date.md"); err == nil {
		return string(raw)
	}
	return "Today is {date}."
}

func (t *TodayExtension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	tmpl := strings.TrimRight(t.loadPromptTemplate(), "\r\n")
	dateStr := t.now().Format("2006-01-02")
	rendered := strings.ReplaceAll(tmpl, "{date}", dateStr)
	*dst = append(*dst, agent.Section{
		Name:  "date",
		Text:  rendered,
		Order: 0,
	})
	return nil
}

// RegisterHooks registriert die Section "date" am Hook agent.sections.
func (t *TodayExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("agent.sections", 0, t.onAgentSections)
}

// Register registriert die Hooks der TodayExtension.
func (t *TodayExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	t.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte today-Plugin für die PluginRegistry.
func (t *TodayExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "today",
		Meta: core.PluginMeta{
			Description: "System-Prompt-Section date (YYYY-MM-DD)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("agent.sections", 0, t.onAgentSections)
		},
	}
}
