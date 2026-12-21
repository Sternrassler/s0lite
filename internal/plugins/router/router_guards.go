package router

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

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

func suggestTierForGuard(guard GuardSpec, tierMap map[string]TierSpec, globalOrder []string) string {
	minTier := strings.TrimSpace(guard.MinTier)
	if minTier == "" || len(tierMap) == 0 {
		return ""
	}
	if spec, ok := resolveTierInMap(tierMap, minTier); ok {
		return spec.Name
	}
	order := guard.Order
	if len(order) == 0 {
		order = globalOrder
	}
	minRank, minKnown := resolveTierRank(minTier, order, tierMap)
	if !minKnown {
		return ""
	}
	bestName := ""
	bestRank := 0
	for _, name := range sortedTierNames(tierMap) {
		rank, ok := resolveTierRank(name, order, tierMap)
		if !ok || rank < minRank {
			continue
		}
		if bestName == "" || rank < bestRank {
			bestName = tierMap[name].Name
			bestRank = rank
		}
	}
	return bestName
}

func ensureSentencePunctuation(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	switch trimmed[len(trimmed)-1] {
	case '.', '!', '?':
		return trimmed
	default:
		return trimmed + "."
	}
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
	if len(rc.Guards) == 0 {
		return nil
	}
	active, tierMap, _, _ := e.isRouterActiveForTools(rc)
	if !active {
		return nil
	}

	guards := append([]GuardSpec(nil), rc.Guards...)
	slices.SortStableFunc(guards, func(a, b GuardSpec) int {
		return cmp.Compare(a.Priority, b.Priority)
	})

	e.mu.Lock()
	curTier := e.activeTier
	curSource := e.activeSource
	e.mu.Unlock()
	if rc.Mode == ModeHint && curSource != "manual" {
		curTier = ""
	}

	for _, guard := range guards {
		if guard.invalid {
			continue
		}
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
		suggestedTier := suggestTierForGuard(guard, tierMap, rc.TierOrder)
		minLabel := guard.MinTier
		if suggestedTier != "" && !strings.EqualFold(suggestedTier, guard.MinTier) {
			minLabel = fmt.Sprintf("%s (Rang %s)", suggestedTier, guard.MinTier)
		}
		detail := strings.TrimSpace(guard.Message)
		if detail == "" {
			detail = fmt.Sprintf("Tool %q erfordert mindestens Tier %q (aktuell: %s).", tool.Name, minLabel, curLabel)
		}
		detailSentence := ensureSentencePunctuation(detail)

		var actionHint string
		switch {
		case suggestedTier == "":
			actionHint = fmt.Sprintf("Kein konfiguriertes Tier erfüllt die Anforderung %q (siehe /router status).", guard.MinTier)
		case rc.Mode == ModeHint:
			actionHint = fmt.Sprintf("Im Hint-Modus schaltet %s nicht automatisch um; nutze /router set %s zum manuellen Hochschalten.", ToolSwitchModelTier, suggestedTier)
		default:
			actionHint = fmt.Sprintf("Nutze %s(tier=%q, reason=\"...\") zum Hochschalten.", ToolSwitchModelTier, suggestedTier)
		}
		blockMsg := fmt.Sprintf("Fehler: Router-Guard blockiert Tool %q — %s %s",
			tool.Name, detailSentence, actionHint)

		if extensions.Asking(call.Context, e.hooks(), e.ui()) {
			box := extensions.NewBox()
			box.Label = fmt.Sprintf("Router Guard (%s)", singleLineSanitized(tool.Name))
			box.Note = core.SanitizeTerminalText(detail)
			box.Choices = []extensions.Choice{
				{
					Value:       "allow",
					Label:       "allow",
					Description: singleLineSanitized(fmt.Sprintf("Tool %s trotz Tier %s einmalig ausführen", tool.Name, curLabel)),
				},
				{
					Value:       "block",
					Label:       "block",
					Description: singleLineSanitized(fmt.Sprintf("Ausführung blockieren (erfordert %s)", minLabel)),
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
