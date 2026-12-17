package router

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	// PluginName ist der kanonische Name des gebündelten Router-Plugins.
	PluginName = "s0lite/router"
	// ToolSwitchModelTier ist der Name des LLM-Tools zum flüchtigen Tier-Wechsel.
	ToolSwitchModelTier = "switch_model_tier"
	// EnvRouterMode überschreibt router.mode über die Prozessumgebung.
	EnvRouterMode = "S0LITE_ROUTER_MODE"

	// ModeAuto aktiviert automatisches Routing über Regeln und switch_model_tier.
	ModeAuto = "auto"
	// ModeHint zeigt Routing-Empfehlungen ohne automatische Modellumschaltung an.
	ModeHint = "hint"
	// ModeOff deaktiviert den Router vollständig.
	ModeOff = "off"
)

// TierSpec beschreibt ein konfiguriertes Modell-/Reasoning-Tier.
type TierSpec struct {
	Name        string
	Provider    string
	Model       string
	Models      []string
	Reasoning   string
	Description string
	Body        map[string]any
	Rank        int
	HasRank     bool
}

// RuleSpec beschreibt eine Prompt-Klassifikationsregel unter router.rules.
type RuleSpec struct {
	Tier    string
	Match   string
	MinLen  int
	MaxLen  int
	Reason  string
	regex   *regexp.Regexp
	invalid bool
}

// GuardSpec beschreibt eine optionale Tool-/Pfad-Guard-Regel unter router.guards.
type GuardSpec struct {
	Tools           []string
	PathGlobs       []string
	CommandPatterns []string
	MatchArgs       []string
	MinTier         string
	Order           []string
	Priority        int
	Message         string
	argRegexps      []*regexp.Regexp
}

// RouterConfig enthält die aufgelöste und validierte Router-Konfiguration.
type RouterConfig struct {
	Mode        string
	ModeFromEnv bool
	AutoReset   bool
	ResetTier   string
	Statusline  bool
	Tiers       map[string]map[string]TierSpec
	Rules       []RuleSpec
	Guards      []GuardSpec
	TierOrder   []string
	Errors      []string
}

// Decision protokolliert die letzte aktive Routing-Entscheidung oder Empfehlung.
type Decision struct {
	Tier      string
	Source    string
	Reason    string
	Provider  string
	Model     string
	Reasoning string
}

// Extension implementiert das gebündelte Modell-Router-Plugin s0lite/router.
type Extension struct {
	Config *core.Config
	Hooks  *core.HookRegistry
	Kernel *core.Kernel
	Agent  *agent.Agent
	Tools  *tools.Registry
	Input  *extensions.InputExtension
	UI     *core.UI

	registeredAsPlugin atomic.Bool

	mu                   sync.Mutex
	activeTier           string
	activeSource         string
	activeReason         string
	hintTier             string
	hintReason           string
	lastDecision         Decision
	hasRuntimeMode       bool
	runtimeMode          string
	hasRuntimeStatusline bool
	runtimeStatusline    bool
}

// NewExtension erzeugt eine konfigurierte Router-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	kernel *core.Kernel,
	ag *agent.Agent,
	toolsReg *tools.Registry,
	inp *extensions.InputExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	if cfg == nil && kernel != nil && kernel.Config != nil {
		cfg = kernel.Config
	}
	if toolsReg == nil && ag != nil && ag.Tools != nil {
		toolsReg = ag.Tools
	}
	return &Extension{
		Config:       cfg,
		Hooks:        hooks,
		Kernel:       kernel,
		Agent:        ag,
		Tools:        toolsReg,
		Input:        inp,
		UI:           ui,
		activeSource: "base",
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) persistentConfig() *core.Config {
	if e != nil && e.Config != nil {
		return e.Config
	}
	if e != nil && e.Kernel != nil && e.Kernel.Config != nil {
		return e.Kernel.Config
	}
	return nil
}

func (e *Extension) config() *core.Config {
	if cfg := e.persistentConfig(); cfg != nil {
		return cfg
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (e *Extension) toolsRegistry() *tools.Registry {
	if e != nil && e.Tools != nil {
		return e.Tools
	}
	if e != nil && e.Agent != nil && e.Agent.Tools != nil {
		return e.Agent.Tools
	}
	return nil
}

func (e *Extension) refresh() {
	if e != nil && e.Input != nil {
		e.Input.Refresh()
	}
}

func (e *Extension) isPluginActive() bool {
	if e == nil {
		return false
	}
	if !e.registeredAsPlugin.Load() {
		return true
	}
	if e.Kernel == nil || e.Kernel.Plugins == nil {
		return true
	}
	for _, p := range e.Kernel.Plugins.Loaded() {
		if p.Name == PluginName {
			return true
		}
	}
	return false
}

// Sync synchronisiert die registrierten Tools mit der aktuellen Konfiguration und dem Plugin-Status.
func (e *Extension) Sync() {
	if e == nil {
		return
	}
	e.syncTools()
}

// Validate prüft die aktuelle Router-Konfiguration und liefert etwaige Validierungshinweise.
func (e *Extension) Validate() []string {
	return e.LoadConfig().Errors
}

// LoadConfig liest und validiert router.* aus core.Config inklusive S0LITE_ROUTER_MODE-Override.
func (e *Extension) LoadConfig() RouterConfig {
	out := RouterConfig{
		AutoReset:  true,
		Statusline: true,
		Tiers:      make(map[string]map[string]TierSpec),
	}

	cfg := e.config()
	var routerMap map[string]any
	if cfg != nil {
		if rawRouter, ok := cfg.Get("router"); ok && rawRouter != nil {
			m, isMap := rawRouter.(map[string]any)
			if !isMap {
				out.Errors = append(out.Errors, fmt.Sprintf("router: Objekt erwartet (bekam %T)", rawRouter))
			} else {
				routerMap = m
			}
		}
	}

	var configMode string
	var hasConfigMode bool
	var invalidConfigMode bool
	if routerMap != nil {
		if rawMode, ok := routerMap["mode"]; ok && rawMode != nil {
			if s, isStr := rawMode.(string); isStr {
				if norm, valid := parseRouterMode(s); valid {
					configMode = norm
					hasConfigMode = true
				} else if strings.TrimSpace(s) != "" {
					invalidConfigMode = true
					out.Errors = append(out.Errors, fmt.Sprintf("router.mode: ungültiger Modus %q (erlaubt: auto, hint, off)", s))
				}
			} else {
				invalidConfigMode = true
				out.Errors = append(out.Errors, fmt.Sprintf("router.mode: Zeichenkette erwartet (bekam %T)", rawMode))
			}
		}

		if rawAR, ok := routerMap["autoReset"]; ok && rawAR != nil {
			if b, valid := parseConfigBool(rawAR); valid {
				out.AutoReset = b
			} else {
				out.Errors = append(out.Errors, fmt.Sprintf("router.autoReset: bool erwartet (bekam %T)", rawAR))
			}
		}

		if rawRT, ok := routerMap["resetTier"]; ok && rawRT != nil {
			if s, isStr := rawRT.(string); isStr {
				out.ResetTier = strings.TrimSpace(s)
			} else {
				out.Errors = append(out.Errors, fmt.Sprintf("router.resetTier: Zeichenkette erwartet (bekam %T)", rawRT))
			}
		}

		if rawSL, ok := routerMap["statusline"]; ok && rawSL != nil {
			if b, valid := parseConfigBool(rawSL); valid {
				out.Statusline = b
			} else {
				out.Errors = append(out.Errors, fmt.Sprintf("router.statusline: bool erwartet (bekam %T)", rawSL))
			}
		}

		if rawOrder, ok := routerMap["order"]; ok && rawOrder != nil {
			order, err := parseStringSlice(rawOrder, "router.order")
			if err != nil {
				out.Errors = append(out.Errors, err.Error())
			} else {
				out.TierOrder = order
			}
		}

		if rawTiers, ok := routerMap["tiers"]; ok && rawTiers != nil {
			tiersMap, isMap := rawTiers.(map[string]any)
			if !isMap {
				out.Errors = append(out.Errors, fmt.Sprintf("router.tiers: Objekt erwartet (bekam %T)", rawTiers))
			} else {
				parseTiersMap(tiersMap, out.Tiers, &out.Errors)
			}
		}

		if rawRules, ok := routerMap["rules"]; ok && rawRules != nil {
			rulesSlice, isSlice := rawRules.([]any)
			if !isSlice {
				out.Errors = append(out.Errors, fmt.Sprintf("router.rules: Array erwartet (bekam %T)", rawRules))
			} else {
				out.Rules = parseRulesSlice(rulesSlice, &out.Errors)
			}
		}

		if rawGuards, ok := routerMap["guards"]; ok && rawGuards != nil {
			guardsSlice, isSlice := rawGuards.([]any)
			if !isSlice {
				out.Errors = append(out.Errors, fmt.Sprintf("router.guards: Array erwartet (bekam %T)", rawGuards))
			} else {
				out.Guards = parseGuardsSlice(guardsSlice, &out.Errors)
			}
		}
	}

	// Effektiven Modus nach Priorität auflösen: Runtime (/router) > Env > config.json > Default.
	e.mu.Lock()
	hasRTMode := e.hasRuntimeMode
	rtMode := e.runtimeMode
	hasRTSL := e.hasRuntimeStatusline
	rtSL := e.runtimeStatusline
	e.mu.Unlock()

	if hasRTSL {
		out.Statusline = rtSL
	}

	envModeRaw := strings.TrimSpace(os.Getenv(EnvRouterMode))
	invalidEnvMode := false
	if envModeRaw != "" {
		if norm, valid := parseRouterMode(envModeRaw); valid {
			out.Mode = norm
			out.ModeFromEnv = true
		} else {
			invalidEnvMode = true
			out.Errors = append(out.Errors, fmt.Sprintf("%s: ungültiger Modus %q (erlaubt: auto, hint, off)", EnvRouterMode, envModeRaw))
		}
	}
	if hasRTMode {
		out.Mode = rtMode
		out.ModeFromEnv = false
	} else if out.Mode == "" {
		if invalidEnvMode || invalidConfigMode {
			out.Mode = ModeOff
		} else if hasConfigMode {
			out.Mode = configMode
		} else if len(out.Tiers) > 0 {
			out.Mode = ModeAuto
		} else {
			out.Mode = ModeOff
		}
	}

	if out.ResetTier != "" && cfg != nil {
		baseProv, _ := extensions.ActiveProviderAndModel(cfg)
		if tierMap, _ := tiersForProvider(out, baseProv); len(tierMap) > 0 {
			if _, ok := resolveTierInMap(tierMap, out.ResetTier); !ok {
				out.Errors = append(out.Errors, fmt.Sprintf("router.resetTier: Tier %q für Provider %q nicht definiert", out.ResetTier, baseProv))
			}
		}
	}

	return out
}

func parseRouterMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ModeAuto:
		return ModeAuto, true
	case ModeHint:
		return ModeHint, true
	case ModeOff:
		return ModeOff, true
	default:
		return "", false
	}
}

func parseConfigBool(val any) (bool, bool) {
	switch v := val.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "on", "yes":
			return true, true
		case "false", "0", "off", "no":
			return false, true
		}
	}
	return false, false
}

func parseIntValue(val any) (int, bool) {
	switch v := val.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if float64(int(v)) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func parseStringSlice(val any, field string) ([]string, error) {
	switch v := val.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(v))
		for idx, raw := range v {
			s, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d]: Zeichenkette erwartet (bekam %T)", field, idx, raw)
			}
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s: Array erwartet (bekam %T)", field, val)
	}
}

func parseTiersMap(raw map[string]any, dst map[string]map[string]TierSpec, errs *[]string) {
	provKeys := make([]string, 0, len(raw))
	for k := range raw {
		provKeys = append(provKeys, k)
	}
	slices.Sort(provKeys)

	for _, provKey := range provKeys {
		provVal := raw[provKey]
		provMap, ok := provVal.(map[string]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("router.tiers.%s: Objekt erwartet (bekam %T)", provKey, provVal))
			continue
		}
		tierMap := make(map[string]TierSpec, len(provMap))
		tierKeys := make([]string, 0, len(provMap))
		for tk := range provMap {
			tierKeys = append(tierKeys, tk)
		}
		slices.Sort(tierKeys)

		for _, tierKey := range tierKeys {
			tierVal := provMap[tierKey]
			specMap, ok := tierVal.(map[string]any)
			if !ok {
				*errs = append(*errs, fmt.Sprintf("router.tiers.%s.%s: Objekt erwartet (bekam %T)", provKey, tierKey, tierVal))
				continue
			}
			spec := TierSpec{Name: tierKey}
			if v, exists := specMap["provider"]; exists && v != nil {
				if s, ok := v.(string); ok {
					spec.Provider = strings.TrimSpace(s)
				} else {
					*errs = append(*errs, fmt.Sprintf("router.tiers.%s.%s.provider: Zeichenkette erwartet", provKey, tierKey))
				}
			}
			if v, exists := specMap["model"]; exists && v != nil {
				if s, ok := v.(string); ok {
					spec.Model = strings.TrimSpace(s)
				} else {
					*errs = append(*errs, fmt.Sprintf("router.tiers.%s.%s.model: Zeichenkette erwartet", provKey, tierKey))
				}
			}
			if v, exists := specMap["models"]; exists && v != nil {
				models, err := parseStringSlice(v, fmt.Sprintf("router.tiers.%s.%s.models", provKey, tierKey))
				if err != nil {
					*errs = append(*errs, err.Error())
				} else {
					spec.Models = models
				}
			}
			if v, exists := specMap["reasoning"]; exists && v != nil {
				if s, ok := v.(string); ok {
					spec.Reasoning = strings.TrimSpace(s)
				} else {
					*errs = append(*errs, fmt.Sprintf("router.tiers.%s.%s.reasoning: Zeichenkette erwartet", provKey, tierKey))
				}
			}
			if v, exists := specMap["description"]; exists && v != nil {
				if s, ok := v.(string); ok {
					spec.Description = strings.TrimSpace(s)
				} else {
					*errs = append(*errs, fmt.Sprintf("router.tiers.%s.%s.description: Zeichenkette erwartet", provKey, tierKey))
				}
			}
			if v, exists := specMap["body"]; exists && v != nil {
				if b, ok := v.(map[string]any); ok {
					spec.Body = llm.CloneAnyValue(b).(map[string]any)
				} else {
					*errs = append(*errs, fmt.Sprintf("router.tiers.%s.%s.body: Objekt erwartet", provKey, tierKey))
				}
			}
			for _, rankKey := range []string{"rank", "order"} {
				if v, exists := specMap[rankKey]; exists && v != nil {
					if r, ok := parseIntValue(v); ok {
						spec.Rank = r
						spec.HasRank = true
					}
				}
			}
			tierMap[tierKey] = spec
		}
		if len(tierMap) > 0 {
			dst[provKey] = tierMap
		}
	}
}

func parseRulesSlice(raw []any, errs *[]string) []RuleSpec {
	out := make([]RuleSpec, 0, len(raw))
	for idx, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("router.rules[%d]: Objekt erwartet (bekam %T)", idx, item))
			continue
		}
		rule := RuleSpec{}
		if v, exists := m["tier"]; exists && v != nil {
			if s, ok := v.(string); ok {
				rule.Tier = strings.TrimSpace(s)
			} else {
				*errs = append(*errs, fmt.Sprintf("router.rules[%d].tier: Zeichenkette erwartet", idx))
				rule.invalid = true
			}
		}
		if rule.Tier == "" {
			*errs = append(*errs, fmt.Sprintf("router.rules[%d].tier: darf nicht leer sein", idx))
			rule.invalid = true
		}
		if v, exists := m["match"]; exists && v != nil {
			if s, ok := v.(string); ok {
				rule.Match = s
				if s != "" {
					re, err := regexp.Compile(s)
					if err != nil {
						*errs = append(*errs, fmt.Sprintf("router.rules[%d].match: ungültige Regex %q: %v", idx, s, err))
						rule.invalid = true
					} else {
						rule.regex = re
					}
				}
			} else {
				*errs = append(*errs, fmt.Sprintf("router.rules[%d].match: Zeichenkette erwartet", idx))
				rule.invalid = true
			}
		}
		if v, exists := m["minLen"]; exists && v != nil {
			n, ok := parseIntValue(v)
			if !ok || n < 0 {
				*errs = append(*errs, fmt.Sprintf("router.rules[%d].minLen: nicht-negative Ganzzahl erwartet", idx))
				rule.invalid = true
			} else {
				rule.MinLen = n
			}
		}
		if v, exists := m["maxLen"]; exists && v != nil {
			n, ok := parseIntValue(v)
			if !ok || n < 0 {
				*errs = append(*errs, fmt.Sprintf("router.rules[%d].maxLen: nicht-negative Ganzzahl erwartet", idx))
				rule.invalid = true
			} else {
				rule.MaxLen = n
			}
		}
		if rule.MinLen > 0 && rule.MaxLen > 0 && rule.MinLen > rule.MaxLen {
			*errs = append(*errs, fmt.Sprintf("router.rules[%d]: minLen (%d) > maxLen (%d)", idx, rule.MinLen, rule.MaxLen))
			rule.invalid = true
		}
		if v, exists := m["reason"]; exists && v != nil {
			if s, ok := v.(string); ok {
				rule.Reason = strings.TrimSpace(s)
			} else {
				*errs = append(*errs, fmt.Sprintf("router.rules[%d].reason: Zeichenkette erwartet", idx))
			}
		}
		out = append(out, rule)
	}
	return out
}

func validateGlobSyntax(pattern string) error {
	cleaned := strings.ReplaceAll(filepath.ToSlash(strings.TrimSpace(pattern)), "**", "*")
	if cleaned == "" {
		return errors.New("leeres Glob-Muster")
	}
	_, err := path.Match(cleaned, "a")
	return err
}

func parseGuardsSlice(raw []any, errs *[]string) []GuardSpec {
	out := make([]GuardSpec, 0, len(raw))
	for idx, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("router.guards[%d]: Objekt erwartet (bekam %T)", idx, item))
			continue
		}
		g := GuardSpec{}
		if v, exists := m["tools"]; exists && v != nil {
			list, err := parseStringSlice(v, fmt.Sprintf("router.guards[%d].tools", idx))
			if err != nil {
				*errs = append(*errs, err.Error())
			} else {
				g.Tools = list
			}
		}
		if v, exists := m["pathGlobs"]; exists && v != nil {
			list, err := parseStringSlice(v, fmt.Sprintf("router.guards[%d].pathGlobs", idx))
			if err != nil {
				*errs = append(*errs, err.Error())
			} else {
				for _, glob := range list {
					if err := validateGlobSyntax(glob); err != nil {
						*errs = append(*errs, fmt.Sprintf("router.guards[%d].pathGlobs: ungültiger Glob %q: %v", idx, glob, err))
						continue
					}
					g.PathGlobs = append(g.PathGlobs, glob)
				}
			}
		}
		for _, patKey := range []string{"commandPatterns", "matchArgs"} {
			if v, exists := m[patKey]; exists && v != nil {
				list, err := parseStringSlice(v, fmt.Sprintf("router.guards[%d].%s", idx, patKey))
				if err != nil {
					*errs = append(*errs, err.Error())
					continue
				}
				for _, pat := range list {
					re, err := regexp.Compile(pat)
					if err != nil {
						*errs = append(*errs, fmt.Sprintf("router.guards[%d].%s: ungültige Regex %q: %v", idx, patKey, pat, err))
						continue
					}
					if patKey == "commandPatterns" {
						g.CommandPatterns = append(g.CommandPatterns, pat)
					} else {
						g.MatchArgs = append(g.MatchArgs, pat)
					}
					g.argRegexps = append(g.argRegexps, re)
				}
			}
		}
		if v, exists := m["minTier"]; exists && v != nil {
			switch mt := v.(type) {
			case string:
				g.MinTier = strings.TrimSpace(mt)
			default:
				if n, ok := parseIntValue(v); ok {
					g.MinTier = strconv.Itoa(n)
				} else {
					*errs = append(*errs, fmt.Sprintf("router.guards[%d].minTier: Zeichenkette oder Zahl erwartet", idx))
				}
			}
		}
		if v, exists := m["order"]; exists && v != nil {
			switch ov := v.(type) {
			case []any, []string:
				list, err := parseStringSlice(ov, fmt.Sprintf("router.guards[%d].order", idx))
				if err != nil {
					*errs = append(*errs, err.Error())
				} else {
					g.Order = list
				}
			default:
				if p, ok := parseIntValue(ov); ok {
					g.Priority = p
				} else {
					*errs = append(*errs, fmt.Sprintf("router.guards[%d].order: Array oder Ganzzahl erwartet", idx))
				}
			}
		}
		if v, exists := m["message"]; exists && v != nil {
			if s, ok := v.(string); ok {
				g.Message = strings.TrimSpace(s)
			} else {
				*errs = append(*errs, fmt.Sprintf("router.guards[%d].message: Zeichenkette erwartet", idx))
			}
		}
		out = append(out, g)
	}
	return out
}

func normalizeKey(s string) string {
	trimmed := strings.ToLower(strings.TrimSpace(s))
	replacer := strings.NewReplacer("-", "", "_", "", " ", "")
	return replacer.Replace(trimmed)
}

func resolveProviderFromConfig(cfg *core.Config, name string) (string, llm.Provider, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", llm.Provider{}, false
	}
	if cfg != nil {
		if canonical, prov, ok := extensions.ResolveProviderKey(cfg, trimmed); ok {
			return canonical, prov, true
		}
		normWant := normalizeKey(trimmed)
		if normWant != "" {
			names := make([]string, 0, len(cfg.Providers()))
			for k := range cfg.Providers() {
				names = append(names, k)
			}
			slices.Sort(names)
			for _, k := range names {
				if normalizeKey(k) == normWant {
					if prov, ok := llm.ProviderFromConfig(cfg, k); ok {
						return k, prov, true
					}
				}
			}
		}
	}
	if preset, ok := llm.Presets.Get(trimmed); ok {
		return preset.Name, preset, true
	}
	normWant := normalizeKey(trimmed)
	allPresets := llm.Presets.All()
	presetKeys := make([]string, 0, len(allPresets))
	for k := range allPresets {
		presetKeys = append(presetKeys, k)
	}
	slices.Sort(presetKeys)
	for _, k := range presetKeys {
		if strings.EqualFold(k, trimmed) || (normWant != "" && normalizeKey(k) == normWant) {
			return k, allPresets[k], true
		}
	}
	return "", llm.Provider{}, false
}

func tiersForProvider(rc RouterConfig, providerName string) (map[string]TierSpec, string) {
	if len(rc.Tiers) == 0 {
		return nil, ""
	}
	trimmed := strings.TrimSpace(providerName)
	if trimmed != "" {
		if m, ok := rc.Tiers[trimmed]; ok && len(m) > 0 {
			return m, trimmed
		}
		keys := make([]string, 0, len(rc.Tiers))
		for k := range rc.Tiers {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if k == "*" {
				continue
			}
			if strings.EqualFold(k, trimmed) && len(rc.Tiers[k]) > 0 {
				return rc.Tiers[k], k
			}
		}
		normWant := normalizeKey(trimmed)
		if normWant != "" {
			for _, k := range keys {
				if k == "*" {
					continue
				}
				if normalizeKey(k) == normWant && len(rc.Tiers[k]) > 0 {
					return rc.Tiers[k], k
				}
			}
		}
	}
	if m, ok := rc.Tiers["*"]; ok && len(m) > 0 {
		return m, "*"
	}
	return nil, ""
}

func resolveTierInMap(tierMap map[string]TierSpec, tierName string) (TierSpec, bool) {
	if len(tierMap) == 0 {
		return TierSpec{}, false
	}
	trimmed := strings.TrimSpace(tierName)
	if trimmed == "" {
		return TierSpec{}, false
	}
	if spec, ok := tierMap[trimmed]; ok {
		return spec, true
	}
	keys := make([]string, 0, len(tierMap))
	for k := range tierMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if strings.EqualFold(k, trimmed) {
			return tierMap[k], true
		}
	}
	return TierSpec{}, false
}

func sortedTierNames(tierMap map[string]TierSpec) []string {
	if len(tierMap) == 0 {
		return nil
	}
	names := make([]string, 0, len(tierMap))
	for k := range tierMap {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

func effectiveModelForTier(tier TierSpec, fallback string) string {
	if m := strings.TrimSpace(tier.Model); m != "" {
		return m
	}
	for _, cand := range tier.Models {
		if m := strings.TrimSpace(cand); m != "" {
			return m
		}
	}
	return strings.TrimSpace(fallback)
}

func effectiveProviderForTier(cfg *core.Config, current llm.Provider, baseProvName string, tier TierSpec) llm.Provider {
	targetName := strings.TrimSpace(tier.Provider)
	if targetName == "" {
		targetName = strings.TrimSpace(baseProvName)
	}
	if targetName == "" {
		return current
	}
	if _, loaded, ok := resolveProviderFromConfig(cfg, targetName); ok {
		if strings.TrimSpace(loaded.Name) == "" {
			loaded.Name = targetName
		}
		if tier.Provider == "" && strings.EqualFold(current.Name, loaded.Name) && strings.TrimSpace(loaded.URL) == "" && strings.TrimSpace(current.URL) != "" {
			return current
		}
		return loaded
	}
	if tier.Provider == "" && strings.EqualFold(current.Name, targetName) {
		return current
	}
	p := llm.Provider{Name: targetName}
	p.Normalize()
	return p
}

func extractCurrentFromCall(call *core.Call) (llm.Current, bool) {
	var cur llm.Current
	isPtr := false
	if call == nil {
		return cur, false
	}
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
			} else if passedPtr, ok := call.Args[0].(*llm.Current); ok && passedPtr != nil {
				cur = *passedPtr
			}
		}
	}
	return cur, isPtr
}

func setCurrentOnCall(call *core.Call, cur llm.Current, isPtr bool) {
	if call == nil {
		return
	}
	if isPtr {
		call.SetResult(&cur)
	} else {
		call.SetResult(cur)
	}
}

func (e *Extension) currentContextTier(rc RouterConfig) (tier TierSpec, ok bool, baseProv, baseModel string) {
	cfg := e.config()
	baseProv, baseModel = extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return TierSpec{}, false, baseProv, baseModel
	}
	e.mu.Lock()
	activeName := e.activeTier
	e.mu.Unlock()
	if activeName == "" {
		return TierSpec{}, false, baseProv, baseModel
	}
	spec, found := resolveTierInMap(tierMap, activeName)
	return spec, found, baseProv, baseModel
}

func (e *Extension) onLLMCurrentPhaseA(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	rc := e.LoadConfig()
	if rc.Mode == ModeOff {
		return nil
	}

	cur, isPtr := extractCurrentFromCall(call)
	cfg := e.config()
	baseProv, _ := extensions.ActiveProviderAndModel(cfg)
	if baseProv == "" {
		baseProv = strings.TrimSpace(cur.Provider.Name)
	}
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return nil
	}

	e.mu.Lock()
	activeName := e.activeTier
	e.mu.Unlock()
	if activeName == "" {
		return nil
	}

	tier, ok := resolveTierInMap(tierMap, activeName)
	if !ok {
		return nil
	}

	if tier.Provider != "" || !strings.EqualFold(cur.Provider.Name, baseProv) || strings.TrimSpace(cur.Provider.URL) == "" {
		cur.Provider = effectiveProviderForTier(cfg, cur.Provider, baseProv, tier)
	}
	if modelID := effectiveModelForTier(tier, ""); modelID != "" {
		cur.Model = modelID
	}

	setCurrentOnCall(call, cur, isPtr)
	return nil
}

func (e *Extension) onLLMCurrentPhaseB(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	rc := e.LoadConfig()
	if rc.Mode == ModeOff {
		return nil
	}

	cur, isPtr := extractCurrentFromCall(call)
	cfg := e.config()
	baseProv, _ := extensions.ActiveProviderAndModel(cfg)
	if baseProv == "" {
		baseProv = strings.TrimSpace(cur.Provider.Name)
	}
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return nil
	}

	e.mu.Lock()
	activeName := e.activeTier
	e.mu.Unlock()
	if activeName == "" {
		return nil
	}

	tier, ok := resolveTierInMap(tierMap, activeName)
	if !ok {
		return nil
	}

	reasoning := strings.ToLower(strings.TrimSpace(tier.Reasoning))
	if reasoning != "" && reasoning != "default" {
		if fieldPath, err := extensions.ReasoningFieldPath(cur.Provider); err == nil && len(fieldPath) > 0 {
			patch := extensions.BuildNestedPatch(fieldPath, reasoning)
			cur.Body = core.DeepMerge(cur.Body, patch)
		}
	}
	if len(tier.Body) > 0 {
		cur.Body = core.DeepMerge(cur.Body, tier.Body)
	}
	cur.Body = extensions.CleanParams(cur.Body)

	setCurrentOnCall(call, cur, isPtr)
	return nil
}

func ruleMatches(rule RuleSpec, prompt string) bool {
	if rule.invalid {
		return false
	}
	if rule.MinLen > 0 || rule.MaxLen > 0 {
		runeLen := utf8.RuneCountInString(strings.TrimSpace(prompt))
		if rule.MinLen > 0 && runeLen < rule.MinLen {
			return false
		}
		if rule.MaxLen > 0 && runeLen > rule.MaxLen {
			return false
		}
	}
	if rule.regex != nil && !rule.regex.MatchString(prompt) {
		return false
	}
	return true
}

func (e *Extension) onBeforeAgentTurn(call *core.Call) error {
	if call == nil || !e.isPluginActive() || len(call.Args) == 0 {
		return nil
	}
	prompt, ok := call.Args[0].(string)
	if !ok || strings.TrimSpace(prompt) == "" {
		return nil
	}

	rc := e.LoadConfig()
	if rc.Mode == ModeOff {
		return nil
	}
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return nil
	}

	e.mu.Lock()
	if e.activeSource == "manual" {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	var matchedRule *RuleSpec
	var matchedTier TierSpec
	for i := range rc.Rules {
		r := rc.Rules[i]
		if !ruleMatches(r, prompt) {
			continue
		}
		tier, found := resolveTierInMap(tierMap, r.Tier)
		if !found {
			continue
		}
		matchedRule = &r
		matchedTier = tier
		break
	}

	e.mu.Lock()
	if matchedRule != nil {
		reason := matchedRule.Reason
		if reason == "" {
			reason = "Regel-Klassifikation"
		}
		targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, matchedTier)
		targetModel := effectiveModelForTier(matchedTier, baseModel)
		targetReasoning := effectiveReasoningDisplay(cfg, targetProv, targetModel, matchedTier)

		switch rc.Mode {
		case ModeAuto:
			e.activeTier = matchedTier.Name
			e.activeSource = "rule"
			e.activeReason = reason
			e.hintTier = ""
			e.hintReason = ""
			e.lastDecision = Decision{
				Tier:      matchedTier.Name,
				Source:    "rule",
				Reason:    reason,
				Provider:  targetProv.Name,
				Model:     targetModel,
				Reasoning: targetReasoning,
			}
		case ModeHint:
			e.hintTier = matchedTier.Name
			e.hintReason = reason
			e.lastDecision = Decision{
				Tier:      matchedTier.Name,
				Source:    "hint",
				Reason:    reason,
				Provider:  targetProv.Name,
				Model:     targetModel,
				Reasoning: targetReasoning,
			}
		}
	} else {
		e.hintTier = ""
		e.hintReason = ""
	}
	e.mu.Unlock()

	e.refresh()
	return nil
}

func (e *Extension) resetOverride(rc RouterConfig) {
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)

	e.mu.Lock()
	defer e.mu.Unlock()

	e.hintTier = ""
	e.hintReason = ""

	if rc.ResetTier != "" && len(tierMap) > 0 {
		if tier, ok := resolveTierInMap(tierMap, rc.ResetTier); ok {
			targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, tier)
			targetModel := effectiveModelForTier(tier, baseModel)
			e.activeTier = tier.Name
			e.activeSource = "reset"
			e.activeReason = ""
			e.lastDecision = Decision{
				Tier:      tier.Name,
				Source:    "reset",
				Provider:  targetProv.Name,
				Model:     targetModel,
				Reasoning: effectiveReasoningDisplay(cfg, targetProv, targetModel, tier),
			}
			return
		}
	}

	e.activeTier = ""
	e.activeSource = "base"
	e.activeReason = ""
}

func (e *Extension) onAfterAgentTurn(call *core.Call) error {
	if !e.isPluginActive() {
		return nil
	}
	if call != nil && call.Err != nil {
		return nil
	}
	rc := e.LoadConfig()
	if !rc.AutoReset {
		return nil
	}
	e.resetOverride(rc)
	e.refresh()
	return nil
}

func (e *Extension) onChatLifecycle(_ *core.Call) error {
	if !e.isPluginActive() {
		return nil
	}
	rc := e.LoadConfig()
	if !rc.AutoReset {
		return nil
	}
	e.resetOverride(rc)
	e.refresh()
	return nil
}

func (e *Extension) isRouterActiveForTools(rc RouterConfig) (bool, map[string]TierSpec, string, string) {
	if !e.isPluginActive() || rc.Mode == ModeOff {
		return false, nil, "", ""
	}
	baseProv, baseModel := extensions.ActiveProviderAndModel(e.config())
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return false, nil, baseProv, baseModel
	}
	return true, tierMap, baseProv, baseModel
}

func (e *Extension) switchTierTool() tools.Tool {
	return tools.Tool{
		Name:        ToolSwitchModelTier,
		Description: "Switch the active model/reasoning tier for subsequent LLM steps in this turn (or recommend a tier in hint mode).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tier": map[string]any{
					"type":        "string",
					"description": "Name of a configured router tier",
				},
				"reason": map[string]any{
					"type":        "string",
					"description": "Short reason for switching to this tier",
				},
			},
			"required": []string{"tier", "reason"},
		},
		Run: e.runSwitchModelTier,
	}
}

func (e *Extension) syncTools() {
	reg := e.toolsRegistry()
	if reg == nil {
		return
	}
	rc := e.LoadConfig()
	active, _, _, _ := e.isRouterActiveForTools(rc)
	if active {
		reg.Register(e.switchTierTool())
	} else {
		reg.Unregister(ToolSwitchModelTier)
	}
}

func (e *Extension) onToolsList(call *core.Call) error {
	if call == nil {
		return nil
	}
	list, ok := call.Result.([]tools.Tool)
	if !ok {
		return nil
	}
	rc := e.LoadConfig()
	active, _, _, _ := e.isRouterActiveForTools(rc)
	if !active {
		filtered := make([]tools.Tool, 0, len(list))
		for _, t := range list {
			if t.Name == ToolSwitchModelTier {
				continue
			}
			filtered = append(filtered, t)
		}
		call.SetResult(filtered)
		return nil
	}
	for _, t := range list {
		if t.Name == ToolSwitchModelTier {
			return nil
		}
	}
	call.SetResult(append(append([]tools.Tool(nil), list...), e.switchTierTool()))
	return nil
}

func (e *Extension) runSwitchModelTier(_ context.Context, args map[string]any) (tools.Result, error) {
	rc := e.LoadConfig()
	active, tierMap, baseProv, baseModel := e.isRouterActiveForTools(rc)
	if !active {
		return tools.Result{
			Text: "Error: router is inactive or has no configured tiers.",
			OK:   tools.BoolPtr(false),
		}, nil
	}

	rawTier, _ := args["tier"].(string)
	rawReason, _ := args["reason"].(string)
	tierName := strings.TrimSpace(rawTier)
	reason := strings.TrimSpace(rawReason)
	if tierName == "" {
		return tools.Result{
			Text: "Error: parameter 'tier' is required.",
			OK:   tools.BoolPtr(false),
		}, nil
	}
	if reason == "" {
		return tools.Result{
			Text: "Error: parameter 'reason' is required.",
			OK:   tools.BoolPtr(false),
		}, nil
	}

	tier, found := resolveTierInMap(tierMap, tierName)
	if !found {
		avail := sortedTierNames(tierMap)
		return tools.Result{
			Text: fmt.Sprintf("Error: unknown tier %q (available: %s)", tierName, strings.Join(avail, ", ")),
			OK:   tools.BoolPtr(false),
		}, nil
	}

	cfg := e.config()
	targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, tier)
	targetModel := effectiveModelForTier(tier, baseModel)
	targetReasoning := effectiveReasoningDisplay(cfg, targetProv, targetModel, tier)

	if rc.Mode == ModeHint {
		e.mu.Lock()
		e.hintTier = tier.Name
		e.hintReason = reason
		e.lastDecision = Decision{
			Tier:      tier.Name,
			Source:    "hint",
			Reason:    reason,
			Provider:  targetProv.Name,
			Model:     targetModel,
			Reasoning: targetReasoning,
		}
		e.mu.Unlock()
		e.refresh()
		return tools.Result{
			Text: fmt.Sprintf("Hint mode active: recommended tier %q (%s/%s [%s]) without switching (%s). Run /router set %s to apply manually.",
				tier.Name, targetProv.Name, targetModel, targetReasoning, reason, tier.Name),
			OK: tools.BoolPtr(true),
		}, nil
	}

	e.mu.Lock()
	e.activeTier = tier.Name
	e.activeSource = "tool"
	e.activeReason = reason
	e.hintTier = ""
	e.hintReason = ""
	e.lastDecision = Decision{
		Tier:      tier.Name,
		Source:    "tool",
		Reason:    reason,
		Provider:  targetProv.Name,
		Model:     targetModel,
		Reasoning: targetReasoning,
	}
	e.mu.Unlock()
	e.refresh()

	return tools.Result{
		Text: fmt.Sprintf("Switched model tier to %q (%s/%s [%s]): %s",
			tier.Name, targetProv.Name, targetModel, targetReasoning, reason),
		OK: tools.BoolPtr(true),
	}, nil
}

func (e *Extension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	rc := e.LoadConfig()
	active, tierMap, baseProv, baseModel := e.isRouterActiveForTools(rc)
	if !active {
		return nil
	}

	cfg := e.config()
	names := sortedTierNames(tierMap)
	var b strings.Builder
	fmt.Fprintf(&b, "Mode: %s. Use tool `%s` with `tier` and `reason` to switch model/reasoning tier when task complexity changes.\n", rc.Mode, ToolSwitchModelTier)
	b.WriteString("Configured tiers:\n")
	for _, name := range names {
		tier := tierMap[name]
		targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, tier)
		targetModel := effectiveModelForTier(tier, baseModel)
		targetReasoning := effectiveReasoningDisplay(cfg, targetProv, targetModel, tier)
		fmt.Fprintf(&b, "- %s: %s/%s [%s]", tier.Name, targetProv.Name, targetModel, targetReasoning)
		if tier.Description != "" {
			fmt.Fprintf(&b, " — %s", tier.Description)
		}
		b.WriteByte('\n')
	}

	*dst = append(*dst, agent.Section{
		Name:  "router",
		Text:  strings.TrimRight(b.String(), "\n"),
		Order: 40,
	})
	return nil
}

var defaultTierRankOrder = []string{
	"nano", "mini", "fast", "light", "worker", "standard", "medium", "deep", "pro", "heavy", "high", "frontier", "max",
}

func resolveTierRank(name string, order []string, tierMap map[string]TierSpec) (int, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return -1, true
	}
	if len(order) > 0 {
		for idx, cand := range order {
			if strings.EqualFold(strings.TrimSpace(cand), trimmed) {
				return idx, true
			}
		}
		return -1, false
	}
	if spec, ok := resolveTierInMap(tierMap, trimmed); ok && spec.HasRank {
		return spec.Rank, true
	}
	if n, err := strconv.Atoi(trimmed); err == nil {
		return n, true
	}
	for idx, cand := range defaultTierRankOrder {
		if strings.EqualFold(cand, trimmed) {
			return idx, true
		}
	}
	return 0, false
}

func tierMeetsMinTier(curTier string, guard GuardSpec, tierMap map[string]TierSpec, globalOrder []string) bool {
	minTier := strings.TrimSpace(guard.MinTier)
	if minTier == "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(curTier), minTier) {
		return true
	}
	if strings.TrimSpace(curTier) == "" {
		return false
	}

	order := guard.Order
	if len(order) == 0 {
		order = globalOrder
	}
	curRank, curKnown := resolveTierRank(curTier, order, tierMap)
	minRank, minKnown := resolveTierRank(minTier, order, tierMap)
	if curKnown && minKnown {
		return curRank >= minRank
	}
	return false
}

func guardMatchesTool(guard GuardSpec, toolName string) bool {
	if len(guard.Tools) == 0 {
		return true
	}
	for _, want := range guard.Tools {
		trimmed := strings.TrimSpace(want)
		if trimmed == "*" || strings.EqualFold(trimmed, toolName) {
			return true
		}
	}
	return false
}

func collectArgStrings(v any, out *[]string) {
	switch val := v.(type) {
	case string:
		if strings.TrimSpace(val) != "" {
			*out = append(*out, val)
		}
	case []string:
		for _, item := range val {
			collectArgStrings(item, out)
		}
	case []any:
		for _, item := range val {
			collectArgStrings(item, out)
		}
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			collectArgStrings(val[k], out)
		}
	}
}

func extractPathCandidates(rawStrings []string) []string {
	var cands []string
	for _, s := range rawStrings {
		cands = append(cands, s)
		fields := strings.FieldsFunc(s, func(r rune) bool {
			return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '=' || r == ';' || r == '|' || r == '&'
		})
		for _, f := range fields {
			cleaned := strings.Trim(f, `"'`+"`")
			if cleaned != "" && cleaned != s {
				cands = append(cands, cleaned)
			}
		}
	}
	return cands
}

func matchGlobSegments(patSegs, valSegs []string) bool {
	for len(patSegs) > 0 {
		p := patSegs[0]
		if p == "**" {
			if len(patSegs) == 1 {
				return true
			}
			for i := 0; i <= len(valSegs); i++ {
				if matchGlobSegments(patSegs[1:], valSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(valSegs) == 0 {
			return false
		}
		ok, err := path.Match(p, valSegs[0])
		if err != nil || !ok {
			return false
		}
		patSegs = patSegs[1:]
		valSegs = valSegs[1:]
	}
	return len(valSegs) == 0
}

func matchGlob(pattern, value string) bool {
	pat := filepath.ToSlash(strings.TrimSpace(pattern))
	val := filepath.ToSlash(strings.TrimSpace(value))
	if pat == "" || val == "" {
		return false
	}
	if !strings.Contains(pat, "/") {
		if ok, err := path.Match(pat, path.Base(val)); err == nil && ok {
			return true
		}
	}
	if !strings.Contains(pat, "**") {
		ok, err := path.Match(pat, val)
		return err == nil && ok
	}
	patSegs := strings.Split(strings.Trim(pat, "/"), "/")
	valSegs := strings.Split(strings.Trim(val, "/"), "/")
	return matchGlobSegments(patSegs, valSegs)
}

func guardMatchesArgs(guard GuardSpec, args map[string]any) bool {
	if len(guard.PathGlobs) == 0 && len(guard.argRegexps) == 0 {
		return true
	}
	var rawStrings []string
	collectArgStrings(args, &rawStrings)

	if len(guard.PathGlobs) > 0 {
		cands := extractPathCandidates(rawStrings)
		for _, glob := range guard.PathGlobs {
			for _, cand := range cands {
				if matchGlob(glob, cand) {
					return true
				}
			}
		}
	}

	if len(guard.argRegexps) > 0 {
		for _, re := range guard.argRegexps {
			for _, s := range rawStrings {
				if re.MatchString(s) {
					return true
				}
			}
		}
		if len(args) > 0 {
			if encoded, err := json.Marshal(args); err == nil {
				jsonStr := string(encoded)
				for _, re := range guard.argRegexps {
					if re.MatchString(jsonStr) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (e *Extension) onToolsInvoke(call *core.Call) error {
	if call == nil || call.HasResult() || call.Err != nil || !e.isPluginActive() {
		return nil
	}
	if len(call.Args) == 0 {
		return nil
	}
	tool, ok := call.Args[0].(tools.Tool)
	if !ok || tool.Name == "" || tool.Name == ToolSwitchModelTier {
		return nil
	}
	var args map[string]any
	if len(call.Args) > 1 {
		args, _ = call.Args[1].(map[string]any)
	}

	rc := e.LoadConfig()
	if rc.Mode == ModeOff || len(rc.Guards) == 0 {
		return nil
	}

	guards := append([]GuardSpec(nil), rc.Guards...)
	slices.SortStableFunc(guards, func(a, b GuardSpec) int {
		return cmp.Compare(a.Priority, b.Priority)
	})

	baseProv, _ := extensions.ActiveProviderAndModel(e.config())
	tierMap, _ := tiersForProvider(rc, baseProv)

	e.mu.Lock()
	curTier := e.activeTier
	e.mu.Unlock()

	for _, guard := range guards {
		if !guardMatchesTool(guard, tool.Name) {
			continue
		}
		if !guardMatchesArgs(guard, args) {
			continue
		}
		if tierMeetsMinTier(curTier, guard, tierMap, rc.TierOrder) {
			continue
		}

		curLabel := curTier
		if curLabel == "" {
			curLabel = "base"
		}
		detail := guard.Message
		if detail == "" {
			detail = fmt.Sprintf("Tool %q erfordert mindestens Tier %q (aktuell: %s).", tool.Name, guard.MinTier, curLabel)
		}
		blockMsg := fmt.Sprintf("Error: router guard blocked tool %q — %s Nutze %s(tier=%q, reason=\"...\") zum Hochschalten.",
			tool.Name, detail, ToolSwitchModelTier, guard.MinTier)

		if extensions.Asking(call.Context, e.hooks(), e.ui()) {
			box := extensions.NewBox()
			box.Label = fmt.Sprintf("Router Guard (%s)", core.SanitizeTerminalText(tool.Name))
			box.Note = core.SanitizeTerminalText(detail)
			box.Choices = []extensions.Choice{
				{
					Value:       "allow",
					Label:       "allow",
					Description: fmt.Sprintf("Tool %s trotz Tier %s einmalig ausführen", tool.Name, curLabel),
				},
				{
					Value:       "block",
					Label:       "block",
					Description: fmt.Sprintf("Ausführung blockieren (erfordert %s)", guard.MinTier),
				},
			}
			chosen, cancelled, err := extensions.RunDialog(call.Context, e.hooks(), e.ui(), box)
			if err == nil && !cancelled {
				switch strings.ToLower(strings.TrimSpace(chosen)) {
				case "allow", "yes", "y":
					return nil
				}
			}
		}

		call.SetResult(tools.Result{
			Text: blockMsg,
			OK:   tools.BoolPtr(false),
		})
		return nil
	}

	return nil
}

func effectiveReasoningDisplay(cfg *core.Config, prov llm.Provider, modelID string, tier TierSpec) string {
	r := strings.ToLower(strings.TrimSpace(tier.Reasoning))
	if r != "" && r != "default" {
		return r
	}
	fieldPath, err := extensions.ReasoningFieldPath(prov)
	if err != nil {
		return "default"
	}
	return extensions.CurrentReasoningLevel(cfg, prov.Name, modelID, fieldPath)
}

func singleLineSanitized(s string) string {
	cleaned := core.SanitizeTerminalText(s)
	cleaned = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(cleaned)
	return strings.TrimSpace(cleaned)
}

// StatusLine formatiert die aktuelle separate Router-Statuszeile (ohne Breitenkürzung).
func (e *Extension) StatusLine() string {
	rc := e.LoadConfig()
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return ""
	}

	e.mu.Lock()
	activeName := e.activeTier
	activeReason := e.activeReason
	hintTier := e.hintTier
	hintReason := e.hintReason
	e.mu.Unlock()

	tierDisplay := "base"
	var prov llm.Provider
	if baseProv != "" {
		if _, loaded, ok := resolveProviderFromConfig(cfg, baseProv); ok {
			prov = loaded
		} else {
			prov = llm.Provider{Name: baseProv}
		}
	}
	targetModel := baseModel
	targetReasoning := "default"
	if prov.Name != "" && targetModel != "" {
		if fp, err := extensions.ReasoningFieldPath(prov); err == nil {
			targetReasoning = extensions.CurrentReasoningLevel(cfg, prov.Name, targetModel, fp)
		}
	}

	if rc.Mode != ModeOff && activeName != "" {
		if tier, ok := resolveTierInMap(tierMap, activeName); ok {
			tierDisplay = tier.Name
			prov = effectiveProviderForTier(cfg, prov, baseProv, tier)
			targetModel = effectiveModelForTier(tier, baseModel)
			targetReasoning = effectiveReasoningDisplay(cfg, prov, targetModel, tier)
		}
	}

	provName := prov.Name
	if provName == "" {
		provName = "-"
	}
	if targetModel == "" {
		targetModel = "-"
	}

	line := fmt.Sprintf("router: %s · tier: %s -> %s/%s [%s]",
		singleLineSanitized(rc.Mode),
		singleLineSanitized(tierDisplay),
		singleLineSanitized(provName),
		singleLineSanitized(targetModel),
		singleLineSanitized(targetReasoning),
	)

	if rc.Mode == ModeHint && hintTier != "" {
		hintPart := "hint -> " + singleLineSanitized(hintTier)
		if hintReason != "" {
			hintPart += " (" + singleLineSanitized(hintReason) + ")"
		}
		line += " · " + hintPart
	} else if activeReason != "" && activeName != "" {
		line += " · " + singleLineSanitized(activeReason)
	}

	return singleLineSanitized(line)
}

func (e *Extension) onInputAbove(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	var box *extensions.Box
	var dst *[]string
	for _, arg := range call.Args {
		switch v := arg.(type) {
		case *extensions.Box:
			box = v
		case *[]string:
			dst = v
		}
	}
	if box != nil && !box.Session {
		return nil
	}

	rc := e.LoadConfig()
	if !rc.Statusline {
		return nil
	}
	line := e.StatusLine()
	if line == "" {
		return nil
	}

	u := e.ui()
	width := u.Columns()
	clean := singleLineSanitized(line)
	if width > 0 {
		clean = extensions.Cut(clean, width)
	}
	styled := u.Paint(clean, "muted", false)

	if dst != nil {
		*dst = append(*dst, styled)
		return nil
	}
	switch res := call.Result.(type) {
	case *[]string:
		if res != nil {
			*res = append(*res, styled)
		}
	case []string:
		call.SetResult(append(res, styled))
	default:
		if !call.HasResult() {
			call.SetResult([]string{styled})
		}
	}
	return nil
}

func (e *Extension) onInputNotes(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	rc := e.LoadConfig()
	e.mu.Lock()
	hintTier := e.hintTier
	hintReason := e.hintReason
	e.mu.Unlock()

	var notes []string
	u := e.ui()
	if rc.Mode == ModeHint && hintTier != "" {
		msg := fmt.Sprintf("Router-Hinweis: empfiehlt Tier %q", singleLineSanitized(hintTier))
		if hintReason != "" {
			msg += " (" + singleLineSanitized(hintReason) + ")"
		}
		msg += fmt.Sprintf(" — /router set %s", singleLineSanitized(hintTier))
		notes = append(notes, u.Paint(core.SanitizeTerminalText(msg), "warning", false))
	}
	if len(rc.Errors) > 0 {
		notes = append(notes, u.Paint(core.SanitizeTerminalText("Router-Konfiguration: "+rc.Errors[0]), "warning", false))
	}
	if len(notes) == 0 {
		return nil
	}

	if len(call.Args) > 0 {
		if dst, ok := call.Args[0].(*[]string); ok && dst != nil {
			*dst = append(*dst, notes...)
			return nil
		}
	}
	switch res := call.Result.(type) {
	case *[]string:
		if res != nil {
			*res = append(*res, notes...)
		}
	case []string:
		call.SetResult(append(res, notes...))
	default:
		if !call.HasResult() {
			call.SetResult(notes)
		}
	}
	return nil
}

func commandFields(ctx context.Context, args string) []string {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		return raw
	}
	return strings.Fields(args)
}

func (e *Extension) runRouterCommand(ctx context.Context, args string) (int, error) {
	fields := commandFields(ctx, args)
	if len(fields) == 0 {
		return e.runRouterStatus()
	}

	sub := strings.ToLower(strings.TrimSpace(fields[0]))
	rest := fields[1:]
	switch sub {
	case "status":
		if len(rest) > 0 {
			return 1, errors.New("Verwendung: /router status")
		}
		return e.runRouterStatus()
	case ModeAuto, ModeHint, ModeOff:
		if len(rest) > 0 {
			return 1, fmt.Errorf("Verwendung: /router %s", sub)
		}
		return e.runRouterMode(sub)
	case "set":
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
			return 1, errors.New("Verwendung: /router set <tier>")
		}
		return e.runRouterSet(rest[0])
	case "reset":
		if len(rest) > 0 {
			return 1, errors.New("Verwendung: /router reset")
		}
		return e.runRouterReset()
	case "statusline":
		if len(rest) == 0 {
			rc := e.LoadConfig()
			state := "off"
			if rc.Statusline {
				state = "on"
			}
			e.ui().Write(fmt.Sprintf("Router statusline: %s\n", state), core.WriteOptions{})
			return 0, nil
		}
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /router statusline on|off")
		}
		return e.runRouterStatusline(rest[0])
	default:
		return 1, errors.New("Verwendung: /router [status|auto|hint|off|set <tier>|reset|statusline on|off]")
	}
}

func (e *Extension) runRouterStatus() (int, error) {
	rc := e.LoadConfig()
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, matchedProv := tiersForProvider(rc, baseProv)

	e.mu.Lock()
	activeTier := e.activeTier
	activeSource := e.activeSource
	activeReason := e.activeReason
	hintTier := e.hintTier
	hintReason := e.hintReason
	lastDec := e.lastDecision
	e.mu.Unlock()

	if activeTier == "" {
		activeTier = "base"
	}

	u := e.ui()
	modeNote := rc.Mode
	if rc.ModeFromEnv {
		modeNote += fmt.Sprintf(" (via %s)", EnvRouterMode)
	}
	u.Write(fmt.Sprintf("Router mode: %s\n", modeNote), core.WriteOptions{})
	u.Write(fmt.Sprintf("Auto-Reset: %v (resetTier: %s)\n", rc.AutoReset, emptyDash(rc.ResetTier)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Statusline: %s\n", boolOnOff(rc.Statusline)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Base: %s/%s\n", emptyDash(baseProv), emptyDash(baseModel)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Active tier: %s (source: %s)\n", core.SanitizeTerminalText(activeTier), core.SanitizeTerminalText(emptyDash(activeSource))), core.WriteOptions{})
	if activeReason != "" {
		u.Write(fmt.Sprintf("Reason: %s\n", core.SanitizeTerminalText(activeReason)), core.WriteOptions{})
	}
	if line := e.StatusLine(); line != "" {
		u.Write(fmt.Sprintf("Effective: %s\n", line), core.WriteOptions{})
	}
	if hintTier != "" {
		u.Write(fmt.Sprintf("Hint: %s (%s)\n", core.SanitizeTerminalText(hintTier), core.SanitizeTerminalText(hintReason)), core.WriteOptions{})
	}
	if lastDec.Tier != "" {
		u.Write(fmt.Sprintf("Last decision: %s [%s] -> %s/%s (%s)\n",
			core.SanitizeTerminalText(lastDec.Tier),
			core.SanitizeTerminalText(lastDec.Source),
			core.SanitizeTerminalText(emptyDash(lastDec.Provider)),
			core.SanitizeTerminalText(emptyDash(lastDec.Model)),
			core.SanitizeTerminalText(emptyDash(lastDec.Reason)),
		), core.WriteOptions{})
	}

	if len(tierMap) > 0 {
		u.Write(fmt.Sprintf("Tiers (%s):\n", core.SanitizeTerminalText(matchedProv)), core.WriteOptions{})
		for _, name := range sortedTierNames(tierMap) {
			t := tierMap[name]
			targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, t)
			targetModel := effectiveModelForTier(t, baseModel)
			targetReason := effectiveReasoningDisplay(cfg, targetProv, targetModel, t)
			line := fmt.Sprintf("  - %s -> %s/%s [%s]", name, emptyDash(targetProv.Name), emptyDash(targetModel), targetReason)
			if t.Description != "" {
				line += " — " + t.Description
			}
			u.Write(core.SanitizeTerminalText(line)+"\n", core.WriteOptions{})
		}
	} else {
		u.Write("Tiers: (keine für aktiven Provider konfiguriert)\n", core.WriteOptions{})
	}

	u.Write(fmt.Sprintf("Rules: %d · Guards: %d\n", len(rc.Rules), len(rc.Guards)), core.WriteOptions{})
	for _, errMsg := range rc.Errors {
		u.Write("Warnung: "+core.SanitizeTerminalText(errMsg)+"\n", core.WriteOptions{Color: "warning"})
	}
	return 0, nil
}

func (e *Extension) runRouterMode(mode string) (int, error) {
	e.mu.Lock()
	e.hasRuntimeMode = true
	e.runtimeMode = mode
	if mode == ModeOff {
		e.activeTier = ""
		e.activeSource = "base"
		e.activeReason = ""
		e.hintTier = ""
		e.hintReason = ""
	}
	e.mu.Unlock()

	if cfg := e.persistentConfig(); cfg != nil {
		if err := cfg.Save(map[string]any{"router": map[string]any{"mode": mode}}, true); err != nil {
			return 1, err
		}
	}
	e.syncTools()
	e.refresh()
	e.ui().Write(fmt.Sprintf("Router mode: %s\n", mode), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runRouterSet(tierName string) (int, error) {
	rc := e.LoadConfig()
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return 1, fmt.Errorf("keine Router-Tiers für Provider %q konfiguriert", emptyDash(baseProv))
	}
	tier, ok := resolveTierInMap(tierMap, tierName)
	if !ok {
		return 1, fmt.Errorf("unbekanntes Tier %q (verfügbar: %s)", tierName, strings.Join(sortedTierNames(tierMap), ", "))
	}

	targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, tier)
	targetModel := effectiveModelForTier(tier, baseModel)
	targetReasoning := effectiveReasoningDisplay(cfg, targetProv, targetModel, tier)

	e.mu.Lock()
	e.activeTier = tier.Name
	e.activeSource = "manual"
	e.activeReason = "Manuell (/router set)"
	e.hintTier = ""
	e.hintReason = ""
	e.lastDecision = Decision{
		Tier:      tier.Name,
		Source:    "manual",
		Reason:    "Manuell (/router set)",
		Provider:  targetProv.Name,
		Model:     targetModel,
		Reasoning: targetReasoning,
	}
	e.mu.Unlock()
	e.refresh()

	e.ui().Write(fmt.Sprintf("Router tier: %s -> %s/%s [%s]\n",
		core.SanitizeTerminalText(tier.Name),
		core.SanitizeTerminalText(emptyDash(targetProv.Name)),
		core.SanitizeTerminalText(emptyDash(targetModel)),
		core.SanitizeTerminalText(targetReasoning),
	), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runRouterReset() (int, error) {
	rc := e.LoadConfig()
	e.resetOverride(rc)
	e.refresh()

	e.mu.Lock()
	tier := e.activeTier
	e.mu.Unlock()
	if tier == "" {
		tier = "base"
	}
	e.ui().Write(fmt.Sprintf("Router reset: %s\n", core.SanitizeTerminalText(tier)), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runRouterStatusline(arg string) (int, error) {
	enabled, ok := parseConfigBool(arg)
	if !ok {
		return 1, fmt.Errorf("ungültiger Wert %q (erwartet: on|off)", arg)
	}
	e.mu.Lock()
	e.hasRuntimeStatusline = true
	e.runtimeStatusline = enabled
	e.mu.Unlock()

	if cfg := e.persistentConfig(); cfg != nil {
		if err := cfg.Save(map[string]any{"router": map[string]any{"statusline": enabled}}, true); err != nil {
			return 1, err
		}
	}
	e.refresh()
	e.ui().Write(fmt.Sprintf("Router statusline: %s\n", boolOnOff(enabled)), core.WriteOptions{})
	return 0, nil
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func boolOnOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func (e *Extension) routerCommand() core.Command {
	return core.Command{
		Name:        "router",
		Description: "Zeigt oder steuert das flüchtige Modell-Routing und die Router-Statuszeile",
		Options: map[string]string{
			"status":            "Zeigt Modus, aktives Tier, Zielmodell, Tiers und letzte Entscheidung",
			"auto":              "Aktiviert automatisches Regel- und Tool-Routing",
			"hint":              "Zeigt Routing-Empfehlungen ohne automatisches Umschalten",
			"off":               "Deaktiviert das Routing vollständig",
			"set <tier>":        "Setzt das aktive Tier manuell für den laufenden Betrieb",
			"reset":             "Setzt den Override auf resetTier oder die Benutzer-Basis zurück",
			"statusline on|off": "Blendet die separate Router-Statuszeile ein oder aus",
		},
		Run: e.runRouterCommand,
	}
}

// RegisterHooks registriert sämtliche Lifecycle-, Routing-, Guard- und UI-Hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("llm.current", -5, e.onLLMCurrentPhaseA)
	hooks.After("llm.current", 10, e.onLLMCurrentPhaseB)
	hooks.Before("agent.turn", 0, e.onBeforeAgentTurn)
	hooks.After("agent.turn", 0, e.onAfterAgentTurn)
	hooks.After("chat.start", 0, e.onChatLifecycle)
	hooks.After("chat.end", 0, e.onChatLifecycle)
	hooks.After("agent.sections", 0, e.onAgentSections)
	hooks.After("tools.list", 0, e.onToolsList)
	hooks.Before("tools.invoke", 0, e.onToolsInvoke)
	hooks.After("input.above", 10, e.onInputAbove)
	hooks.After("input.notes", 0, e.onInputNotes)
}

// RegisterCommands registriert /router in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.routerCommand())
}

// RegisterTools registriert bzw. synchronisiert das Tool switch_model_tier in reg.
func (e *Extension) RegisterTools(reg *tools.Registry) {
	if e == nil {
		return
	}
	if reg != nil {
		e.Tools = reg
	}
	e.syncTools()
}

// Register registriert Hooks, Commands und Tools der Router-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
	e.RegisterTools(e.toolsRegistry())
}

// Plugin liefert das gebündelte Plugin s0lite/router für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Router",
			Description: "Flüchtiges Modell-/Reasoning-Routing pro Turn und Tool-Step, switch_model_tier, Guards und Statuszeile",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			e.registeredAsPlugin.Store(true)
			reg.After("llm.current", -5, e.onLLMCurrentPhaseA)
			reg.After("llm.current", 10, e.onLLMCurrentPhaseB)
			reg.Before("agent.turn", 0, e.onBeforeAgentTurn)
			reg.After("agent.turn", 0, e.onAfterAgentTurn)
			reg.After("chat.start", 0, e.onChatLifecycle)
			reg.After("chat.end", 0, e.onChatLifecycle)
			reg.After("agent.sections", 0, e.onAgentSections)
			reg.After("tools.list", 0, e.onToolsList)
			reg.Before("tools.invoke", 0, e.onToolsInvoke)
			reg.After("input.above", 10, e.onInputAbove)
			reg.After("input.notes", 0, e.onInputNotes)
			reg.RegisterCommand(e.routerCommand())
			e.syncTools()
		},
	}
}
