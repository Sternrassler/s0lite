package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// DefaultReasoningField ist der Standard-Feldpfad im Modell-Body für Reasoning-Stufen.
const DefaultReasoningField = "reasoning_effort"

// ActiveProviderAndModel liest den aktuell konfigurierten Provider-Namen und das Modell aus cfg.
func ActiveProviderAndModel(cfg *Config) (string, string) {
	if cfg == nil {
		return "", ""
	}
	var provName, modelID string
	if v, ok := cfg.Get("provider"); ok {
		if s, ok := v.(string); ok {
			provName = strings.TrimSpace(s)
		}
	}
	if v, ok := cfg.Get("model"); ok {
		switch val := v.(type) {
		case string:
			modelID = strings.TrimSpace(val)
		case map[string]any:
			if name, ok := val["name"].(string); ok {
				modelID = strings.TrimSpace(name)
			}
		}
	}
	if modelID == "" && provName != "" {
		if v, ok := cfg.Get("providers", provName, "model"); ok {
			if s, ok := v.(string); ok {
				modelID = strings.TrimSpace(s)
			}
		}
	}
	return provName, modelID
}

// ResolveProviderKey löst input exakt oder case-insensitiv gegen cfg.Providers() auf.
func ResolveProviderKey(cfg *Config, input string) (string, bool) {
	if cfg == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", false
	}
	if _, ok := cfg.Provider(trimmed); ok {
		return trimmed, true
	}
	providers := cfg.Providers()
	if len(providers) == 0 {
		return "", false
	}
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if strings.EqualFold(name, trimmed) {
			if _, ok := cfg.Provider(name); ok {
				return name, true
			}
			return "", false
		}
	}
	return "", false
}

// SplitSlashPath zerlegt einen slash-getrennten Parameter-Pfad in validierte Segmente.
func SplitSlashPath(path string) ([]string, error) {
	trimmed := strings.Trim(strings.TrimSpace(path), "/")
	if trimmed == "" {
		return nil, errors.New("Parameter-Pfad darf nicht leer sein")
	}
	rawParts := strings.Split(trimmed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		s := strings.TrimSpace(seg)
		if s == "" {
			return nil, fmt.Errorf("ungültiger Parameter-Pfad %q", path)
		}
		parts = append(parts, s)
	}
	return parts, nil
}

// ReasoningFieldPath zerlegt field (Fallback DefaultReasoningField) in einen verschachtelten Schlüsselpfad.
func ReasoningFieldPath(field string) ([]string, error) {
	trimmed := strings.TrimSpace(field)
	if trimmed == "" {
		trimmed = DefaultReasoningField
	}
	return SplitSlashPath(trimmed)
}

// CurrentReasoningLevel liest die konfigurierte Reasoning-Stufe für provName/modelID aus cfg.
func CurrentReasoningLevel(cfg *Config, provName, modelID string, fieldPath []string) string {
	if cfg == nil || provName == "" || modelID == "" {
		return "default"
	}
	fullPath := make([]string, 0, 5+len(fieldPath))
	fullPath = append(fullPath, "providers", provName, "models", modelID, "body")
	fullPath = append(fullPath, fieldPath...)
	val, ok := cfg.Get(fullPath...)
	if !ok || val == nil {
		return "default"
	}
	if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return fmt.Sprint(val)
}

// ModelReasoningLevel liest die konfigurierte Reasoning-/Effort-Stufe für
// provName/modelID aus cfg und gibt "" zurück, wenn nichts oder "default" gesetzt ist.
func ModelReasoningLevel(cfg *Config, provName, modelID string) string {
	if cfg == nil || strings.TrimSpace(provName) == "" || strings.TrimSpace(modelID) == "" {
		return ""
	}
	var field string
	if v, ok := cfg.Get("providers", provName, "reasoning", "field"); ok {
		if s, ok := v.(string); ok {
			field = s
		}
	}
	fieldPath, err := ReasoningFieldPath(field)
	if err != nil {
		fieldPath = []string{DefaultReasoningField}
	}
	lvl := CurrentReasoningLevel(cfg, provName, modelID, fieldPath)
	if strings.EqualFold(lvl, "default") {
		return ""
	}
	return lvl
}

// FormatModelWithReasoning hängt die konfigurierte Reasoning-/Effort-Stufe
// mit Bindestrich an den Modellnamen an, sofern sie gesetzt und nicht "default" ist.
func FormatModelWithReasoning(model, reasoning string) string {
	m := strings.TrimSpace(model)
	r := strings.TrimSpace(reasoning)
	if m == "" || r == "" || strings.EqualFold(r, "default") {
		return m
	}
	return m + "-" + r
}

// BuildNestedPatch erzeugt eine verschachtelte Map für path mit dem Blattwert val.
func BuildNestedPatch(path []string, val any) map[string]any {
	if len(path) == 0 {
		return nil
	}
	cur := map[string]any{path[len(path)-1]: val}
	for i := len(path) - 2; i >= 0; i-- {
		cur = map[string]any{path[i]: cur}
	}
	return cur
}

func cleanParamsMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if v == nil {
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			cleaned := cleanParamsMap(sub)
			if len(cleaned) == 0 {
				continue
			}
			out[k] = cleaned
			continue
		}
		out[k] = cloneValue(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// CleanParams entfernt rekursiv alle nil/null-Werte sowie leere Objekte ({})
// aus einer Parameter-Map und gibt eine bereinigte Kopie zurück.
func CleanParams(m map[string]any) map[string]any {
	cleaned := cleanParamsMap(m)
	if cleaned == nil {
		return map[string]any{}
	}
	return cleaned
}
