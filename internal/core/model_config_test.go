package core

import (
	"path/filepath"
	"slices"
	"testing"
)

func newTestModelConfig(t *testing.T, initial map[string]any) *Config {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	cfg, err := NewConfigWithHooks(base, filepath.Join(base, "local"), NewHookRegistry())
	if err != nil {
		t.Fatalf("NewConfigWithHooks: %v", err)
	}
	if initial != nil {
		if err := cfg.Save(initial, false); err != nil {
			t.Fatalf("cfg.Save: %v", err)
		}
	}
	return cfg
}

func TestActiveProviderAndModelAndResolveProviderKey(t *testing.T) {
	if p, m := ActiveProviderAndModel(nil); p != "" || m != "" {
		t.Fatalf("ActiveProviderAndModel(nil) = (%q, %q), erwartet leer", p, m)
	}

	cfg := newTestModelConfig(t, map[string]any{
		"provider": "CustomGW",
		"model":    map[string]any{"name": "claude-3"},
		"providers": map[string]any{
			"CustomGW": map[string]any{"url": "https://example.invalid/v1"},
			"openai":   map[string]any{"model": "gpt-4o"},
		},
	})

	prov, mod := ActiveProviderAndModel(cfg)
	if prov != "CustomGW" || mod != "claude-3" {
		t.Fatalf("ActiveProviderAndModel = (%q, %q), erwartet (CustomGW, claude-3)", prov, mod)
	}

	// Fallback auf providers.<name>.model, wenn top-level model fehlt.
	cfgFallback := newTestModelConfig(t, map[string]any{
		"provider": "openai",
		"providers": map[string]any{
			"openai": map[string]any{"model": "gpt-4o"},
		},
	})
	prov, mod = ActiveProviderAndModel(cfgFallback)
	if prov != "openai" || mod != "gpt-4o" {
		t.Fatalf("ActiveProviderAndModel fallback = (%q, %q), erwartet (openai, gpt-4o)", prov, mod)
	}

	if k, ok := ResolveProviderKey(nil, "openai"); ok || k != "" {
		t.Fatalf("ResolveProviderKey(nil) = (%q, %v)", k, ok)
	}
	if k, ok := ResolveProviderKey(cfg, "   "); ok || k != "" {
		t.Fatalf("ResolveProviderKey(blank) = (%q, %v)", k, ok)
	}
	if k, ok := ResolveProviderKey(cfg, "customgw"); !ok || k != "CustomGW" {
		t.Fatalf("ResolveProviderKey(customgw) = (%q, %v), erwartet (CustomGW, true)", k, ok)
	}
	if k, ok := ResolveProviderKey(cfg, " OpenAI "); !ok || k != "openai" {
		t.Fatalf("ResolveProviderKey( OpenAI ) = (%q, %v), erwartet (openai, true)", k, ok)
	}
	if k, ok := ResolveProviderKey(cfg, "missing"); ok || k != "" {
		t.Fatalf("ResolveProviderKey(missing) = (%q, %v), erwartet (\"\", false)", k, ok)
	}
}

func TestSplitSlashPathAndReasoningHelpers(t *testing.T) {
	parts, err := SplitSlashPath("/reasoning/effort/")
	if err != nil || !slices.Equal(parts, []string{"reasoning", "effort"}) {
		t.Fatalf("SplitSlashPath = (%v, %v)", parts, err)
	}
	for _, bad := range []string{"", "   ", "/", "a//b"} {
		if _, err := SplitSlashPath(bad); err == nil {
			t.Fatalf("SplitSlashPath(%q) hätte fehlschlagen müssen", bad)
		}
	}

	defPath, err := ReasoningFieldPath("")
	if err != nil || !slices.Equal(defPath, []string{DefaultReasoningField}) {
		t.Fatalf("ReasoningFieldPath(\"\") = (%v, %v)", defPath, err)
	}
	customPath, err := ReasoningFieldPath("reasoning/effort")
	if err != nil || !slices.Equal(customPath, []string{"reasoning", "effort"}) {
		t.Fatalf("ReasoningFieldPath(reasoning/effort) = (%v, %v)", customPath, err)
	}

	cfg := newTestModelConfig(t, map[string]any{
		"providers": map[string]any{
			"openrouter": map[string]any{
				"reasoning": map[string]any{"field": "reasoning/effort"},
				"models": map[string]any{
					"m-high": map[string]any{
						"body": map[string]any{
							"reasoning": map[string]any{"effort": "high"},
						},
					},
					"m-def": map[string]any{
						"body": map[string]any{
							"reasoning": map[string]any{"effort": "default"},
						},
					},
				},
			},
			"openai": map[string]any{
				"models": map[string]any{
					"o3": map[string]any{
						"body": map[string]any{
							"reasoning_effort": "medium",
						},
					},
				},
			},
		},
	})

	if got := CurrentReasoningLevel(cfg, "openrouter", "m-high", []string{"reasoning", "effort"}); got != "high" {
		t.Fatalf("CurrentReasoningLevel = %q, erwartet high", got)
	}
	if got := CurrentReasoningLevel(cfg, "openrouter", "missing", []string{"reasoning", "effort"}); got != "default" {
		t.Fatalf("CurrentReasoningLevel(missing) = %q, erwartet default", got)
	}
	if got := ModelReasoningLevel(cfg, "openrouter", "m-high"); got != "high" {
		t.Fatalf("ModelReasoningLevel(m-high) = %q, erwartet high", got)
	}
	if got := ModelReasoningLevel(cfg, "openrouter", "m-def"); got != "" {
		t.Fatalf("ModelReasoningLevel(m-def) = %q, erwartet \"\"", got)
	}
	if got := ModelReasoningLevel(cfg, "openai", "o3"); got != "medium" {
		t.Fatalf("ModelReasoningLevel(openai/o3) = %q, erwartet medium", got)
	}
	if got := ModelReasoningLevel(nil, "openai", "o3"); got != "" {
		t.Fatalf("ModelReasoningLevel(nil) = %q, erwartet \"\"", got)
	}

	if got := FormatModelWithReasoning("o3", "high"); got != "o3-high" {
		t.Fatalf("FormatModelWithReasoning = %q, erwartet o3-high", got)
	}
	if got := FormatModelWithReasoning("o3", "default"); got != "o3" {
		t.Fatalf("FormatModelWithReasoning(default) = %q, erwartet o3", got)
	}
	if got := FormatModelWithReasoning("", "high"); got != "" {
		t.Fatalf("FormatModelWithReasoning(empty model) = %q, erwartet \"\"", got)
	}
}

func TestBuildNestedPatchAndCleanParams(t *testing.T) {
	if got := BuildNestedPatch(nil, 1); got != nil {
		t.Fatalf("BuildNestedPatch(nil) = %#v, erwartet nil", got)
	}
	patch := BuildNestedPatch([]string{"a", "b", "c"}, "val")
	bMap := patch["a"].(map[string]any)
	cMap := bMap["b"].(map[string]any)
	if cMap["c"] != "val" {
		t.Fatalf("BuildNestedPatch unerwartet: %#v", patch)
	}

	orig := map[string]any{
		"keep":     1,
		"nilVal":   nil,
		"emptyObj": map[string]any{},
		"nestedNil": map[string]any{
			"inner": nil,
			"deep":  map[string]any{},
		},
		"nested": map[string]any{
			"ok":   "yes",
			"drop": nil,
		},
		"list": []any{1, "two"},
	}
	cleaned := CleanParams(orig)
	if cleaned["keep"] != 1 {
		t.Fatalf("keep fehlt: %#v", cleaned)
	}
	for _, removed := range []string{"nilVal", "emptyObj", "nestedNil"} {
		if _, exists := cleaned[removed]; exists {
			t.Fatalf("%q hätte entfernt werden müssen: %#v", removed, cleaned)
		}
	}
	nested := cleaned["nested"].(map[string]any)
	if nested["ok"] != "yes" {
		t.Fatalf("nested.ok fehlt: %#v", nested)
	}
	if _, exists := nested["drop"]; exists {
		t.Fatalf("nested.drop hätte entfernt werden müssen: %#v", nested)
	}
	// CleanParams liefert eine Kopie (Mutation der Rückgabe verändert orig nicht).
	nested["ok"] = "mutated"
	if orig["nested"].(map[string]any)["ok"] != "yes" {
		t.Fatal("CleanParams hat Original-Map mutiert")
	}
	if empty := CleanParams(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("CleanParams(nil) = %#v, erwartet leere non-nil Map", empty)
	}
}
