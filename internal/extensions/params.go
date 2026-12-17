package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

// ParamsExtension verwaltet Request-Body-Parameter je Provider/Modell über den Hook
// llm.current und den Befehl /params.
type ParamsExtension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	UI     *core.UI
}

// NewParamsExtension erzeugt eine konfigurierte ParamsExtension.
func NewParamsExtension(cfg *core.Config, hooks *core.HookRegistry, ui *core.UI) *ParamsExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &ParamsExtension{
		Config: cfg,
		Hooks:  hooks,
		UI:     ui,
	}
}

func (p *ParamsExtension) hooks() *core.HookRegistry {
	if p != nil && p.Hooks != nil {
		return p.Hooks
	}
	return core.Hooks
}

func (p *ParamsExtension) ui() *core.UI {
	if p != nil && p.UI != nil {
		return p.UI
	}
	return core.DefaultUI
}

func (p *ParamsExtension) config() *core.Config {
	if p != nil && p.Config != nil {
		return p.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func cloneParamValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = cloneParamValue(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = cloneParamValue(item)
		}
		return out
	default:
		return val
	}
}

func cleanParamsMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if v == nil {
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			cleaned := cleanParamsMap(sub)
			if len(cleaned) == 0 {
				continue
			}
			out[k] = cleaned
			continue
		}
		out[k] = cloneParamValue(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// CleanParams entfernt rekursiv alle nil/null-Werte sowie leere Objekte ({})
// aus einer Parameter-Map und gibt eine bereinigte Kopie zurück.
func CleanParams(m map[string]any) map[string]any {
	cleaned := cleanParamsMap(m)
	if cleaned == nil {
		return map[string]any{}
	}
	return cleaned
}

func mapAtPath(cfg *core.Config, path ...string) map[string]any {
	if cfg == nil {
		return nil
	}
	v, ok := cfg.Get(path...)
	if !ok {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

// MergeBody führt providerBody, providers.<name>.body, providers.<name>.models.<id>.body
// sowie extraBody zusammen und bereinigt rekursiv null und {}.
func MergeBody(cfg *core.Config, providerName, modelID string, providerBody, extraBody map[string]any) map[string]any {
	var merged map[string]any
	if len(providerBody) > 0 {
		merged = core.DeepMerge(merged, providerBody)
	}
	if cfg != nil && strings.TrimSpace(providerName) != "" {
		if provCfgBody := mapAtPath(cfg, "providers", providerName, "body"); len(provCfgBody) > 0 {
			merged = core.DeepMerge(merged, provCfgBody)
		}
		if strings.TrimSpace(modelID) != "" {
			if modelCfgBody := mapAtPath(cfg, "providers", providerName, "models", modelID, "body"); len(modelCfgBody) > 0 {
				merged = core.DeepMerge(merged, modelCfgBody)
			}
		}
	}
	if len(extraBody) > 0 {
		merged = core.DeepMerge(merged, extraBody)
	}
	return CleanParams(merged)
}

// ActiveProviderAndModel liest den aktuell konfigurierten Provider-Namen und das Modell aus cfg.
func ActiveProviderAndModel(cfg *core.Config) (string, string) {
	return activeProviderAndModel(cfg)
}

func activeProviderAndModel(cfg *core.Config) (string, string) {
	if cfg == nil {
		return "", ""
	}
	var provName, modelID string
	if v, ok := cfg.Get("provider"); ok {
		if s, ok := v.(string); ok {
			provName = strings.TrimSpace(s)
		}
	}
	if v, ok := cfg.Get("model"); ok {
		switch val := v.(type) {
		case string:
			modelID = strings.TrimSpace(val)
		case map[string]any:
			if name, ok := val["name"].(string); ok {
				modelID = strings.TrimSpace(name)
			}
		}
	}
	if modelID == "" && provName != "" {
		if v, ok := cfg.Get("providers", provName, "model"); ok {
			if s, ok := v.(string); ok {
				modelID = strings.TrimSpace(s)
			}
		}
	}
	return provName, modelID
}

func (p *ParamsExtension) resolveCurrent(ctx context.Context) (llm.Current, error) {
	cfg := p.config()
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
	res, err := p.hooks().InvokeContext(ctx, "llm.current", func(_ context.Context, _ *core.Call) (any, error) {
		return initial, nil
	}, initial)
	if err != nil {
		return llm.Current{}, err
	}
	switch cur := res.(type) {
	case llm.Current:
		return cur, nil
	case *llm.Current:
		if cur != nil {
			return *cur, nil
		}
	}
	return initial, nil
}

func (p *ParamsExtension) onLLMCurrent(call *core.Call) error {
	if call == nil {
		return nil
	}
	cfg := p.config()

	var cur llm.Current
	isPtr := false
	switch existing := call.Result.(type) {
	case llm.Current:
		cur = existing
	case *llm.Current:
		if existing != nil {
			cur = *existing
			isPtr = true
		}
	default:
		if len(call.Args) > 0 {
			if passed, ok := call.Args[0].(llm.Current); ok {
				cur = passed
			}
		}
	}

	cfgProv, cfgModel := activeProviderAndModel(cfg)
	if cur.Provider.Name == "" {
		cur.Provider.Name = cfgProv
	}
	if cur.Model == "" {
		cur.Model = cfgModel
	}

	cur.Body = MergeBody(cfg, cur.Provider.Name, cur.Model, cur.Provider.Body, cur.Body)

	if isPtr {
		call.SetResult(&cur)
	} else {
		call.SetResult(cur)
	}
	return nil
}

func parseParamValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if trimmed == "null" {
		return nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
		return decoded
	}
	return raw
}

// SplitSlashPath zerlegt einen slash-getrennten Parameter-Pfad in validierte Segmente.
func SplitSlashPath(path string) ([]string, error) {
	return splitSlashPath(path)
}

func splitSlashPath(path string) ([]string, error) {
	trimmed := strings.Trim(strings.TrimSpace(path), "/")
	if trimmed == "" {
		return nil, errors.New("Parameter-Pfad darf nicht leer sein")
	}
	rawParts := strings.Split(trimmed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		s := strings.TrimSpace(seg)
		if s == "" {
			return nil, fmt.Errorf("ungültiger Parameter-Pfad %q", path)
		}
		parts = append(parts, s)
	}
	return parts, nil
}

func resolveParamTargetPath(rawPath, activeProvider, activeModel string) ([]string, error) {
	parts, err := splitSlashPath(rawPath)
	if err != nil {
		return nil, err
	}
	if parts[0] == "providers" {
		if len(parts) < 3 {
			return nil, fmt.Errorf("vollständiger Pfad muss mit providers/<name>/... beginnen: %q", rawPath)
		}
		if len(parts) >= 5 && parts[2] == "models" {
			bodyIdx := -1
			for i := 4; i < len(parts); i++ {
				if parts[i] == "body" {
					bodyIdx = i
					break
				}
			}
			if bodyIdx > 3 {
				modelID := strings.Join(parts[3:bodyIdx], "/")
				out := make([]string, 0, 5+len(parts)-bodyIdx-1)
				out = append(out, "providers", parts[1], "models", modelID, "body")
				out = append(out, parts[bodyIdx+1:]...)
				return out, nil
			}
		}
		return parts, nil
	}

	if strings.TrimSpace(activeProvider) == "" || strings.TrimSpace(activeModel) == "" {
		return nil, errors.New("kein aktiver Provider oder kein aktives Modell konfiguriert (nutze /provider und /model oder providers/<name>/...)")
	}
	out := make([]string, 0, 5+len(parts))
	out = append(out, "providers", activeProvider, "models", activeModel, "body")
	out = append(out, parts...)
	return out, nil
}

// BuildNestedPatch erzeugt eine verschachtelte Map für path mit dem Blattwert val.
func BuildNestedPatch(path []string, val any) map[string]any {
	return buildNestedPatch(path, val)
}

func buildNestedPatch(path []string, val any) map[string]any {
	if len(path) == 0 {
		return nil
	}
	cur := map[string]any{path[len(path)-1]: val}
	for i := len(path) - 2; i >= 0; i-- {
		cur = map[string]any{path[i]: cur}
	}
	return cur
}

func (p *ParamsExtension) runParamsCommand(ctx context.Context, args string) (int, error) {
	cfg := p.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	ui := p.ui()
	fields := commandFieldArgs(ctx, args)

	cur, err := p.resolveCurrent(ctx)
	if err != nil {
		return 1, err
	}

	if len(fields) == 0 {
		encoded, err := json.MarshalIndent(CleanParams(cur.Body), "", "  ")
		if err != nil {
			return 1, err
		}
		ui.Write(string(encoded)+"\n", core.WriteOptions{})
		return 0, nil
	}

	var combinedPatch map[string]any
	for _, field := range fields {
		eq := strings.IndexByte(field, '=')
		if eq <= 0 {
			return 1, fmt.Errorf("ungültiges Argument %q (erwartet: <path>=<value>)", field)
		}
		rawPath := field[:eq]
		rawVal := field[eq+1:]
		targetPath, err := resolveParamTargetPath(rawPath, cur.Provider.Name, cur.Model)
		if err != nil {
			return 1, err
		}
		val := parseParamValue(rawVal)
		patch := buildNestedPatch(targetPath, val)
		combinedPatch = core.DeepMerge(combinedPatch, patch)
	}

	if err := cfg.Save(combinedPatch, true); err != nil {
		return 1, err
	}

	updated, err := p.resolveCurrent(ctx)
	if err != nil {
		return 1, err
	}
	encoded, err := json.MarshalIndent(CleanParams(updated.Body), "", "  ")
	if err != nil {
		return 1, err
	}
	ui.Write(string(encoded)+"\n", core.WriteOptions{})
	return 0, nil
}

func (p *ParamsExtension) paramsCommand() core.Command {
	return core.Command{
		Name:        "params",
		Description: "Zeigt oder setzt Request-Body-Parameter (<path>=<value>)",
		Run:         p.runParamsCommand,
	}
}

// RegisterHooks registriert den llm.current-After-Hook zur Parameter-Zusammenführung.
func (p *ParamsExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("llm.current", 0, p.onLLMCurrent)
}

// RegisterCommands registriert /params in cmds.
func (p *ParamsExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(p.paramsCommand())
}

// Register registriert Hooks und Commands von ParamsExtension.
func (p *ParamsExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	p.RegisterHooks(hooks)
	p.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte params-Plugin für die PluginRegistry.
func (p *ParamsExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "params",
		Meta: core.PluginMeta{
			Description: "Provider- und Modell-Body-Parameter (/params) über llm.current",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("llm.current", 0, p.onLLMCurrent)
			reg.RegisterCommand(p.paramsCommand())
		},
	}
}
