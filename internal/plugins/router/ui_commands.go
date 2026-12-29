package router

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"os"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func effectiveReasoningDisplay(cfg *core.Config, prov llm.Provider, modelID string, tier TierSpec) string {
	r := strings.ToLower(strings.TrimSpace(tier.Reasoning))
	if r != "" && r != "default" {
		return r
	}
	fieldPath, err := core.ReasoningFieldPath(prov.Reasoning.Field)
	if err != nil {
		return "default"
	}
	return core.CurrentReasoningLevel(cfg, prov.Name, modelID, fieldPath)
}

func (e *Extension) statusLineWithConfig(rc RouterConfig) string {
	cfg := e.config()
	baseProv, baseModel := core.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return ""
	}

	e.mu.Lock()
	activeName := e.activeTier
	activeSource := e.activeSource
	activeReason := e.activeReason
	hintTier := e.hintTier
	hintReason := e.hintReason
	e.mu.Unlock()

	tierDisplay := "base"
	var prov llm.Provider
	if baseProv != "" {
		if loaded, ok := resolveProviderFromConfig(cfg, baseProv); ok {
			prov = loaded
		} else {
			prov = llm.Provider{Name: baseProv}
		}
	}
	targetModel := baseModel
	targetReasoning := "default"
	if prov.Name != "" && targetModel != "" {
		if fp, err := core.ReasoningFieldPath(prov.Reasoning.Field); err == nil {
			targetReasoning = core.CurrentReasoningLevel(cfg, prov.Name, targetModel, fp)
		}
	}

	tierApplies := rc.Mode == ModeAuto || (rc.Mode == ModeHint && activeSource == "manual")
	if tierApplies && activeName != "" {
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
		termtext.SanitizeSingleLineTrimmed(rc.Mode),
		termtext.SanitizeSingleLineTrimmed(tierDisplay),
		termtext.SanitizeSingleLineTrimmed(provName),
		termtext.SanitizeSingleLineTrimmed(targetModel),
		termtext.SanitizeSingleLineTrimmed(targetReasoning),
	)

	if rc.Mode == ModeHint && hintTier != "" {
		hintPart := "hint -> " + termtext.SanitizeSingleLineTrimmed(hintTier)
		if hintReason != "" {
			hintPart += " (" + termtext.SanitizeSingleLineTrimmed(hintReason) + ")"
		}
		line += " · " + hintPart
	} else if tierApplies && activeReason != "" && activeName != "" {
		line += " · " + termtext.SanitizeSingleLineTrimmed(activeReason)
	}

	return termtext.SanitizeSingleLineTrimmed(line)
}

func (e *Extension) compactStatuslineText(rc RouterConfig) string {
	cfg := e.config()
	baseProv, baseModel := core.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return ""
	}

	e.mu.Lock()
	activeName := e.activeTier
	hintTier := e.hintTier
	e.mu.Unlock()

	baseLabel := core.FormatModelWithReasoning(baseModel, core.ModelReasoningLevel(cfg, baseProv, baseModel))
	formatTierModel := func(spec TierSpec, model string) string {
		effort := strings.TrimSpace(spec.Reasoning)
		if effort == "" {
			prov := strings.TrimSpace(spec.Provider)
			if prov == "" {
				prov = baseProv
			}
			effort = core.ModelReasoningLevel(cfg, prov, model)
		}
		return core.FormatModelWithReasoning(model, effort)
	}

	mode := strings.ToLower(strings.TrimSpace(rc.Mode))
	if mode == ModeAuto && activeName != "" {
		if s := formatAutoTierStatus(tierMap, activeName, baseModel, baseLabel, formatTierModel); s != "" {
			return s
		}
	}
	if mode == ModeHint && hintTier != "" {
		if spec, ok := tierMap[hintTier]; ok && strings.TrimSpace(spec.Model) != "" && baseModel != "" {
			targetLabel := formatTierModel(spec, strings.TrimSpace(spec.Model))
			return termtext.SanitizeSingleLineTrimmed("⇄ " + baseLabel + " ~> " + targetLabel)
		}
		return termtext.SanitizeSingleLineTrimmed("⇄ hint:" + hintTier)
	}
	return termtext.SanitizeSingleLineTrimmed("⇄ " + mode)
}

func (e *Extension) onStatuslineItems(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	rc := e.LoadConfig()
	if !rc.Statusline {
		return nil
	}
	text := e.compactStatuslineText(rc)
	if text == "" {
		return nil
	}
	core.AppendStatusItem(call, core.StatusItem{
		Title: "router",
		Text:  text,
	})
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
	u := core.ResolveUI(e.UI)
	if rc.Mode == ModeHint && hintTier != "" {
		msg := fmt.Sprintf("Router-Hinweis: empfiehlt Tier %q", termtext.SanitizeSingleLineTrimmed(hintTier))
		if hintReason != "" {
			msg += " (" + termtext.SanitizeSingleLineTrimmed(hintReason) + ")"
		}
		msg += " — /router set " + termtext.SanitizeSingleLineTrimmed(hintTier)
		notes = append(notes, u.Paint(termtext.SanitizeTerminalText(msg), "warning", false))
	}
	if len(rc.Errors) > 0 {
		errLine := "Router-Konfiguration: " + rc.Errors[0]
		if len(rc.Errors) > 1 {
			errLine += fmt.Sprintf(" (+%d weitere, siehe /router status)", len(rc.Errors)-1)
		} else {
			errLine += " (siehe /router status)"
		}
		notes = append(notes, u.Paint(termtext.SanitizeTerminalText(errLine), "warning", false))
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
			core.ResolveUI(e.UI).Write(fmt.Sprintf("Router statusline: %s\n", state), core.WriteOptions{})
			return 0, nil
		}
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /router statusline on|off")
		}
		return e.runRouterStatusline(rest[0])
	case "check":
		if len(rest) > 0 {
			return 1, errors.New("Verwendung: /router check")
		}
		return e.runRouterCheck()
	case "test":
		prompt := extractRouterTestPrompt(ctx, args, fields)
		if strings.TrimSpace(prompt) == "" {
			return 1, errors.New("Verwendung: /router test <prompt>")
		}
		return e.runRouterTest(prompt)
	default:
		return 1, errors.New("Verwendung: /router [status|auto|hint|off|set <tier>|reset|statusline on|off|check|test <prompt>]")
	}
}

func (e *Extension) runRouterStatus() (int, error) {
	rc := e.LoadConfig()
	cfg := e.config()
	baseProv, baseModel := core.ActiveProviderAndModel(cfg)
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

	u := core.ResolveUI(e.UI)
	modeNote := termtext.SanitizeSingleLineTrimmed(rc.Mode)
	if rc.ModeFromRuntime {
		modeNote += " (Laufzeit-Override)"
	} else if rc.ModeFromEnv {
		modeNote += fmt.Sprintf(" (via %s)", EnvRouterMode)
	}
	u.Write(fmt.Sprintf("Router mode: %s\n", modeNote), core.WriteOptions{})
	u.Write(fmt.Sprintf("Auto-Reset: %v (resetTier: %s)\n", rc.AutoReset, termtext.SanitizeSingleLineTrimmed(emptyDash(rc.ResetTier))), core.WriteOptions{})
	u.Write(fmt.Sprintf("Statusline: %s\n", boolOnOff(rc.Statusline)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Base: %s/%s\n", termtext.SanitizeSingleLineTrimmed(emptyDash(baseProv)), termtext.SanitizeSingleLineTrimmed(emptyDash(baseModel))), core.WriteOptions{})
	activeLine := fmt.Sprintf("Active tier: %s (source: %s)", termtext.SanitizeSingleLineTrimmed(activeTier), termtext.SanitizeSingleLineTrimmed(emptyDash(activeSource)))
	if activeSource == "manual" {
		switch {
		case rc.Mode == ModeOff:
			activeLine += " — inaktiv (Modus off)"
		case rc.AutoReset:
			activeLine += " — Regel-Routing pausiert; wird nach dem Turn zurückgesetzt"
		default:
			activeLine += " — Regel-Routing pausiert bis /router reset"
		}
	}
	u.Write(activeLine+"\n", core.WriteOptions{})
	if activeReason != "" {
		u.Write(fmt.Sprintf("Reason: %s\n", termtext.SanitizeSingleLineTrimmed(activeReason)), core.WriteOptions{})
	}
	if line := e.statusLineWithConfig(rc); line != "" {
		u.Write(fmt.Sprintf("Effective: %s\n", line), core.WriteOptions{})
	}
	if hintTier != "" {
		u.Write(fmt.Sprintf("Hint: %s (%s)\n", termtext.SanitizeSingleLineTrimmed(hintTier), termtext.SanitizeSingleLineTrimmed(hintReason)), core.WriteOptions{})
	}
	if lastDec.Tier != "" {
		u.Write(fmt.Sprintf("Last decision: %s [%s] -> %s/%s (%s)\n",
			termtext.SanitizeSingleLineTrimmed(lastDec.Tier),
			termtext.SanitizeSingleLineTrimmed(lastDec.Source),
			termtext.SanitizeSingleLineTrimmed(emptyDash(lastDec.Provider)),
			termtext.SanitizeSingleLineTrimmed(emptyDash(lastDec.Model)),
			termtext.SanitizeSingleLineTrimmed(emptyDash(lastDec.Reason)),
		), core.WriteOptions{})
	}

	if len(tierMap) > 0 {
		u.Write(fmt.Sprintf("Tiers (%s):\n", termtext.SanitizeSingleLineTrimmed(matchedProv)), core.WriteOptions{})
		for _, name := range sortedTierNames(tierMap) {
			t := tierMap[name]
			targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, t)
			targetModel := effectiveModelForTier(t, baseModel)
			targetReason := effectiveReasoningDisplay(cfg, targetProv, targetModel, t)
			line := fmt.Sprintf("  - %s -> %s/%s [%s]", name, emptyDash(targetProv.Name), emptyDash(targetModel), targetReason)
			if t.Description != "" {
				line += " — " + t.Description
			}
			u.Write(termtext.SanitizeSingleLineTrimmed(line)+"\n", core.WriteOptions{})
		}
	} else {
		u.Write("Tiers: (keine für aktiven Provider konfiguriert)\n", core.WriteOptions{})
	}

	u.Write(fmt.Sprintf("Rules: %d · Guards: %d\n", len(rc.Rules), len(rc.Guards)), core.WriteOptions{})
	tel := e.TelemetrySnapshot()
	u.Write(fmt.Sprintf("Telemetry: matched=%d · unmatched=%d · multi_match=%d\n", tel.Matched, tel.Unmatched, tel.MultiMatch), core.WriteOptions{})
	for _, errMsg := range rc.Errors {
		u.Write("Warnung: "+termtext.SanitizeSingleLineTrimmed(errMsg)+"\n", core.WriteOptions{Color: "warning"})
	}
	if len(rc.Warnings) > 0 {
		u.Write("Hinweis: Regel-Warnungen (valide Regeln bleiben aktiv):\n", core.WriteOptions{Color: "warning"})
		for _, warnMsg := range rc.Warnings {
			u.Write("  - "+termtext.SanitizeSingleLineTrimmed(warnMsg)+"\n", core.WriteOptions{Color: "warning"})
		}
	}
	return 0, nil
}

func (e *Extension) runRouterMode(mode string) (int, error) {
	cfg := e.persistentConfig()
	if cfg != nil {
		if err := cfg.Save(map[string]any{"router": map[string]any{"mode": mode}}, true); err != nil {
			return 1, err
		}
	}

	envModeRaw := strings.TrimSpace(os.Getenv(EnvRouterMode))
	e.mu.Lock()
	e.cfgCache = routerConfigCache{}
	if cfg == nil || envModeRaw != "" {
		e.hasRuntimeMode = true
		e.runtimeMode = mode
		e.runtimeModeEnvSnap = envModeRaw
	} else {
		e.hasRuntimeMode = false
		e.runtimeMode = ""
		e.runtimeModeEnvSnap = ""
	}
	switch mode {
	case ModeOff:
		e.activeTier = ""
		e.activeSource = "base"
		e.activeReason = ""
		e.hintTier = ""
		e.hintReason = ""
	case ModeHint:
		if e.activeSource != "manual" {
			e.activeTier = ""
			e.activeSource = "base"
			e.activeReason = ""
		}
	}
	e.mu.Unlock()

	e.syncTools()
	e.refresh()
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Router mode: %s\n", mode), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runRouterSet(tierName string) (int, error) {
	rc := e.LoadConfig()
	cfg := e.config()
	baseProv, baseModel := core.ActiveProviderAndModel(cfg)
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
	e.lastDecision = routerDecision{
		Tier:      tier.Name,
		Source:    "manual",
		Reason:    "Manuell (/router set)",
		Provider:  targetProv.Name,
		Model:     targetModel,
		Reasoning: targetReasoning,
	}
	e.mu.Unlock()
	e.refresh()

	if rc.Mode == ModeOff {
		core.ResolveUI(e.UI).Write(fmt.Sprintf("Warnung: Router ist aus (Modus off) — Tier %s -> %s/%s [%s] wurde nur vorgemerkt und ist inaktiv; zuerst /router auto oder /router hint ausführen.\n",
			termtext.SanitizeSingleLineTrimmed(tier.Name),
			termtext.SanitizeSingleLineTrimmed(emptyDash(targetProv.Name)),
			termtext.SanitizeSingleLineTrimmed(emptyDash(targetModel)),
			termtext.SanitizeSingleLineTrimmed(targetReasoning),
		), core.WriteOptions{Color: "warning"})
		return 0, nil
	}

	lifecycleNote := " (Regel-Routing pausiert bis /router reset)"
	if rc.AutoReset {
		if rc.ResetTier != "" {
			lifecycleNote = fmt.Sprintf(" (Regel-Routing pausiert; wird nach dem Turn auf %s zurückgesetzt)", termtext.SanitizeSingleLineTrimmed(rc.ResetTier))
		} else {
			lifecycleNote = " (Regel-Routing pausiert; wird nach dem Turn auf Benutzer-Basis zurückgesetzt)"
		}
	}

	core.ResolveUI(e.UI).Write(fmt.Sprintf("Router tier: %s -> %s/%s [%s]%s\n",
		termtext.SanitizeSingleLineTrimmed(tier.Name),
		termtext.SanitizeSingleLineTrimmed(emptyDash(targetProv.Name)),
		termtext.SanitizeSingleLineTrimmed(emptyDash(targetModel)),
		termtext.SanitizeSingleLineTrimmed(targetReasoning),
		lifecycleNote,
	), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runRouterReset() (int, error) {
	rc := e.LoadConfig()
	e.resetOverride(rc, true)
	e.refresh()

	e.mu.Lock()
	tier := e.activeTier
	e.mu.Unlock()
	if tier == "" {
		tier = "base"
	}
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Router reset: %s\n", termtext.SanitizeSingleLineTrimmed(tier)), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runRouterStatusline(arg string) (int, error) {
	enabled, ok := parseConfigBool(arg)
	if !ok {
		return 1, fmt.Errorf("ungültiger Wert %q (erwartet: on|off)", arg)
	}
	cfg := e.persistentConfig()
	if cfg != nil {
		if err := cfg.Save(map[string]any{"router": map[string]any{"statusline": enabled}}, true); err != nil {
			return 1, err
		}
	}
	e.mu.Lock()
	e.cfgCache = routerConfigCache{}
	if cfg == nil {
		e.hasRuntimeStatusline = true
		e.runtimeStatusline = enabled
	} else {
		e.hasRuntimeStatusline = false
		e.runtimeStatusline = false
	}
	e.mu.Unlock()

	e.refresh()
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Router statusline: %s\n", boolOnOff(enabled)), core.WriteOptions{})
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
			"set <tier>":        "Setzt das aktive Tier manuell (pausiert Regel-Routing; bei autoReset bis Turn-Ende)",
			"reset":             "Setzt den Override auf resetTier oder die Benutzer-Basis zurück",
			"statusline on|off": "Blendet die separate Router-Statuszeile ein oder aus",
			"check":             "Prüft Router-Konfiguration, Regel-Erreichbarkeit und router.tests ohne LLM-Aufruf",
			"test <prompt>":     "Simuliert die Regel-Auswertung für einen Prompt ohne LLM-Aufruf oder Zustandsänderung",
		},
		Run: e.runRouterCommand,
	}
}

type hookRegistrar interface {
	Before(name string, order int, fn core.BeforeFunc)
	After(name string, order int, fn core.AfterFunc)
	Wrap(name string, order int, fn core.WrapFunc)
}

func (e *Extension) registerHooksOn(target hookRegistrar) {
	if e == nil || target == nil {
		return
	}
	if !e.hooksRegistered.CompareAndSwap(false, true) {
		return
	}
	target.After(core.HookLLMCurrent, -5, e.onLLMCurrentPhaseA)
	target.After(core.HookLLMCurrent, 10, e.onLLMCurrentPhaseB)
	target.Wrap(core.HookAgentWork, 0, e.onWrapAgentWork)
	target.Before(core.HookAgentTurn, 0, e.onBeforeAgentTurn)
	target.After(core.HookAgentTurn, 0, e.onAfterAgentTurn)
	target.After(core.HookChatStart, 0, e.onChatLifecycle)
	target.After(core.HookChatEnd, 0, e.onChatLifecycle)
	target.After(core.HookAgentRestart, 0, e.onCacheInvalidate)
	target.After(core.HookChatNew, 0, e.onCacheInvalidate)
	target.After(core.HookCompactionFinish, 0, e.onCacheInvalidate)
	target.Wrap(core.HookLLMComplete, 0, e.onLLMCompleteWrap)
	target.After(core.HookAgentSections, 0, e.onAgentSections)
	target.After(core.HookToolsList, 0, e.onToolsList)
	target.Before(core.HookToolsInvoke, 0, e.onToolsInvoke)
	target.After(core.HookStatuslineItems, 0, e.onStatuslineItems)
	target.After(core.HookInputNotes, 0, e.onInputNotes)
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
			if reg != nil {
				e.registerHooksOn(reg)
				reg.RegisterCommand(e.routerCommand())
			}
			e.syncTools()
		},
	}
}

func formatAutoTierStatus(tierMap map[string]TierSpec, activeName, baseModel, baseLabel string, formatTierModel func(TierSpec, string) string) string {
	spec, ok := tierMap[activeName]
	if !ok {
		return ""
	}
	targetModel := strings.TrimSpace(spec.Model)
	if targetModel == "" {
		targetModel = baseModel
	}
	if targetModel == "" {
		return ""
	}
	targetLabel := formatTierModel(spec, targetModel)
	if baseModel != "" && (baseModel != targetModel || baseLabel != targetLabel) {
		return termtext.SanitizeSingleLineTrimmed("⇄ " + baseLabel + " -> " + targetLabel)
	}
	return termtext.SanitizeSingleLineTrimmed("⇄ " + activeName + ":" + targetLabel)
}
