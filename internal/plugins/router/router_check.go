package router

import (
	"context"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

type goldenTestResult struct {
	Index          int
	ExpectTier     string
	ActualTier     string
	MatchedRuleIdx int
	Passed         bool
	Skipped        bool
	Warning        string
}

type ruleMatchInfo struct {
	cfgIdx int
	rule   RuleSpec
}

func parseTestsSlice(raw []any, errs *[]string) []RouterTestSpec {
	out := make([]RouterTestSpec, 0, len(raw))
	for idx, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("router.tests[%d]: Objekt erwartet (bekam %T)", idx, item))
			continue
		}
		spec := RouterTestSpec{srcIdx: idx, hasSrcIdx: true}
		if v, exists := m["prompt"]; !exists || v == nil {
			*errs = append(*errs, fmt.Sprintf("router.tests[%d].prompt: darf nicht leer sein", idx))
			spec.invalid = true
		} else if s, ok := v.(string); !ok {
			*errs = append(*errs, fmt.Sprintf("router.tests[%d].prompt: Zeichenkette erwartet (bekam %T)", idx, v))
			spec.invalid = true
		} else if strings.TrimSpace(s) == "" {
			*errs = append(*errs, fmt.Sprintf("router.tests[%d].prompt: darf nicht leer sein", idx))
			spec.invalid = true
		} else {
			spec.Prompt = s
		}

		if v, exists := m["expectTier"]; exists && v != nil {
			if s, ok := v.(string); ok {
				spec.ExpectTier = strings.TrimSpace(s)
			} else {
				*errs = append(*errs, fmt.Sprintf("router.tests[%d].expectTier: Zeichenkette erwartet (bekam %T)", idx, v))
				spec.invalid = true
			}
		}
		out = append(out, spec)
	}
	return out
}

func testConfigIndex(test RouterTestSpec, fallback int) int {
	if test.hasSrcIdx {
		return test.srcIdx
	}
	return fallback
}

func tierLabelOrUnmatched(tier string) string {
	if strings.TrimSpace(tier) == "" {
		return "unmatched"
	}
	return tier
}

func evaluateGoldenTests(rules []RuleSpec, tests []RouterTestSpec) []goldenTestResult {
	if len(tests) == 0 {
		return nil
	}
	results := make([]goldenTestResult, 0, len(tests))
	for idx, test := range tests {
		cfgIdx := testConfigIndex(test, idx)
		if test.invalid {
			results = append(results, goldenTestResult{
				Index:          cfgIdx,
				ExpectTier:     test.ExpectTier,
				MatchedRuleIdx: -1,
				Skipped:        true,
			})
			continue
		}

		firstIdx, _ := evaluateRules(rules, test.Prompt)
		res := goldenTestResult{
			Index:          cfgIdx,
			ExpectTier:     test.ExpectTier,
			MatchedRuleIdx: -1,
		}
		if firstIdx < 0 {
			res.Passed = test.ExpectTier == ""
			if !res.Passed {
				res.Warning = fmt.Sprintf(
					"router.tests[%d]: erwartetes Tier %q, tatsächlich unmatched",
					cfgIdx,
					termtext.SanitizeSingleLineTrimmed(test.ExpectTier),
				)
			}
		} else {
			res.ActualTier = rules[firstIdx].Tier
			res.MatchedRuleIdx = ruleConfigIndex(rules[firstIdx], firstIdx)
			if test.ExpectTier == "" {
				res.Passed = false
				res.Warning = fmt.Sprintf(
					"router.tests[%d]: erwartetes unmatched, tatsächlich Tier %q (router.rules[%d])",
					cfgIdx,
					termtext.SanitizeSingleLineTrimmed(res.ActualTier),
					res.MatchedRuleIdx,
				)
			} else {
				res.Passed = strings.EqualFold(res.ActualTier, test.ExpectTier)
				if !res.Passed {
					res.Warning = fmt.Sprintf(
						"router.tests[%d]: erwartetes Tier %q, tatsächlich Tier %q (router.rules[%d])",
						cfgIdx,
						termtext.SanitizeSingleLineTrimmed(test.ExpectTier),
						termtext.SanitizeSingleLineTrimmed(res.ActualTier),
						res.MatchedRuleIdx,
					)
				}
			}
		}
		results = append(results, res)
	}
	return results
}

func (e *Extension) runRouterCheck() (int, error) {
	rc := e.LoadConfig()
	reachabilityWarnings := validateRuleReachability(rc.Rules)
	goldenResults := evaluateGoldenTests(rc.Rules, rc.Tests)

	var passedCount, failedCount, skippedCount int
	for _, r := range goldenResults {
		switch {
		case r.Skipped:
			skippedCount++
		case r.Passed:
			passedCount++
		default:
			failedCount++
		}
	}

	u := core.ResolveUI(e.UI)
	if len(rc.Errors) > 0 {
		u.Write(fmt.Sprintf("Errors (%d):\n", len(rc.Errors)), core.WriteOptions{Color: "warning"})
		for _, errMsg := range rc.Errors {
			u.Write("  - "+termtext.SanitizeSingleLineTrimmed(errMsg)+"\n", core.WriteOptions{Color: "warning"})
		}
	}
	if len(reachabilityWarnings) > 0 {
		u.Write(fmt.Sprintf("Reachability warnings (%d):\n", len(reachabilityWarnings)), core.WriteOptions{Color: "warning"})
		for _, warnMsg := range reachabilityWarnings {
			u.Write("  - "+termtext.SanitizeSingleLineTrimmed(warnMsg)+"\n", core.WriteOptions{Color: "warning"})
		}
	}

	if len(goldenResults) == 0 {
		u.Write("Golden tests: 0\n", core.WriteOptions{})
	} else {
		u.Write(fmt.Sprintf("Golden tests (%d):\n", len(goldenResults)), core.WriteOptions{})
		for _, r := range goldenResults {
			switch {
			case r.Skipped:
				line := fmt.Sprintf("  SKIP router.tests[%d]: ungültiges Schema (siehe Errors)", r.Index)
				u.Write(termtext.SanitizeSingleLineTrimmed(line)+"\n", core.WriteOptions{Color: "warning"})
			case r.Passed:
				line := fmt.Sprintf("  PASS router.tests[%d]: expect=%s actual=%s",
					r.Index,
					tierLabelOrUnmatched(r.ExpectTier),
					tierLabelOrUnmatched(r.ActualTier),
				)
				u.Write(termtext.SanitizeSingleLineTrimmed(line)+"\n", core.WriteOptions{})
			default:
				line := "  FAIL " + r.Warning
				u.Write(termtext.SanitizeSingleLineTrimmed(line)+"\n", core.WriteOptions{Color: "warning"})
			}
		}
	}

	ok := len(rc.Errors) == 0 && failedCount == 0
	summaryStatus := "PASS"
	summaryOpts := core.WriteOptions{}
	if !ok {
		summaryStatus = "FAIL"
		summaryOpts.Color = "warning"
	}
	summaryLine := fmt.Sprintf(
		"Summary: %s (passed=%d, failed=%d, skipped=%d, errors=%d, reachability_warnings=%d)",
		summaryStatus,
		passedCount,
		failedCount,
		skippedCount,
		len(rc.Errors),
		len(reachabilityWarnings),
	)
	u.Write(termtext.SanitizeSingleLineTrimmed(summaryLine)+"\n", summaryOpts)

	if !ok {
		return 1, fmt.Errorf("Router-Check fehlgeschlagen (%d Fehler, %d Golden-Abweichungen)", len(rc.Errors), failedCount)
	}
	return 0, nil
}

func extractRouterTestPrompt(ctx context.Context, args string, fields []string) string {
	if rawArgs, ok := core.CommandArgsFromContext(ctx); ok {
		if len(rawArgs) <= 1 {
			return ""
		}
		return strings.Join(rawArgs[1:], " ")
	}
	trimmed := strings.TrimSpace(args)
	if len(fields) == 0 {
		return ""
	}
	head := fields[0]
	if strings.HasPrefix(trimmed, head) {
		return strings.TrimLeft(trimmed[len(head):], " \t\n\r")
	}
	return ""
}

func (e *Extension) cacheGuardContextReport(
	rc RouterConfig,
	tierMap map[string]TierSpec,
	cfg *core.Config,
	baseProv, baseModel string,
	selectedTier *TierSpec,
) string {
	cg := loadCacheGuardConfig(cfg)

	e.cacheTel.mu.Lock()
	hasTel := e.cacheTel.hasTelemetry
	warm := e.cacheTel.cacheWarm
	tokens := e.cacheTel.promptTokens
	telProv := e.cacheTel.provider
	telModel := e.cacheTel.model
	e.cacheTel.mu.Unlock()

	cacheState := "unknown"
	if hasTel {
		if warm {
			cacheState = fmt.Sprintf("warm (tokens=%d, model=%s/%s)", tokens, emptyDash(telProv), emptyDash(telModel))
		} else {
			cacheState = fmt.Sprintf("cold (tokens=%d, model=%s/%s)", tokens, emptyDash(telProv), emptyDash(telModel))
		}
	}

	decision := "n/a"
	if selectedTier != nil {
		targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, *selectedTier)
		targetModel := effectiveModelForTier(*selectedTier, baseModel)
		curProv, curModel, curRank := e.currentProviderModelAndRank(rc, tierMap, cfg, baseProv, baseModel)
		targetRank, _ := resolveTierRank(selectedTier.Name, rc.TierOrder, tierMap)
		allowed, blockReason := e.cacheTel.CheckSwitch(cg, curProv, curModel, curRank, targetProv.Name, targetModel, targetRank, false, false)
		if allowed {
			decision = "allow"
		} else {
			decision = "blocked (" + blockReason + ")"
		}
	}

	return fmt.Sprintf(
		"enabled=%v, downgrade_max_context_tokens=%d, allow_on_cold_cache=%v, state=%s, decision=%s",
		cg.Enabled,
		cg.DowngradeMaxContextTokens,
		cg.AllowOnColdCache,
		cacheState,
		decision,
	)
}

func (e *Extension) runRouterTest(prompt string) (int, error) {
	rc := e.LoadConfig()
	cfg := e.config()
	baseProv, baseModel := core.ActiveProviderAndModel(cfg)
	tierMap, _ := tiersForProvider(rc, baseProv)

	firstIdx, _ := evaluateRules(rc.Rules, prompt)
	var matches []ruleMatchInfo
	if firstIdx >= 0 {
		for i := firstIdx; i < len(rc.Rules); i++ {
			if i > firstIdx && !ruleMatches(rc.Rules[i], prompt) {
				continue
			}
			matches = append(matches, ruleMatchInfo{
				cfgIdx: ruleConfigIndex(rc.Rules[i], i),
				rule:   rc.Rules[i],
			})
		}
	}

	var selectedMatch *ruleMatchInfo
	var selectedTier *TierSpec
	for idx := range matches {
		tier, found := resolveTierInMap(tierMap, matches[idx].rule.Tier)
		if !found {
			continue
		}
		selectedMatch = &matches[idx]
		tierCopy := tier
		selectedTier = &tierCopy
		break
	}

	modeDesc := rc.Mode
	if rc.ModeFromRuntime {
		modeDesc += " (Laufzeit-Override)"
	} else if rc.ModeFromEnv {
		modeDesc += fmt.Sprintf(" (via %s)", EnvRouterMode)
	}
	cacheDesc := e.cacheGuardContextReport(rc, tierMap, cfg, baseProv, baseModel, selectedTier)

	u := core.ResolveUI(e.UI)
	u.Write(termtext.SanitizeSingleLineTrimmed("Router test: prompt="+termtext.SanitizeSingleLineTrimmed(prompt))+"\n", core.WriteOptions{})
	u.Write(termtext.SanitizeSingleLineTrimmed("  mode: "+modeDesc)+"\n", core.WriteOptions{})
	u.Write(termtext.SanitizeSingleLineTrimmed("  cache_guard: "+cacheDesc)+"\n", core.WriteOptions{})

	if selectedMatch != nil && selectedTier != nil {
		targetProv := effectiveProviderForTier(cfg, llm.Provider{Name: baseProv}, baseProv, *selectedTier)
		targetModel := effectiveModelForTier(*selectedTier, baseModel)
		targetReasoning := effectiveReasoningDisplay(cfg, targetProv, targetModel, *selectedTier)
		selectedLine := fmt.Sprintf(
			"  Selected: %s -> %s/%s [%s] (router.rules[%d])",
			selectedTier.Name,
			emptyDash(targetProv.Name),
			emptyDash(targetModel),
			targetReasoning,
			selectedMatch.cfgIdx,
		)
		u.Write(termtext.SanitizeSingleLineTrimmed(selectedLine)+"\n", core.WriteOptions{})
	} else {
		selectedNote := "unmatched"
		if len(matches) > 0 {
			if len(tierMap) == 0 {
				selectedNote = "unmatched (keine Tiers für aktiven Provider konfiguriert)"
			} else {
				selectedNote = "unmatched (kein treffendes Tier im aktiven Provider-Mapping)"
			}
		}
		u.Write(termtext.SanitizeSingleLineTrimmed("  Selected: "+selectedNote)+"\n", core.WriteOptions{})
	}

	if len(matches) == 0 {
		u.Write("  Matches (0): none\n", core.WriteOptions{})
	} else {
		u.Write(fmt.Sprintf("  Matches (%d):\n", len(matches)), core.WriteOptions{})
		for _, m := range matches {
			reason := m.rule.Reason
			if reason == "" {
				reason = "-"
			}
			line := fmt.Sprintf("    - router.rules[%d]: tier=%s, reason=%s", m.cfgIdx, m.rule.Tier, reason)
			u.Write(termtext.SanitizeSingleLineTrimmed(line)+"\n", core.WriteOptions{})
		}
	}

	return 0, nil
}
