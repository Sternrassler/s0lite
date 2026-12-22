package router

import (
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestLoadCacheGuardConfigDefaultsAndExplicitZeroFalse(t *testing.T) {
	dir := t.TempDir()
	cfg, err := core.NewConfig(dir, dir)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}

	got := LoadCacheGuardConfig(cfg)
	if !got.Enabled || got.DowngradeMaxContextTokens != DefaultCacheGuardMaxTokens || !got.AllowOnColdCache {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	if err := cfg.Save(map[string]any{
		"router": map[string]any{
			"cache_guard": map[string]any{
				"enabled":                      false,
				"downgrade_max_context_tokens": 0,
				"allow_on_cold_cache":          false,
			},
		},
	}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	got = LoadCacheGuardConfig(cfg)
	if got.Enabled || got.DowngradeMaxContextTokens != 0 || got.AllowOnColdCache {
		t.Fatalf("explicit false/0 overwritten: %+v", got)
	}
}

func TestCacheTelemetryDecisionTableAndGenerationGuard(t *testing.T) {
	var tel CacheTelemetry
	cfg := DefaultCacheGuardConfig()

	// Unknown / cold cache allowed when allow_on_cold_cache=true.
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "mini", 1, false, false); !ok {
		t.Fatalf("expected cold/unknown cache switch allowed")
	}

	// Unknown / cold cache blocked when allow_on_cold_cache=false (and no /compact hint).
	noCold := cfg
	noCold.AllowOnColdCache = false
	if ok, reason := tel.CheckSwitch(noCold, "gemini", "pro", 2, "codex", "mini", 1, false, false); ok || strings.Contains(reason, "/compact") {
		t.Fatalf("expected cold cache blocked without /compact hint, got ok=%v reason=%q", ok, reason)
	}

	// Warm cache at 31999 allowed, at 32000 blocked (downgrade and same-rank).
	gen := tel.BeginCall()
	tel.Record(gen, "gemini", "pro", llm.Usage{PromptTokens: 31999, CachedTokens: 20000})
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "mini", 1, false, false); !ok {
		t.Fatalf("expected 31999 tokens allowed")
	}

	gen = tel.BeginCall()
	tel.Record(gen, "gemini", "pro", llm.Usage{PromptTokens: 32000, CachedTokens: 20000})
	if ok, reason := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "mini", 1, false, false); ok || !strings.Contains(reason, "/compact") {
		t.Fatalf("expected 32000 downgrade blocked with /compact hint, got ok=%v reason=%q", ok, reason)
	}
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "other", 2, false, false); ok {
		t.Fatalf("expected 32000 same-rank switch to other model blocked")
	}

	// Same provider/model, upgrade, guard upgrade, and manual override always allowed.
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "gemini", "pro", 1, false, false); !ok {
		t.Fatalf("expected same provider/model allowed")
	}
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "ultra", 3, false, false); !ok {
		t.Fatalf("expected upgrade allowed")
	}
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "mini", 1, true, false); !ok {
		t.Fatalf("expected guard upgrade allowed")
	}
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "mini", 1, false, true); !ok {
		t.Fatalf("expected manual override allowed")
	}

	// Explicit threshold 0 blocks every warm downgrade >= 0 (does not disable guard).
	zeroThresh := cfg
	zeroThresh.DowngradeMaxContextTokens = 0
	if ok, _ := tel.CheckSwitch(zeroThresh, "gemini", "pro", 2, "codex", "mini", 1, false, false); ok {
		t.Fatalf("expected explicit threshold 0 to block warm downgrade")
	}

	// Stale late call result after Invalidate (A->B->A without new call) is ignored.
	staleGen := tel.BeginCall()
	tel.Invalidate()
	tel.Record(staleGen, "gemini", "pro", llm.Usage{PromptTokens: 50000, CachedTokens: 40000})
	if ok, _ := tel.CheckSwitch(cfg, "gemini", "pro", 2, "codex", "mini", 1, false, false); !ok {
		t.Fatalf("expected stale call result after Invalidate to be ignored")
	}
}
