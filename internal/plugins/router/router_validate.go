package router

import (
	"fmt"
	"math"
)

func effMaxLen(maxLen int) int {
	if maxLen == 0 {
		return math.MaxInt
	}
	return maxLen
}

func ruleShadows(a, b RuleSpec) bool {
	if a.invalid || b.invalid {
		return false
	}
	if a.Match != "" && a.Match != b.Match {
		return false
	}
	return a.MinLen <= b.MinLen && effMaxLen(a.MaxLen) >= effMaxLen(b.MaxLen)
}

func formatRuleLenInterval(minLen, maxLen int) string {
	if maxLen == 0 {
		return fmt.Sprintf("[%d, ∞]", minLen)
	}
	return fmt.Sprintf("[%d, %d]", minLen, maxLen)
}

func formatShadowWarning(shadowingIdx int, shadowing RuleSpec, shadowedIdx int, shadowed RuleSpec) string {
	kind := fmt.Sprintf("identisches match=%q", shadowing.Match)
	if shadowing.Match == "" {
		kind = "Catch-all"
	}
	return fmt.Sprintf(
		"router.rules[%d] (tier=%q) wird vollständig von router.rules[%d] (tier=%q, %s, Länge %s) beschattet und ist unerreichbar",
		shadowedIdx,
		shadowed.Tier,
		shadowingIdx,
		shadowing.Tier,
		kind,
		formatRuleLenInterval(shadowing.MinLen, shadowing.MaxLen),
	)
}

func ruleConfigIndex(rule RuleSpec, fallback int) int {
	if rule.hasSrcIdx {
		return rule.srcIdx
	}
	return fallback
}

// ValidateRuleReachability prüft gültige Regeln (!rule.invalid) in Evaluationsreihenfolge
// deterministisch auf vollständige Beschattung durch frühere Regeln und liefert Warnungen zurück.
func ValidateRuleReachability(rules []RuleSpec) []string {
	if len(rules) < 2 {
		return nil
	}
	var warnings []string
	for j := 1; j < len(rules); j++ {
		if rules[j].invalid {
			continue
		}
		for i := 0; i < j; i++ {
			if rules[i].invalid {
				continue
			}
			if ruleShadows(rules[i], rules[j]) {
				warnings = append(warnings, formatShadowWarning(
					ruleConfigIndex(rules[i], i),
					rules[i],
					ruleConfigIndex(rules[j], j),
					rules[j],
				))
				break
			}
		}
	}
	return warnings
}
