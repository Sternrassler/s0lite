package cascade

import "testing"

func TestResolveVendorPriorityStage1UserOverrides(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Vendors = map[string]string{
		"openai":     "custom-provider-vendor",
		"openrouter": "wrong-agg-override",
		"a0":         "wrong-agg-override",
		"vercel":     "wrong-agg-override",
		"custom":     "wrong-agg-override",
	}
	cfg.ModelVendors = map[string]string{
		"gpt-5.4":             "azure-override",
		"openrouter/auto":     "openai",
		"my-org/custom-model": "meta",
		"claude-sonnet-5":     "custom-claude-vendor",
	}

	// modelVendors[model] gewinnt vor vendors[provider] und vor eingebauter Zuordnung.
	res := ResolveVendor(cfg, "openai", "gpt-5.4")
	if res.Vendor != "azure-override" || res.Stage != 1 || res.Source != "modelVendors" {
		t.Fatalf("Stage 1 modelVendors Vorrang unerwartet: %+v", res)
	}

	// modelVendors[model] greift auch nach Präfix-Normalisierung (ohne die API-Modell-ID zu kürzen).
	res = ResolveVendor(cfg, "anthropic", "anthropic/claude-sonnet-5")
	if res.Vendor != "custom-claude-vendor" || res.Stage != 1 || res.Model != "anthropic/claude-sonnet-5" || res.NormalizedModel != "claude-sonnet-5" {
		t.Fatalf("Stage 1 modelVendors mit normalisierter ID unerwartet: %+v", res)
	}

	// vendors[provider] greift bei Nicht-Aggregatoren ohne modelVendors-Treffer.
	res = ResolveVendor(cfg, "openai", "unbekanntes-modell")
	if res.Vendor != "custom-provider-vendor" || res.Stage != 1 || res.Source != "vendors" {
		t.Fatalf("Stage 1 vendors[provider] unerwartet: %+v", res)
	}

	// Bei Aggregatoren wird vendors[provider] ignoriert; nur modelVendors[model] greift in Stufe 1.
	for _, agg := range []string{"openrouter", "a0", "vercel", "custom"} {
		resOverride := ResolveVendor(cfg, agg, "openrouter/auto")
		if resOverride.Vendor != "openai" || resOverride.Stage != 1 || resOverride.Source != "modelVendors" {
			t.Fatalf("Aggregator %s mit modelVendors unerwartet: %+v", agg, resOverride)
		}

		resNoOverride := ResolveVendor(cfg, agg, "completely-unknown-id")
		if resNoOverride.Vendor != VendorUnknown || resNoOverride.Stage != 2 {
			t.Fatalf("Aggregator %s darf vendors[provider] nicht nutzen: %+v", agg, resNoOverride)
		}
	}
}

func TestResolveVendorStage2Aggregators(t *testing.T) {
	cfg := DefaultConfig()
	// Selbst wenn vendors[aggregator] gesetzt ist, greift es nicht.
	cfg.Vendors = map[string]string{
		"openrouter": "openai",
		"a0":         "anthropic",
		"vercel":     "google",
		"custom":     "deepseek",
	}

	cases := []struct {
		provider   string
		model      string
		wantVendor string
		wantNorm   string
	}{
		{"openrouter", "anthropic/claude-sonnet-5", VendorAnthropic, "claude-sonnet-5"},
		{"a0", "openai/gpt-5.4", VendorOpenAI, "gpt-5.4"},
		{"vercel", "google/gemini-2.5-pro", VendorGoogle, "gemini-2.5-pro"},
		{"custom", "deepseek/deepseek-r1", VendorDeepSeek, "deepseek-r1"},
		{"openrouter", "moonshotai/kimi-k2.5:free", VendorMoonshot, "kimi-k2.5"},
		{"openrouter", "unknown-vendor/mystery-model", VendorUnknown, "mystery-model"},
		{"a0", "mystery-model", VendorUnknown, "mystery-model"},
		{"vercel", "meta-llama/llama-3.3-70b", VendorUnknown, "llama-3.3-70b"},
		{"custom", "", VendorUnknown, ""},
	}

	for _, tc := range cases {
		res := ResolveVendor(cfg, tc.provider, tc.model)
		if res.Vendor != tc.wantVendor || res.Stage != 2 || res.NormalizedModel != tc.wantNorm || res.Model != tc.model {
			t.Fatalf("Aggregator (%s, %s): bekam %+v, erwartet vendor=%q norm=%q stage=2",
				tc.provider, tc.model, res, tc.wantVendor, tc.wantNorm)
		}
	}
}

func TestResolveVendorStage3BuiltinModelBeatsProviderDefault(t *testing.T) {
	cfg := DefaultConfig()

	// openai + claude-* muss anthropic ergeben (Stufe 3 gewinnt vor Stufe 4).
	res := ResolveVendor(cfg, "openai", "claude-sonnet-5")
	if res.Vendor != VendorAnthropic || res.Stage != 3 || res.Source != "builtin_model_id" {
		t.Fatalf("openai + claude-sonnet-5 unerwartet: %+v", res)
	}

	// codex + gemini-2.5-pro -> google (Stufe 3).
	res = ResolveVendor(cfg, "codex", "gemini-2.5-pro")
	if res.Vendor != VendorGoogle || res.Stage != 3 {
		t.Fatalf("codex + gemini-2.5-pro unerwartet: %+v", res)
	}

	// Präfix-Normalisierung: gemini-oauth/gemini-4-neon -> NormalizedModel="gemini-4-neon",
	// ungekürzte API-Modell-ID bleibt "gemini-oauth/gemini-4-neon".
	res = ResolveVendor(cfg, "gemini-oauth", "gemini-oauth/gemini-4-neon")
	if res.Vendor != VendorGoogle || res.Stage != 3 {
		t.Fatalf("gemini-oauth/gemini-4-neon unerwartet: %+v", res)
	}
	if res.NormalizedModel != "gemini-4-neon" {
		t.Fatalf("NormalizedModel=%q, erwartet gemini-4-neon", res.NormalizedModel)
	}
	if res.Model != "gemini-oauth/gemini-4-neon" {
		t.Fatalf("Model=%q darf für API-Call nicht gekürzt werden", res.Model)
	}

	// Weitere Modellfamilien in Stufe 3:
	modelCases := []struct {
		provider   string
		model      string
		wantVendor string
	}{
		{"azure", "o3", VendorOpenAI},
		{"azure", "o4-mini", VendorOpenAI},
		{"openai", "gpt-6-luna", VendorOpenAI},
		{"moonshot", "kimi-k2.5", VendorMoonshot},
		{"kimi", "moonshot-v1-128k", VendorMoonshot},
		{"openai", "deepseek-chat", VendorDeepSeek},
	}
	for _, tc := range modelCases {
		got := ResolveVendor(cfg, tc.provider, tc.model)
		if got.Vendor != tc.wantVendor || got.Stage != 3 {
			t.Fatalf("(%s, %s): bekam %+v, erwartet %q in Stage 3", tc.provider, tc.model, got, tc.wantVendor)
		}
	}
}

func TestResolveVendorStage4And5ProviderDefaultsAndUnknown(t *testing.T) {
	cfg := DefaultConfig()

	providerCases := []struct {
		provider   string
		wantVendor string
	}{
		{"codex", VendorOpenAI},
		{"openai", VendorOpenAI},
		{"azure", VendorOpenAI},
		{"gemini", VendorGoogle},
		{"google-ai-ultra", VendorGoogle},
		{"anthropic", VendorAnthropic},
		{"kimi", VendorMoonshot},
		{"moonshot", VendorMoonshot},
		{"deepseek", VendorDeepSeek},
	}

	for _, tc := range providerCases {
		res := ResolveVendor(cfg, tc.provider, "custom-private-deployment")
		if res.Vendor != tc.wantVendor || res.Stage != 4 || res.Source != "provider_default" {
			t.Fatalf("Provider-Default (%s): bekam %+v, erwartet %q in Stage 4", tc.provider, res, tc.wantVendor)
		}
	}

	// Stufe 5: Weder Modell-ID noch Provider-Default bekannt -> unknown.
	unknownRes := ResolveVendor(cfg, "local-vllm", "llama-3.3-70b-instruct")
	if unknownRes.Vendor != VendorUnknown || unknownRes.Stage != 5 || unknownRes.Source != "unknown" {
		t.Fatalf("Stage 5 unerwartet: %+v", unknownRes)
	}
	if got := ResolveVendorName(cfg, "", ""); got != VendorUnknown {
		t.Fatalf("leerer Provider/Modell muss %q liefern, bekam %q", VendorUnknown, got)
	}
}
