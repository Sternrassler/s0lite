package router

import (
	"strings"
	"sync"
	"unicode/utf8"
)

// TelemetrySnapshot enthält einen konsistenten Snapshot der datensparsamen
// Routing-Telemetriezähler der aktuellen Session (ohne Prompt-Texte oder PII).
type TelemetrySnapshot struct {
	Matched    uint64
	Unmatched  uint64
	MultiMatch uint64
}

// RoutingTelemetry erfasst datensparsam und thread-sicher die Anzahl gematchter,
// ungematchter und mehrdeutig gematchter Prompts einer Session.
type RoutingTelemetry struct {
	mu         sync.Mutex
	matched    uint64
	unmatched  uint64
	multiMatch uint64
}

// Record aktualisiert die Session-Zähler anhand der Anzahl passender Regeln.
func (t *RoutingTelemetry) Record(matchCount int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if matchCount <= 0 {
		t.unmatched++
		return
	}
	t.matched++
	if matchCount > 1 {
		t.multiMatch++
	}
}

// Snapshot liefert einen konsistenten, thread-sicheren Snapshot aller Zähler.
func (t *RoutingTelemetry) Snapshot() TelemetrySnapshot {
	if t == nil {
		return TelemetrySnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return TelemetrySnapshot{
		Matched:    t.matched,
		Unmatched:  t.unmatched,
		MultiMatch: t.multiMatch,
	}
}

// TelemetrySnapshot liefert einen konsistenten Snapshot der Routing-Telemetrie
// der aktuellen Session.
func (e *Extension) TelemetrySnapshot() TelemetrySnapshot {
	if e == nil {
		return TelemetrySnapshot{}
	}
	return e.routingTel.Snapshot()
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

// EvaluateRules wertet alle gültigen Regeln gegen prompt deterministisch mit derselben
// Match-Semantik wie ruleMatches aus und liefert den 0-basierten Index der ersten
// passenden Regel (-1 ohne Treffer) sowie die Gesamtanzahl aller passenden Regeln.
func EvaluateRules(rules []RuleSpec, prompt string) (firstIdx int, matchCount int) {
	firstIdx = -1
	for i := range rules {
		if !ruleMatches(rules[i], prompt) {
			continue
		}
		if firstIdx < 0 {
			firstIdx = i
		}
		matchCount++
	}
	return firstIdx, matchCount
}
