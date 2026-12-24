package router

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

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
				g.invalid = true
			} else {
				g.Tools = list
			}
		}
		if v, exists := m["pathGlobs"]; exists && v != nil {
			list, err := parseStringSlice(v, fmt.Sprintf("router.guards[%d].pathGlobs", idx))
			if err != nil {
				*errs = append(*errs, err.Error())
				g.invalid = true
			} else {
				for _, glob := range list {
					if err := validateGlobSyntax(glob); err != nil {
						*errs = append(*errs, fmt.Sprintf("router.guards[%d].pathGlobs: ungültiger Glob %q: %v", idx, glob, err))
						g.invalid = true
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
					g.invalid = true
					continue
				}
				for _, pat := range list {
					re, err := regexp.Compile(pat)
					if err != nil {
						*errs = append(*errs, fmt.Sprintf("router.guards[%d].%s: ungültige Regex %q: %v", idx, patKey, pat, err))
						g.invalid = true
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
					g.invalid = true
				}
			}
		}
		if v, exists := m["order"]; exists && v != nil {
			switch ov := v.(type) {
			case []any, []string:
				list, err := parseStringSlice(ov, fmt.Sprintf("router.guards[%d].order", idx))
				if err != nil {
					*errs = append(*errs, err.Error())
					g.invalid = true
				} else {
					g.Order = list
				}
			default:
				if p, ok := parseIntValue(ov); ok {
					g.Priority = p
				} else {
					*errs = append(*errs, fmt.Sprintf("router.guards[%d].order: Array oder Ganzzahl erwartet", idx))
					g.invalid = true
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

func extractCurrentFromCall(call *core.Call) (llm.Current, bool, error) {
	var cur llm.Current
	isPtr := false
	if call == nil {
		return cur, false, nil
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
			if passed, err := core.CallArg[llm.Current](call, 0); err == nil {
				return passed, false, nil
			}
			passedPtr, err := core.CallArg[*llm.Current](call, 0)
			if err != nil {
				return cur, false, fmt.Errorf("llm.current erwartet llm.Current oder *llm.Current: %w", err)
			}
			if passedPtr != nil {
				cur = *passedPtr
			}
		}
	}
	return cur, isPtr, nil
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

	cur, isPtr, err := extractCurrentFromCall(call)
	if err != nil {
		return err
	}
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
	activeSource := e.activeSource
	e.mu.Unlock()
	if activeName == "" || (rc.Mode == ModeHint && activeSource != "manual") {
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

	cur, isPtr, err := extractCurrentFromCall(call)
	if err != nil {
		return err
	}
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
	activeSource := e.activeSource
	e.mu.Unlock()
	if activeName == "" || (rc.Mode == ModeHint && activeSource != "manual") {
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

func (e *Extension) onWrapAgentWork(call *core.Call, next func() error) error {
	isContinue := false
	if call != nil && len(call.Args) > 0 {
		job, err := core.CallArg[string](call, 0)
		if err != nil {
			return err
		}
		isContinue = job == "continue"
	}
	if !isContinue {
		return next()
	}
	e.continueWorkDepth.Add(1)
	defer e.continueWorkDepth.Add(-1)
	return next()
}

// onBeforeAgentTurn klassifiziert ausschließlich neue User-Prompts (keine agent.Continue-
// bzw. /continue-Fortsetzungen). Bei autoReset == false bleibt ein zuvor aktives Tier
// absichtlich bestehen, wenn ein Folgeprompt keine Regel trifft, bis eine neue Regel greift,
// switch_model_tier umschaltet oder /router reset aufgerufen wird.
func (e *Extension) onBeforeAgentTurn(call *core.Call) error {
	if call == nil || !e.isPluginActive() || len(call.Args) == 0 {
		return nil
	}
	if e.continueWorkDepth.Load() > 0 {
		return nil
	}
	prompt, err := core.CallArg[string](call, 0)
	if err != nil {
		return err
	}
	if strings.TrimSpace(prompt) == "" {
		return nil
	}

	rc := e.LoadConfig()
	if rc.Mode != ModeAuto && rc.Mode != ModeHint {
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

	firstIdx, matchCount := EvaluateRules(rc.Rules, prompt)
	e.routingTel.Record(matchCount)

	var matchedRule *RuleSpec
	var matchedTier TierSpec
	if firstIdx >= 0 {
		for i := firstIdx; i < len(rc.Rules); i++ {
			r := rc.Rules[i]
			if i > firstIdx && !ruleMatches(r, prompt) {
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
			curProv, curModel, curRank := baseProv, baseModel, 0
			if e.activeTier != "" {
				if curSpec, ok := resolveTierInMap(tierMap, e.activeTier); ok {
					curProv = effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, curSpec).Name
					curModel = effectiveModelForTier(curSpec, baseModel)
					if r, ok := resolveTierRank(curSpec.Name, rc.TierOrder, tierMap); ok {
						curRank = r
					}
				}
			}
			targetRank, _ := resolveTierRank(matchedTier.Name, rc.TierOrder, tierMap)
			if ok, _ := e.cacheTel.CheckSwitch(LoadCacheGuardConfig(cfg), curProv, curModel, curRank, targetProv.Name, targetModel, targetRank, false, false); !ok {
				break
			}
			if !strings.EqualFold(curProv, targetProv.Name) || !strings.EqualFold(curModel, targetModel) {
				e.cacheTel.Invalidate()
			}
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

func (e *Extension) resetOverride(rc RouterConfig, clearHint bool) {
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)

	e.mu.Lock()
	defer e.mu.Unlock()

	if clearHint {
		e.hintTier = ""
		e.hintReason = ""
	}

	// resetTier greift nur im auto-Modus; im hint-/off-Modus erfolgt kein automatisches Umschalten.
	if rc.Mode == ModeAuto && rc.ResetTier != "" && len(tierMap) > 0 {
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
	// Im Hint-Modus bleiben Empfehlungen nach Turn-Ende sichtbar, damit der Nutzer
	// den Hinweis am nächsten Prompt in input.notes und Statuszeile sehen und anwenden kann.
	e.resetOverride(rc, false)
	e.refresh()
	return nil
}

func (e *Extension) onLLMCompleteWrap(call *core.Call, next func() error) error {
	if !e.isPluginActive() {
		return next()
	}
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	rc := e.LoadConfig()
	tierMap, _ := tiersForProvider(rc, baseProv)
	prov, model, _ := e.currentProviderModelAndRank(rc, tierMap, cfg, baseProv, baseModel)
	gen := e.cacheTel.BeginCall()

	err := next()
	if err == nil && call != nil {
		if resp, ok := call.Result.(llm.Response); ok {
			e.cacheTel.Record(gen, prov, model, resp.Usage)
		}
	}
	return err
}

func (e *Extension) onCacheInvalidate(_ *core.Call) error {
	e.cacheTel.Invalidate()
	return nil
}

func (e *Extension) currentProviderModelAndRank(rc RouterConfig, tierMap map[string]TierSpec, cfg *core.Config, baseProv, baseModel string) (prov, model string, rank int) {
	prov, model = baseProv, baseModel
	e.mu.Lock()
	curTierName := e.activeTier
	e.mu.Unlock()
	if curTierName != "" {
		if curSpec, ok := resolveTierInMap(tierMap, curTierName); ok {
			p := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, curSpec)
			prov = p.Name
			model = effectiveModelForTier(curSpec, baseModel)
			if r, ok := resolveTierRank(curSpec.Name, rc.TierOrder, tierMap); ok {
				rank = r
			}
		}
	}
	return prov, model, rank
}

func (e *Extension) onChatLifecycle(_ *core.Call) error {
	e.cacheTel.Invalidate()
	if !e.isPluginActive() {
		return nil
	}
	rc := e.LoadConfig()
	if !rc.AutoReset {
		return nil
	}
	e.resetOverride(rc, true)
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

	curProv, curModel, curRank := e.currentProviderModelAndRank(rc, tierMap, cfg, baseProv, baseModel)
	targetRank, _ := resolveTierRank(tier.Name, rc.TierOrder, tierMap)
	if ok, blockReason := e.cacheTel.CheckSwitch(LoadCacheGuardConfig(cfg), curProv, curModel, curRank, targetProv.Name, targetModel, targetRank, false, false); !ok {
		return tools.Result{
			Text: "Error: " + blockReason,
			OK:   tools.BoolPtr(false),
		}, nil
	}
	if !strings.EqualFold(curProv, targetProv.Name) || !strings.EqualFold(curModel, targetModel) {
		e.cacheTel.Invalidate()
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
