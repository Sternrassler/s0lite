package cascade

import "strings"

const (
	// VendorUnknown kennzeichnet einen nicht eindeutig bestimmbaren Anbieter (fail-loud).
	VendorUnknown = "unknown"

	// VendorOpenAI kennzeichnet den Anbieter OpenAI.
	VendorOpenAI = "openai"
	// VendorGoogle kennzeichnet den Anbieter Google.
	VendorGoogle = "google"
	// VendorAnthropic kennzeichnet den Anbieter Anthropic.
	VendorAnthropic = "anthropic"
	// VendorMoonshot kennzeichnet den Anbieter Moonshot / Kimi.
	VendorMoonshot = "moonshot"
	// VendorDeepSeek kennzeichnet den Anbieter DeepSeek.
	VendorDeepSeek = "deepseek"
)

// VendorResolution beschreibt das Ergebnis der 5-stufigen Vendor-Auflösung.
// Model behält stets die ungekürzte Original-Modell-ID für den API-Aufruf,
// während NormalizedModel die für das Matching präfix-normalisierte ID enthält.
type VendorResolution struct {
	Vendor          string `json:"vendor"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	NormalizedModel string `json:"normalized_model"`
	Stage           int    `json:"stage"`
	Source          string `json:"source"`
}

// isAggregator meldet, ob provider ein Multi-Vendor-Aggregator ist, bei dem
// Provider-Overrides und Provider-Defaults nicht greifen dürfen.
func isAggregator(provider string) bool {
	switch NormalizeProviderName(provider) {
	case "openrouter", "a0", "vercel", "custom":
		return true
	default:
		return false
	}
}

// NormalizeProviderName normalisiert einen Provider-Namen kleingeschrieben ohne Randleerzeichen.
func NormalizeProviderName(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

// NormalizeVendor normalisiert einen Vendor-Namen kleingeschrieben; leere Werte ergeben VendorUnknown.
func NormalizeVendor(vendor string) string {
	norm := strings.ToLower(strings.TrimSpace(vendor))
	if norm == "" {
		return VendorUnknown
	}
	return norm
}

// normalizeModelID entfernt führende Provider-/Namespace-Präfixe (z. B.
// "gemini-oauth/gemini-4-neon" -> "gemini-4-neon") sowie optionale ":variant"-Suffixe
// für die Vendor-Zuordnung, ohne die für API-Calls genutzte Modell-ID zu verändern.
func normalizeModelID(model string) string {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	if trimmed == "" {
		return ""
	}
	if slash := strings.LastIndexByte(trimmed, '/'); slash >= 0 {
		trimmed = strings.TrimSpace(trimmed[slash+1:])
	}
	if colon := strings.IndexByte(trimmed, ':'); colon >= 0 {
		trimmed = strings.TrimSpace(trimmed[:colon])
	}
	return trimmed
}

// builtinVendorForModel ordnet eine normalisierte Modell-ID den eingebauten Vendoren zu.
func builtinVendorForModel(normalizedModel string) (string, bool) {
	m := normalizeModelID(normalizedModel)
	if m == "" {
		return "", false
	}

	switch {
	case m == "claude" || strings.HasPrefix(m, "claude-"):
		return VendorAnthropic, true
	case m == "gpt" || strings.HasPrefix(m, "gpt-") ||
		m == "o1" || strings.HasPrefix(m, "o1-") ||
		m == "o3" || strings.HasPrefix(m, "o3-") ||
		m == "o4" || strings.HasPrefix(m, "o4-") ||
		m == "codex" || strings.HasPrefix(m, "codex-") ||
		strings.HasPrefix(m, "chatgpt-"):
		return VendorOpenAI, true
	case m == "gemini" || strings.HasPrefix(m, "gemini-"):
		return VendorGoogle, true
	case m == "kimi" || strings.HasPrefix(m, "kimi-") || strings.HasPrefix(m, "moonshot-"):
		return VendorMoonshot, true
	case m == "deepseek" || strings.HasPrefix(m, "deepseek-"):
		return VendorDeepSeek, true
	default:
		return "", false
	}
}

// builtinVendorForProvider liefert den eingebauten Standard-Vendor eines Providers.
func builtinVendorForProvider(provider string) (string, bool) {
	switch NormalizeProviderName(provider) {
	case "codex", "openai", "azure":
		return VendorOpenAI, true
	case "gemini", "google-ai-ultra":
		return VendorGoogle, true
	case "anthropic":
		return VendorAnthropic, true
	case "kimi", "moonshot":
		return VendorMoonshot, true
	case "deepseek":
		return VendorDeepSeek, true
	default:
		return "", false
	}
}

// ResolveVendor löst den effektiven Vendor strikt nach den 5 Prioritätsstufen auf:
//  1. Explizite Benutzer-Overrides: modelVendors[model] vor vendors[provider]
//     (bei Aggregatoren greift ausschließlich modelVendors[model]).
//  2. Aggregatoren (openrouter, a0, vercel, custom): ausschließlich aus der
//     normalisierten Modell-ID ableiten; unbekannt -> "unknown".
//  3. Eingebaute Modell-ID-Zuordnung (gewinnt vor Provider-Default).
//  4. Eingebaute Provider-Defaults.
//  5. Sonst "unknown".
func ResolveVendor(cfg Config, provider, model string) VendorResolution {
	rawProv := strings.TrimSpace(provider)
	normProv := NormalizeProviderName(rawProv)
	rawModel := strings.TrimSpace(model)
	normModel := normalizeModelID(rawModel)
	isAgg := isAggregator(normProv)

	res := VendorResolution{
		Vendor:          VendorUnknown,
		Provider:        normProv,
		Model:           rawModel,
		NormalizedModel: normModel,
	}

	// Stufe 1: Explizite Benutzer-Overrides (modelVendors[model] vor vendors[provider]).
	if v, ok := lookupModelVendorOverride(cfg.ModelVendors, rawModel, normModel); ok {
		res.Vendor = NormalizeVendor(v)
		res.Stage = 1
		res.Source = "modelVendors"
		return res
	}
	if !isAgg {
		if v, ok := lookupMapCaseFold(cfg.Vendors, rawProv, normProv); ok {
			res.Vendor = NormalizeVendor(v)
			res.Stage = 1
			res.Source = "vendors"
			return res
		}
	}

	// Stufe 2: Aggregatoren (ausschließlich über normalisierte Modell-ID, sonst "unknown").
	if isAgg {
		if v, ok := builtinVendorForModel(normModel); ok {
			res.Vendor = v
			res.Stage = 2
			res.Source = "aggregator_model_id"
			return res
		}
		res.Vendor = VendorUnknown
		res.Stage = 2
		res.Source = "aggregator_unknown"
		return res
	}

	// Stufe 3: Eingebaute Modell-ID-Zuordnung (gewinnt vor Provider-Defaults).
	if v, ok := builtinVendorForModel(normModel); ok {
		res.Vendor = v
		res.Stage = 3
		res.Source = "builtin_model_id"
		return res
	}

	// Stufe 4: Eingebaute Provider-Defaults.
	if v, ok := builtinVendorForProvider(normProv); ok {
		res.Vendor = v
		res.Stage = 4
		res.Source = "provider_default"
		return res
	}

	// Stufe 5: Unbekannt (fail-loud).
	res.Vendor = VendorUnknown
	res.Stage = 5
	res.Source = "unknown"
	return res
}

// ResolveVendor löst den effektiven Vendor anhand dieser Konfiguration auf.
func (c Config) ResolveVendor(provider, model string) VendorResolution {
	return ResolveVendor(c, provider, model)
}

// ResolveVendorName liefert direkt den aufgelösten Vendor-Namen (oder "unknown").
func ResolveVendorName(cfg Config, provider, model string) string {
	return ResolveVendor(cfg, provider, model).Vendor
}

func lookupModelVendorOverride(overrides map[string]string, rawModel, normModel string) (string, bool) {
	if len(overrides) == 0 {
		return "", false
	}
	if rawModel != "" {
		if v, ok := lookupMapCaseFold(overrides, rawModel, strings.ToLower(rawModel)); ok {
			return v, true
		}
	}
	if normModel != "" && !strings.EqualFold(normModel, rawModel) {
		if v, ok := lookupMapCaseFold(overrides, normModel, normModel); ok {
			return v, true
		}
	}
	return "", false
}

func lookupMapCaseFold(m map[string]string, exactKey, lowerKey string) (string, bool) {
	if len(m) == 0 {
		return "", false
	}
	if exactKey != "" {
		if v, ok := m[exactKey]; ok && strings.TrimSpace(v) != "" {
			return v, true
		}
	}
	if lowerKey != "" {
		if v, ok := m[lowerKey]; ok && strings.TrimSpace(v) != "" {
			return v, true
		}
	}
	for k, v := range m {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), exactKey) {
			return v, true
		}
	}
	return "", false
}
