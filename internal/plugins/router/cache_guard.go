package router

import (
	"fmt"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// DefaultCacheGuardEnabled aktiviert den Prompt-Cache-Guard im Router standardmäßig.
	DefaultCacheGuardEnabled = true
	// DefaultCacheGuardMaxTokens ist die exklusive Kontext-Schwelle für warme Downgrades/gleichrangige Wechsel.
	DefaultCacheGuardMaxTokens = 32000
	// DefaultCacheGuardAllowCold erlaubt Wechsel bei kaltem oder unbekanntem Cache-Zustand.
	DefaultCacheGuardAllowCold = true
)

// CacheGuardConfig enthält die aufgelöste router.cache_guard-Konfiguration.
type CacheGuardConfig struct {
	Enabled                   bool
	DowngradeMaxContextTokens int
	AllowOnColdCache          bool
}

// DefaultCacheGuardConfig liefert die sofort aktiven Standardwerte.
func DefaultCacheGuardConfig() CacheGuardConfig {
	return CacheGuardConfig{
		Enabled:                   DefaultCacheGuardEnabled,
		DowngradeMaxContextTokens: DefaultCacheGuardMaxTokens,
		AllowOnColdCache:          DefaultCacheGuardAllowCold,
	}
}

// LoadCacheGuardConfig liest router.cache_guard.* über cfg.Get gemäß Defaulting-Vertrag:
// fehlende Schlüssel nutzen Defaults; explizites false oder 0 bleibt unverändert erhalten.
func LoadCacheGuardConfig(cfg *core.Config) CacheGuardConfig {
	out := DefaultCacheGuardConfig()
	if cfg == nil {
		return out
	}
	if raw, ok := cfg.Get("router", "cache_guard", "enabled"); ok {
		if b, ok := raw.(bool); ok {
			out.Enabled = b
		}
	}
	if raw, ok := cfg.Get("router", "cache_guard", "downgrade_max_context_tokens"); ok {
		switch n := raw.(type) {
		case int:
			out.DowngradeMaxContextTokens = max(0, n)
		case int64:
			out.DowngradeMaxContextTokens = max(0, int(n))
		case float64:
			out.DowngradeMaxContextTokens = max(0, int(n))
		}
	}
	if raw, ok := cfg.Get("router", "cache_guard", "allow_on_cold_cache"); ok {
		if b, ok := raw.(bool); ok {
			out.AllowOnColdCache = b
		}
	}
	return out
}

// CacheTelemetry verfolgt den letzten gültigen Prompt-Cache-Zustand mit Generation-Schutz
// gegen verspätete Call-Antworten nach Resets oder A->B->A-Modellwechseln.
type CacheTelemetry struct {
	mu           sync.Mutex
	gen          uint64
	hasTelemetry bool
	cacheWarm    bool
	promptTokens int
	provider     string
	model        string
}

// BeginCall liefert die aktuelle Generation für einen startenden LLM-Dispatch.
func (t *CacheTelemetry) BeginCall() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gen
}

// Record speichert die Usage-Telemetrie nur, wenn gen noch aktuell ist.
func (t *CacheTelemetry) Record(gen uint64, provider, model string, usage llm.Usage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if gen != t.gen {
		return
	}
	promptTokens := usage.PromptTokens
	if promptTokens == 0 && usage.TotalTokens > usage.CompletionTokens {
		promptTokens = usage.TotalTokens - usage.CompletionTokens
	}
	t.hasTelemetry = true
	t.cacheWarm = usage.CachedTokens > 0 || usage.CacheWriteTokens > 0 || usage.CacheWriteLongTokens > 0
	t.promptTokens = promptTokens
	t.provider = provider
	t.model = model
}

// Invalidate erhöht die Generation und verwirft die gespeicherte Cache-Telemetrie sofort.
func (t *CacheTelemetry) Invalidate() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gen++
	t.hasTelemetry = false
	t.cacheWarm = false
	t.promptTokens = 0
	t.provider = ""
	t.model = ""
}

// CheckSwitch prüft gemäß Entscheidungstabelle, ob ein Modellwechsel zulässig ist.
func (t *CacheTelemetry) CheckSwitch(
	cfg CacheGuardConfig,
	curProv, curModel string,
	curRank int,
	targetProv, targetModel string,
	targetRank int,
	isGuardUpgrade bool,
	isManual bool,
) (allowed bool, reason string) {
	if !cfg.Enabled || isManual {
		return true, ""
	}
	if strings.EqualFold(curProv, targetProv) && strings.EqualFold(curModel, targetModel) {
		return true, ""
	}
	if isGuardUpgrade || targetRank > curRank {
		return true, ""
	}

	t.mu.Lock()
	hasTel := t.hasTelemetry && strings.EqualFold(t.provider, curProv) && strings.EqualFold(t.model, curModel)
	warm := t.cacheWarm
	tokens := t.promptTokens
	t.mu.Unlock()

	if !hasTel || !warm {
		if cfg.AllowOnColdCache {
			return true, ""
		}
		return false, "cache_guard blocked model switch (cold/unknown cache and allow_on_cold_cache=false); use /router set <tier> to override"
	}

	if tokens < cfg.DowngradeMaxContextTokens {
		return true, ""
	}

	if cfg.AllowOnColdCache {
		return false, fmt.Sprintf(
			"cache_guard blocked model switch to preserve warm prompt cache (%d >= %d tokens); use /compact first or /router set <tier> to override",
			tokens, cfg.DowngradeMaxContextTokens,
		)
	}
	return false, fmt.Sprintf(
		"cache_guard blocked model switch to preserve warm prompt cache (%d >= %d tokens); use /router set <tier> to override",
		tokens, cfg.DowngradeMaxContextTokens,
	)
}
