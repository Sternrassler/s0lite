package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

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
	Tier      string
	Match     string
	MinLen    int
	MaxLen    int
	Reason    string
	regex     *regexp.Regexp
	invalid   bool
	srcIdx    int
	hasSrcIdx bool
}

// RouterTestSpec beschreibt eine deterministische Golden-Rule-Assertion unter router.tests.
type RouterTestSpec struct {
	Prompt     string
	ExpectTier string
	invalid    bool
	srcIdx     int
	hasSrcIdx  bool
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
	invalid         bool
}

// RouterConfig enthält die aufgelöste und validierte Router-Konfiguration.
type RouterConfig struct {
	Mode            string
	ModeFromEnv     bool
	ModeFromRuntime bool
	AutoReset       bool
	ResetTier       string
	Statusline      bool
	Tiers           map[string]map[string]TierSpec
	Rules           []RuleSpec
	Guards          []GuardSpec
	Tests           []RouterTestSpec
	TierOrder       []string
	Errors          []string
	Warnings        []string
}

type parsedRouterSection struct {
	configMode        string
	hasConfigMode     bool
	invalidConfigMode bool
	autoReset         bool
	resetTier         string
	statusline        bool
	tierOrder         []string
	tiers             map[string]map[string]TierSpec
	rules             []RuleSpec
	guards            []GuardSpec
	tests             []RouterTestSpec
	errors            []string
}

type routerConfigCache struct {
	valid  bool
	cfg    *core.Config
	rawKey string
	parsed parsedRouterSection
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
	hooksRegistered    atomic.Bool
	continueWorkDepth  atomic.Int32

	mu                   sync.Mutex
	activeTier           string
	activeSource         string
	activeReason         string
	hintTier             string
	hintReason           string
	lastDecision         Decision
	hasRuntimeMode       bool
	runtimeMode          string
	runtimeModeEnvSnap   string
	hasRuntimeStatusline bool
	runtimeStatusline    bool
	cfgCache             routerConfigCache
	cacheTel             CacheTelemetry
	routingTel           RoutingTelemetry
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

// Sync synchronisiert die registrierten Tools mit der aktuellen Konfiguration und dem Plugin-Status
// und invalidiert den Konfigurations-Cache sowie sitzungsbezogene Laufzeit-Overrides.
func (e *Extension) Sync() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.cfgCache = routerConfigCache{}
	e.hasRuntimeMode = false
	e.runtimeMode = ""
	e.runtimeModeEnvSnap = ""
	e.hasRuntimeStatusline = false
	e.runtimeStatusline = false
	e.mu.Unlock()
	e.syncTools()
}

// Validate prüft die aktuelle Router-Konfiguration und liefert etwaige Validierungshinweise.
func (e *Extension) Validate() []string {
	return e.LoadConfig().Errors
}

func parseRouterSection(rawRouter any, exists bool) parsedRouterSection {
	parsed := parsedRouterSection{
		autoReset:  true,
		statusline: true,
		tiers:      make(map[string]map[string]TierSpec),
	}
	if !exists || rawRouter == nil {
		return parsed
	}
	routerMap, isMap := rawRouter.(map[string]any)
	if !isMap {
		parsed.errors = append(parsed.errors, fmt.Sprintf("router: Objekt erwartet (bekam %T)", rawRouter))
		return parsed
	}

	if rawMode, ok := routerMap["mode"]; ok && rawMode != nil {
		if s, isStr := rawMode.(string); isStr {
			if norm, valid := parseRouterMode(s); valid {
				parsed.configMode = norm
				parsed.hasConfigMode = true
			} else if strings.TrimSpace(s) != "" {
				parsed.invalidConfigMode = true
				parsed.errors = append(parsed.errors, fmt.Sprintf("router.mode: ungültiger Modus %q (erlaubt: auto, hint, off)", s))
			}
		} else {
			parsed.invalidConfigMode = true
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.mode: Zeichenkette erwartet (bekam %T)", rawMode))
		}
	}

	if rawAR, ok := routerMap["autoReset"]; ok && rawAR != nil {
		if b, valid := parseConfigBool(rawAR); valid {
			parsed.autoReset = b
		} else {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.autoReset: bool erwartet (bekam %T)", rawAR))
		}
	}

	if rawRT, ok := routerMap["resetTier"]; ok && rawRT != nil {
		if s, isStr := rawRT.(string); isStr {
			parsed.resetTier = strings.TrimSpace(s)
		} else {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.resetTier: Zeichenkette erwartet (bekam %T)", rawRT))
		}
	}

	if rawSL, ok := routerMap["statusline"]; ok && rawSL != nil {
		if b, valid := parseConfigBool(rawSL); valid {
			parsed.statusline = b
		} else {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.statusline: bool erwartet (bekam %T)", rawSL))
		}
	}

	if rawOrder, ok := routerMap["order"]; ok && rawOrder != nil {
		order, err := parseStringSlice(rawOrder, "router.order")
		if err != nil {
			parsed.errors = append(parsed.errors, err.Error())
		} else {
			parsed.tierOrder = order
		}
	}

	if rawTiers, ok := routerMap["tiers"]; ok && rawTiers != nil {
		tiersMap, isMap := rawTiers.(map[string]any)
		if !isMap {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.tiers: Objekt erwartet (bekam %T)", rawTiers))
		} else {
			parseTiersMap(tiersMap, parsed.tiers, &parsed.errors)
		}
	}

	if rawRules, ok := routerMap["rules"]; ok && rawRules != nil {
		rulesSlice, isSlice := rawRules.([]any)
		if !isSlice {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.rules: Array erwartet (bekam %T)", rawRules))
		} else {
			parsed.rules = parseRulesSlice(rulesSlice, &parsed.errors)
		}
	}

	if rawGuards, ok := routerMap["guards"]; ok && rawGuards != nil {
		guardsSlice, isSlice := rawGuards.([]any)
		if !isSlice {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.guards: Array erwartet (bekam %T)", rawGuards))
		} else {
			parsed.guards = parseGuardsSlice(guardsSlice, &parsed.errors)
		}
	}

	if rawTests, ok := routerMap["tests"]; ok && rawTests != nil {
		testsSlice, isSlice := rawTests.([]any)
		if !isSlice {
			parsed.errors = append(parsed.errors, fmt.Sprintf("router.tests: Array erwartet (bekam %T)", rawTests))
		} else {
			parsed.tests = parseTestsSlice(testsSlice, &parsed.errors)
		}
	}

	return parsed
}

// LoadConfig liest und validiert router.* aus core.Config inklusive S0LITE_ROUTER_MODE-Override.
// Der geparste Konfigurationsabschnitt (inkl. kompilierter Regexes) wird zwischengespeichert
// und bei Konfigurationsänderungen oder Sync() automatisch erneuert.
func (e *Extension) LoadConfig() RouterConfig {
	cfg := e.config()
	var rawRouter any
	var hasRouter bool
	if cfg != nil {
		rawRouter, hasRouter = cfg.Get("router")
	}

	cacheKey := ""
	cacheable := false
	if !hasRouter || rawRouter == nil {
		cacheKey = "null"
		cacheable = true
	} else if encoded, err := json.Marshal(rawRouter); err == nil {
		cacheKey = string(encoded)
		cacheable = true
	}

	var (
		hasRTMode     bool
		rtMode        string
		rtModeEnvSnap string
		hasRTSL       bool
		rtSL          bool
		parsed        parsedRouterSection
		cacheHit      bool
	)

	e.mu.Lock()
	hasRTMode = e.hasRuntimeMode
	rtMode = e.runtimeMode
	rtModeEnvSnap = e.runtimeModeEnvSnap
	hasRTSL = e.hasRuntimeStatusline
	rtSL = e.runtimeStatusline
	if cacheable && e.cfgCache.valid && e.cfgCache.cfg == cfg && e.cfgCache.rawKey == cacheKey {
		parsed = e.cfgCache.parsed
		cacheHit = true
	}
	e.mu.Unlock()

	if !cacheHit {
		parsed = parseRouterSection(rawRouter, hasRouter)
		if cacheable {
			e.mu.Lock()
			e.cfgCache = routerConfigCache{
				valid:  true,
				cfg:    cfg,
				rawKey: cacheKey,
				parsed: parsed,
			}
			e.mu.Unlock()
		}
	}

	out := RouterConfig{
		AutoReset:  parsed.autoReset,
		ResetTier:  parsed.resetTier,
		Statusline: parsed.statusline,
		Tiers:      parsed.tiers,
		Rules:      parsed.rules,
		Guards:     parsed.guards,
		Tests:      slices.Clone(parsed.tests),
		TierOrder:  parsed.tierOrder,
		Errors:     slices.Clone(parsed.errors),
		Warnings:   ValidateRuleReachability(parsed.rules),
	}

	if hasRTSL {
		out.Statusline = rtSL
	}

	// Effektiven Modus nach Priorität auflösen: aktiver Laufzeit-Override > Env > config.json > Default.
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
	if hasRTMode && rtModeEnvSnap == envModeRaw {
		out.Mode = rtMode
		out.ModeFromEnv = false
		out.ModeFromRuntime = true
	} else if out.Mode == "" {
		if invalidEnvMode || parsed.invalidConfigMode {
			out.Mode = ModeOff
		} else if parsed.hasConfigMode {
			out.Mode = parsed.configMode
		} else if len(out.Tiers) > 0 {
			out.Mode = ModeAuto
		} else {
			out.Mode = ModeOff
		}
	}

	var baseProv string
	var tierMap map[string]TierSpec
	if cfg != nil {
		baseProv, _ = extensions.ActiveProviderAndModel(cfg)
		tierMap, _ = tiersForProvider(out, baseProv)
	}

	if out.ResetTier != "" && len(tierMap) > 0 {
		if _, ok := resolveTierInMap(tierMap, out.ResetTier); !ok {
			out.Errors = append(out.Errors, fmt.Sprintf("router.resetTier: Tier %q für Provider %q nicht definiert", out.ResetTier, baseProv))
		}
	}

	for idx, guard := range out.Guards {
		if guard.invalid || guard.MinTier == "" {
			continue
		}
		order := guard.Order
		if len(order) == 0 {
			order = out.TierOrder
		}
		_, inTierMap := resolveTierInMap(tierMap, guard.MinTier)
		_, rankKnown := resolveTierRank(guard.MinTier, order, tierMap)
		if !inTierMap && !rankKnown {
			out.Errors = append(out.Errors, fmt.Sprintf("router.guards[%d].minTier: unbekanntes Tier %q (nicht in tiers, order oder Standard-Rangfolge definiert)", idx, guard.MinTier))
		} else if len(tierMap) > 0 && !inTierMap && suggestTierForGuard(guard, tierMap, out.TierOrder) == "" {
			out.Errors = append(out.Errors, fmt.Sprintf("router.guards[%d].minTier: kein konfiguriertes Tier für Provider %q erfüllt %q", idx, baseProv, guard.MinTier))
		}
	}

	for idx := range out.Tests {
		test := &out.Tests[idx]
		if test.invalid || test.ExpectTier == "" {
			continue
		}
		if _, ok := resolveTierInMap(tierMap, test.ExpectTier); !ok {
			out.Errors = append(out.Errors, fmt.Sprintf(
				"router.tests[%d].expectTier: Tier %q für Provider %q nicht definiert",
				testConfigIndex(*test, idx),
				singleLineSanitized(test.ExpectTier),
				singleLineSanitized(emptyDash(baseProv)),
			))
			test.invalid = true
		}
	}

	for _, res := range evaluateGoldenTests(out.Rules, out.Tests) {
		if !res.Skipped && !res.Passed && res.Warning != "" {
			out.Warnings = append(out.Warnings, res.Warning)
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
		rule := RuleSpec{srcIdx: idx, hasSrcIdx: true}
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
