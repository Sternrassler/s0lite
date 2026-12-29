package cascade

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
)

func ParseReviewMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ModeAssist:
		return ModeAssist, true
	case ModeEnforce:
		return ModeEnforce, true
	case ModeOff:
		return ModeOff, true
	default:
		return "", false
	}
}

func ParseRecordDir(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RecordDirHome:
		return RecordDirHome, true
	case RecordDirRepo:
		return RecordDirRepo, true
	default:
		return "", false
	}
}

func parseRawStringSlice(val any, field string) ([]string, error) {
	switch v := val.(type) {
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = strings.TrimSpace(item)
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(v))
		for idx, raw := range v {
			s, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d]: Zeichenkette erwartet (bekam %T)", field, idx, raw)
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s: Array erwartet (bekam %T)", field, val)
	}
}

func parseNonEmptyStringSlice(val any, field string) ([]string, error) {
	raw, err := parseRawStringSlice(val, field)
	if err != nil {
		return nil, err
	}
	for idx, item := range raw {
		if item == "" {
			return nil, fmt.Errorf("%s[%d]: darf nicht leer sein", field, idx)
		}
	}
	return raw, nil
}

func parseStringMap(val any, field string) (map[string]string, error) {
	switch v := val.(type) {
	case map[string]string:
		out := make(map[string]string, len(v))
		for k, item := range v {
			ck := strings.TrimSpace(k)
			cv := strings.TrimSpace(item)
			if ck == "" {
				return nil, fmt.Errorf("%s: Schlüssel darf nicht leer sein", field)
			}
			if cv == "" {
				return nil, fmt.Errorf("%s.%s: Wert darf nicht leer sein", field, ck)
			}
			out[ck] = cv
		}
		return out, nil
	case map[string]any:
		out := make(map[string]string, len(v))
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			ck := strings.TrimSpace(k)
			if ck == "" {
				return nil, fmt.Errorf("%s: Schlüssel darf nicht leer sein", field)
			}
			s, ok := v[k].(string)
			if !ok {
				return nil, fmt.Errorf("%s.%s: Zeichenkette erwartet (bekam %T)", field, ck, v[k])
			}
			cv := strings.TrimSpace(s)
			if cv == "" {
				return nil, fmt.Errorf("%s.%s: Wert darf nicht leer sein", field, ck)
			}
			out[ck] = cv
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s: Objekt erwartet (bekam %T)", field, val)
	}
}

func cloneModelTriggerConfig(entry ModelTriggerConfig) ModelTriggerConfig {
	cp := ModelTriggerConfig{
		Provider:  strings.TrimSpace(entry.Provider),
		Model:     strings.TrimSpace(entry.Model),
		Reasoning: strings.TrimSpace(entry.Reasoning),
	}
	if entry.Body != nil {
		cp.Body = llm.CloneAnyValue(entry.Body).(map[string]any)
	}
	return cp
}

func parseModelTriggerStringField(entryMap map[string]any, ck, field string) (string, error) {
	raw, exists := entryMap[field]
	if !exists || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("review.models.%s.%s: Zeichenkette erwartet (bekam %T)", ck, field, raw)
	}
	return strings.TrimSpace(s), nil
}

func parseModelTriggerEntry(ck string, rawEntry any) (ModelTriggerConfig, error) {
	if direct, ok := rawEntry.(ModelTriggerConfig); ok {
		return cloneModelTriggerConfig(direct), nil
	}
	entryMap, ok := rawEntry.(map[string]any)
	if !ok {
		return ModelTriggerConfig{}, fmt.Errorf("review.models.%s: Objekt erwartet (bekam %T)", ck, rawEntry)
	}
	var unknownModelKeys []string
	for fieldKey := range entryMap {
		if _, known := knownModelTriggerKeys[fieldKey]; !known {
			unknownModelKeys = append(unknownModelKeys, fieldKey)
		}
	}
	if len(unknownModelKeys) > 0 {
		slices.Sort(unknownModelKeys)
		return ModelTriggerConfig{}, fmt.Errorf("review.models.%s.%s: unbekannter Konfigurationsschlüssel", ck, unknownModelKeys[0])
	}
	var (
		spec ModelTriggerConfig
		err  error
	)
	if spec.Provider, err = parseModelTriggerStringField(entryMap, ck, "provider"); err != nil {
		return ModelTriggerConfig{}, err
	}
	if spec.Model, err = parseModelTriggerStringField(entryMap, ck, "model"); err != nil {
		return ModelTriggerConfig{}, err
	}
	if spec.Reasoning, err = parseModelTriggerStringField(entryMap, ck, "reasoning"); err != nil {
		return ModelTriggerConfig{}, err
	}
	if rawBody, exists := entryMap["body"]; exists && rawBody != nil {
		bodyMap, ok := rawBody.(map[string]any)
		if !ok {
			return ModelTriggerConfig{}, fmt.Errorf("review.models.%s.body: Objekt erwartet (bekam %T)", ck, rawBody)
		}
		spec.Body = llm.CloneAnyValue(bodyMap).(map[string]any)
	}
	return spec, nil
}

func parseModelsMap(val any) (map[string]ModelTriggerConfig, error) {
	switch m := val.(type) {
	case map[string]ModelTriggerConfig:
		out := make(map[string]ModelTriggerConfig, len(m))
		for k, entry := range m {
			ck := strings.TrimSpace(k)
			if ck == "" {
				return nil, errors.New("review.models: Schlüssel darf nicht leer sein")
			}
			out[ck] = cloneModelTriggerConfig(entry)
		}
		return out, nil
	case map[string]any:
		out := make(map[string]ModelTriggerConfig, len(m))
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			ck := strings.TrimSpace(k)
			if ck == "" {
				return nil, errors.New("review.models: Schlüssel darf nicht leer sein")
			}
			spec, err := parseModelTriggerEntry(ck, m[k])
			if err != nil {
				return nil, err
			}
			out[ck] = spec
		}
		return out, nil
	default:
		return nil, fmt.Errorf("review.models: Objekt erwartet (bekam %T)", val)
	}
}
