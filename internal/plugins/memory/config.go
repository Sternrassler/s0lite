package memory

import (
	"encoding/json"
	"strings"
)

const (
	WritePolicyConfirm = "confirm"
	WritePolicyAuto    = "auto"

	DefaultTimeoutSeconds     = 5
	DefaultPreloadQuery       = "architecture decisions conventions"
	DefaultPreloadLimit       = 5
	DefaultPreloadTokenBudget = 800
)

// PreloadConfig steuert den optionalen Session-Start-Preload.
type PreloadConfig struct {
	Enabled     bool   `json:"enabled"`
	Query       string `json:"query"`
	Limit       int    `json:"limit"`
	TokenBudget int    `json:"token_budget"`
}

// Config beschreibt den memory-Abschnitt aus config.json.
type Config struct {
	Enabled                 bool          `json:"enabled"`
	Server                  string        `json:"server"`
	TimeoutSeconds          int           `json:"timeout_seconds"`
	WritePolicy             string        `json:"write_policy"`
	Preload                 PreloadConfig `json:"preload"`
	PreCompactionHint       bool          `json:"pre_compaction_hint"`
	SessionSummary          bool          `json:"session_summary"`
	ConsolidateReminderDays int           `json:"consolidate_reminder_days"`
}

// DefaultConfig liefert die sicheren Opt-in-Standardwerte.
func DefaultConfig() Config {
	return Config{
		Enabled:        false,
		TimeoutSeconds: DefaultTimeoutSeconds,
		WritePolicy:    WritePolicyConfirm,
		Preload: PreloadConfig{
			Enabled:     false,
			Query:       "",
			Limit:       DefaultPreloadLimit,
			TokenBudget: DefaultPreloadTokenBudget,
		},
		PreCompactionHint:       false,
		SessionSummary:          false,
		ConsolidateReminderDays: 0,
	}
}

// ResolveWritePolicy wertet memory.write_policy vor dem Config-Merge aus:
// Nur ein explizites "auto" in der globalen Config aktiviert auto; eine
// projektlokale Config darf niemals auf "auto" hochstufen, kann aber auf
// "confirm" verschärfen.
func ResolveWritePolicy(globalPolicy, repoPolicy string) string {
	g := strings.ToLower(strings.TrimSpace(globalPolicy))
	r := strings.ToLower(strings.TrimSpace(repoPolicy))
	if g == WritePolicyAuto && r != WritePolicyConfirm {
		return WritePolicyAuto
	}
	return WritePolicyConfirm
}

// ExtractWritePolicyFromJSON liest memory.write_policy aus einem rohen config.json-Blob.
func ExtractWritePolicyFromJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var doc struct {
		Memory struct {
			WritePolicy string `json:"write_policy"`
		} `json:"memory"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return strings.TrimSpace(doc.Memory.WritePolicy)
}
