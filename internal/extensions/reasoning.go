package extensions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// DefaultReasoningField ist der Standard-Feldpfad im Modell-Body für Reasoning-Stufen.
const DefaultReasoningField = "reasoning_effort"

// DefaultReasoningLevels listet die unterstützten Reasoning-Optionen.
var DefaultReasoningLevels = []string{
	"default",
	"none",
	"minimal",
	"low",
	"medium",
	"high",
	"xhigh",
	"max",
}

// ReasoningExtension stellt den Befehl /reasoning (Aliase /thinking, /effort) bereit.
type ReasoningExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	UI     *core.UI
}

// NewReasoningExtension erzeugt eine konfigurierte ReasoningExtension.
func NewReasoningExtension(cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) *ReasoningExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &ReasoningExtension{
		Config: cfg,
		Hooks:  hooks,
		UI:     ui,
	}
}

func (r *ReasoningExtension) hooks() *core.HookRegistry {
	if r != nil && r.Hooks != nil {
		return r.Hooks
	}
	return core.Hooks
}

func (r *ReasoningExtension) ui() *core.UI {
	if r != nil && r.UI != nil {
		return r.UI
	}
	return core.DefaultUI
}

func (r *ReasoningExtension) config() *core.Config {
	if r != nil && r.Config != nil {
		return r.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (r *ReasoningExtension) resolveCurrentProviderAndModel(ctx context.Context) (llm.Provider, string, error) {
	cfg := r.config()
	provName, modelID := activeProviderAndModel(cfg)
	var prov llm.Provider
	if provName != "" {
		if loaded, ok := llm.ProviderFromConfig(cfg, provName); ok {
			prov = loaded
		} else {
			prov = llm.Provider{Name: provName}
			prov.Normalize()
		}
	}
	initial := llm.Current{
		Provider: prov,
		Model:    modelID,
	}
	res, err := r.hooks().InvokeContext(ctx, "llm.current", func(_ context.Context, _ *core.Call) (any, error) {
		return initial, nil
	}, initial)
	if err != nil {
		return llm.Provider{}, "", err
	}
	switch cur := res.(type) {
	case llm.Current:
		return cur.Provider, cur.Model, nil
	case *llm.Current:
		if cur != nil {
			return cur.Provider, cur.Model, nil
		}
	}
	return prov, modelID, nil
}

// ReasoningFieldPath zerlegt das provider-spezifische reasoning.field (Fallback DefaultReasoningField)
// in einen verschachtelten Schlüsselpfad.
func ReasoningFieldPath(prov llm.Provider) ([]string, error) {
	return reasoningFieldPath(prov)
}

func reasoningFieldPath(prov llm.Provider) ([]string, error) {
	field := strings.TrimSpace(prov.Reasoning.Field)
	if field == "" {
		field = DefaultReasoningField
	}
	return splitSlashPath(field)
}

// AllowedReasoningLevels liefert die zulässigen Reasoning-Stufen für prov inklusive "default".
func AllowedReasoningLevels(prov llm.Provider) []string {
	return allowedReasoningLevels(prov)
}

func allowedReasoningLevels(prov llm.Provider) []string {
	if len(prov.Reasoning.Levels) == 0 {
		return append([]string(nil), DefaultReasoningLevels...)
	}
	levels := []string{"default"}
	for _, lvl := range prov.Reasoning.Levels {
		norm := strings.ToLower(strings.TrimSpace(lvl))
		if norm == "" || slices.Contains(levels, norm) {
			continue
		}
		levels = append(levels, norm)
	}
	return levels
}

// CurrentReasoningLevel liest die konfigurierte Reasoning-Stufe für provName/modelID aus cfg.
func CurrentReasoningLevel(cfg *core.Config, provName, modelID string, fieldPath []string) string {
	return currentReasoningLevel(cfg, provName, modelID, fieldPath)
}

func currentReasoningLevel(cfg *core.Config, provName, modelID string, fieldPath []string) string {
	if cfg == nil || provName == "" || modelID == "" {
		return "default"
	}
	fullPath := make([]string, 0, 5+len(fieldPath))
	fullPath = append(fullPath, "providers", provName, "models", modelID, "body")
	fullPath = append(fullPath, fieldPath...)
	val, ok := cfg.Get(fullPath...)
	if !ok || val == nil {
		return "default"
	}
	if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return fmt.Sprint(val)
}

func (r *ReasoningExtension) runReasoningCommand(ctx context.Context, args string) (int, error) {
	cfg := r.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	ui := r.ui()
	prov, modelID, err := r.resolveCurrentProviderAndModel(ctx)
	if err != nil {
		return 1, err
	}
	if strings.TrimSpace(prov.Name) == "" || strings.TrimSpace(modelID) == "" {
		return 1, errors.New("kein aktiver Provider oder kein aktives Modell konfiguriert (nutze /provider und /model)")
	}

	fieldPath, err := reasoningFieldPath(prov)
	if err != nil {
		return 1, err
	}
	allowed := allowedReasoningLevels(prov)
	fields := commandFieldArgs(ctx, args)

	if len(fields) == 0 {
		cur := currentReasoningLevel(cfg, prov.Name, modelID, fieldPath)
		if asking(ctx, r.hooks(), ui) {
			opts := r.reasoningCommand().Options
			choices := make([]Choice, len(allowed))
			for idx, lvl := range allowed {
				choices[idx] = Choice{
					Value:       lvl,
					Label:       lvl,
					Description: opts[lvl],
					Current:     lvl == cur,
				}
			}
			box := NewBox()
			box.Label = fmt.Sprintf("Reasoning (%s)", strings.Join(fieldPath, "/"))
			box.Choices = choices
			selected, cancelled, dlgErr := runDialog(ctx, r.hooks(), ui, box)
			if dlgErr != nil {
				return 1, dlgErr
			}
			if cancelled || strings.TrimSpace(selected) == "" {
				return 0, nil
			}
			fields = []string{selected}
		} else {
			ui.Write(fmt.Sprintf("Reasoning (%s): %s (Optionen: %s)\n", strings.Join(fieldPath, "/"), cur, strings.Join(allowed, ", ")), core.WriteOptions{})
			return 0, nil
		}
	}

	level := strings.ToLower(strings.TrimSpace(fields[0]))
	if !slices.Contains(allowed, level) {
		return 1, fmt.Errorf("ungültige Reasoning-Stufe %q (erlaubt: %s)", fields[0], strings.Join(allowed, ", "))
	}

	var stored any = level
	if level == "default" {
		stored = nil
	}

	targetPath := make([]string, 0, 5+len(fieldPath))
	targetPath = append(targetPath, "providers", prov.Name, "models", modelID, "body")
	targetPath = append(targetPath, fieldPath...)

	patch := buildNestedPatch(targetPath, stored)
	if err := cfg.Save(patch, true); err != nil {
		return 1, err
	}

	ui.Write(fmt.Sprintf("Reasoning (%s): %s\n", strings.Join(fieldPath, "/"), level), core.WriteOptions{})
	return 0, nil
}

func (r *ReasoningExtension) reasoningCommand() core.Command {
	return core.Command{
		Name:        "reasoning",
		Description: "Setzt oder zeigt die Reasoning-/Thinking-Stufe für das aktuelle Modell",
		Aliases:     []string{"thinking", "effort"},
		Options: map[string]string{
			"default": "Entfernt die Vorgabe (null im Modell-Body)",
			"none":    "Deaktiviert Reasoning",
			"minimal": "Minimales Reasoning",
			"low":     "Niedriges Reasoning",
			"medium":  "Mittleres Reasoning",
			"high":    "Hohes Reasoning",
			"xhigh":   "Sehr hohes Reasoning",
			"max":     "Maximales Reasoning",
		},
		Run: r.runReasoningCommand,
	}
}

// RegisterCommands registriert /reasoning (Aliase /thinking, /effort) in cmds.
func (r *ReasoningExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(r.reasoningCommand())
}

// Register registriert Commands von ReasoningExtension.
func (r *ReasoningExtension) Register(_ *core.HookRegistry, cmds *core.CommandRegistry) {
	r.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte reasoning-Plugin für die PluginRegistry.
func (r *ReasoningExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "reasoning",
		Meta: core.PluginMeta{
			Description: "Reasoning-Steuerung (/reasoning, /thinking, /effort)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.RegisterCommand(r.reasoningCommand())
		},
	}
}
