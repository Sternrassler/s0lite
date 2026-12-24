package router

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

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
// Sie wird bewusst angezeigt, sobald Tiers für den aktiven Provider konfiguriert sind
// (inkl. Modus "off", damit Status und /router sichtbar bleiben); onInputAbove blendet sie
// aus, wenn das Plugin deaktiviert ist, keine passenden Tiers existieren oder statusline == false.
func (e *Extension) StatusLine() string {
	return e.statusLineWithConfig(e.LoadConfig())
}

func (e *Extension) statusLineWithConfig(rc RouterConfig) string {
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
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
	} else if tierApplies && activeReason != "" && activeName != "" {
		line += " · " + singleLineSanitized(activeReason)
	}

	return singleLineSanitized(line)
}

func (e *Extension) compactStatuslineText(rc RouterConfig) string {
	cfg := e.config()
	baseProv, baseModel := extensions.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)
	if len(tierMap) == 0 {
		return ""
	}

	e.mu.Lock()
	activeName := e.activeTier
	hintTier := e.hintTier
	e.mu.Unlock()

	baseLabel := extensions.FormatModelWithReasoning(baseModel, extensions.ModelReasoningLevel(cfg, baseProv, baseModel))
	formatTierModel := func(spec TierSpec, model string) string {
		effort := strings.TrimSpace(spec.Reasoning)
		if effort == "" {
			prov := strings.TrimSpace(spec.Provider)
			if prov == "" {
				prov = baseProv
			}
			effort = extensions.ModelReasoningLevel(cfg, prov, model)
		}
		return extensions.FormatModelWithReasoning(model, effort)
	}

	mode := strings.ToLower(strings.TrimSpace(rc.Mode))
	if mode == ModeAuto && activeName != "" {
		if spec, ok := tierMap[activeName]; ok {
			targetModel := strings.TrimSpace(spec.Model)
			if targetModel == "" {
				targetModel = baseModel
			}
			targetLabel := formatTierModel(spec, targetModel)
			if baseModel != "" && targetModel != "" && (baseModel != targetModel || baseLabel != targetLabel) {
				return singleLineSanitized("⇄ " + baseLabel + " -> " + targetLabel)
			}
			if targetModel != "" {
				return singleLineSanitized("⇄ " + activeName + ":" + targetLabel)
			}
		}
	}
	if mode == ModeHint && hintTier != "" {
		if spec, ok := tierMap[hintTier]; ok && strings.TrimSpace(spec.Model) != "" && baseModel != "" {
			targetLabel := formatTierModel(spec, strings.TrimSpace(spec.Model))
			return singleLineSanitized("⇄ " + baseLabel + " ~> " + targetLabel)
		}
		return singleLineSanitized("⇄ hint:" + hintTier)
	}
	return singleLineSanitized("⇄ " + mode)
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
	extensions.AppendItem(call, extensions.Item{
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
		errLine := "Router-Konfiguration: " + rc.Errors[0]
		if len(rc.Errors) > 1 {
			errLine += fmt.Sprintf(" (+%d weitere, siehe /router status)", len(rc.Errors)-1)
		} else {
			errLine += " (siehe /router status)"
		}
		notes = append(notes, u.Paint(core.SanitizeTerminalText(errLine), "warning", false))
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
	modeNote := singleLineSanitized(rc.Mode)
	if rc.ModeFromRuntime {
		modeNote += " (Laufzeit-Override)"
	} else if rc.ModeFromEnv {
		modeNote += fmt.Sprintf(" (via %s)", EnvRouterMode)
	}
	u.Write(fmt.Sprintf("Router mode: %s\n", modeNote), core.WriteOptions{})
	u.Write(fmt.Sprintf("Auto-Reset: %v (resetTier: %s)\n", rc.AutoReset, singleLineSanitized(emptyDash(rc.ResetTier))), core.WriteOptions{})
	u.Write(fmt.Sprintf("Statusline: %s\n", boolOnOff(rc.Statusline)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Base: %s/%s\n", singleLineSanitized(emptyDash(baseProv)), singleLineSanitized(emptyDash(baseModel))), core.WriteOptions{})
	activeLine := fmt.Sprintf("Active tier: %s (source: %s)", singleLineSanitized(activeTier), singleLineSanitized(emptyDash(activeSource)))
	if activeSource == "manual" {
		if rc.Mode == ModeOff {
			activeLine += " — inaktiv (Modus off)"
		} else if rc.AutoReset {
			activeLine += " — Regel-Routing pausiert; wird nach dem Turn zurückgesetzt"
		} else {
			activeLine += " — Regel-Routing pausiert bis /router reset"
		}
	}
	u.Write(activeLine+"\n", core.WriteOptions{})
	if activeReason != "" {
		u.Write(fmt.Sprintf("Reason: %s\n", singleLineSanitized(activeReason)), core.WriteOptions{})
	}
	if line := e.statusLineWithConfig(rc); line != "" {
		u.Write(fmt.Sprintf("Effective: %s\n", line), core.WriteOptions{})
	}
	if hintTier != "" {
		u.Write(fmt.Sprintf("Hint: %s (%s)\n", singleLineSanitized(hintTier), singleLineSanitized(hintReason)), core.WriteOptions{})
	}
	if lastDec.Tier != "" {
		u.Write(fmt.Sprintf("Last decision: %s [%s] -> %s/%s (%s)\n",
			singleLineSanitized(lastDec.Tier),
			singleLineSanitized(lastDec.Source),
			singleLineSanitized(emptyDash(lastDec.Provider)),
			singleLineSanitized(emptyDash(lastDec.Model)),
			singleLineSanitized(emptyDash(lastDec.Reason)),
		), core.WriteOptions{})
	}

	if len(tierMap) > 0 {
		u.Write(fmt.Sprintf("Tiers (%s):\n", singleLineSanitized(matchedProv)), core.WriteOptions{})
		for _, name := range sortedTierNames(tierMap) {
			t := tierMap[name]
			targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, t)
			targetModel := effectiveModelForTier(t, baseModel)
			targetReason := effectiveReasoningDisplay(cfg, targetProv, targetModel, t)
			line := fmt.Sprintf("  - %s -> %s/%s [%s]", name, emptyDash(targetProv.Name), emptyDash(targetModel), targetReason)
			if t.Description != "" {
				line += " — " + t.Description
			}
			u.Write(singleLineSanitized(line)+"\n", core.WriteOptions{})
		}
	} else {
		u.Write("Tiers: (keine für aktiven Provider konfiguriert)\n", core.WriteOptions{})
	}

	u.Write(fmt.Sprintf("Rules: %d · Guards: %d\n", len(rc.Rules), len(rc.Guards)), core.WriteOptions{})
	tel := e.TelemetrySnapshot()
	u.Write(fmt.Sprintf("Telemetry: matched=%d · unmatched=%d · multi_match=%d\n", tel.Matched, tel.Unmatched, tel.MultiMatch), core.WriteOptions{})
	for _, errMsg := range rc.Errors {
		u.Write("Warnung: "+singleLineSanitized(errMsg)+"\n", core.WriteOptions{Color: "warning"})
	}
	if len(rc.Warnings) > 0 {
		u.Write("Hinweis: Regel-Warnungen (valide Regeln bleiben aktiv):\n", core.WriteOptions{Color: "warning"})
		for _, warnMsg := range rc.Warnings {
			u.Write("  - "+singleLineSanitized(warnMsg)+"\n", core.WriteOptions{Color: "warning"})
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

	if rc.Mode == ModeOff {
		e.ui().Write(fmt.Sprintf("Warnung: Router ist aus (Modus off) — Tier %s -> %s/%s [%s] wurde nur vorgemerkt und ist inaktiv; zuerst /router auto oder /router hint ausführen.\n",
			singleLineSanitized(tier.Name),
			singleLineSanitized(emptyDash(targetProv.Name)),
			singleLineSanitized(emptyDash(targetModel)),
			singleLineSanitized(targetReasoning),
		), core.WriteOptions{Color: "warning"})
		return 0, nil
	}

	lifecycleNote := " (Regel-Routing pausiert bis /router reset)"
	if rc.AutoReset {
		if rc.ResetTier != "" {
			lifecycleNote = fmt.Sprintf(" (Regel-Routing pausiert; wird nach dem Turn auf %s zurückgesetzt)", singleLineSanitized(rc.ResetTier))
		} else {
			lifecycleNote = " (Regel-Routing pausiert; wird nach dem Turn auf Benutzer-Basis zurückgesetzt)"
		}
	}

	e.ui().Write(fmt.Sprintf("Router tier: %s -> %s/%s [%s]%s\n",
		singleLineSanitized(tier.Name),
		singleLineSanitized(emptyDash(targetProv.Name)),
		singleLineSanitized(emptyDash(targetModel)),
		singleLineSanitized(targetReasoning),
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
	e.ui().Write(fmt.Sprintf("Router reset: %s\n", singleLineSanitized(tier)), core.WriteOptions{})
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
	target.After("llm.current", -5, e.onLLMCurrentPhaseA)
	target.After("llm.current", 10, e.onLLMCurrentPhaseB)
	target.Wrap("agent.work", 0, e.onWrapAgentWork)
	target.Before("agent.turn", 0, e.onBeforeAgentTurn)
	target.After("agent.turn", 0, e.onAfterAgentTurn)
	target.After("chat.start", 0, e.onChatLifecycle)
	target.After("chat.end", 0, e.onChatLifecycle)
	target.After("agent.restart", 0, e.onCacheInvalidate)
	target.After("chat.new", 0, e.onCacheInvalidate)
	target.After("compaction.finish", 0, e.onCacheInvalidate)
	target.Wrap("llm.complete", 0, e.onLLMCompleteWrap)
	target.After("agent.sections", 0, e.onAgentSections)
	target.After("tools.list", 0, e.onToolsList)
	target.Before("tools.invoke", 0, e.onToolsInvoke)
	target.After("statusline.items", 0, e.onStatuslineItems)
	target.After("input.notes", 0, e.onInputNotes)
}

// RegisterHooks registriert sämtliche Lifecycle-, Routing-, Guard- und UI-Hooks.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	e.registerHooksOn(hooks)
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
			if reg != nil {
				e.registerHooksOn(reg)
				reg.RegisterCommand(e.routerCommand())
			}
			e.syncTools()
		},
	}
}
