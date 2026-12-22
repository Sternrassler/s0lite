package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
)

func ValidateGlob(pattern string) error {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return errors.New("leeres Glob-Muster")
	}
	if strings.ContainsRune(trimmed, 0) {
		return errors.New("NUL-Byte im Glob-Muster unzulässig")
	}
	cleaned := strings.ReplaceAll(filepath.ToSlash(trimmed), "**", "*")
	if _, err := path.Match(cleaned, "a"); err != nil {
		return err
	}
	for _, seg := range strings.Split(filepath.ToSlash(trimmed), "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, "a"); err != nil {
			return err
		}
	}
	return nil
}

// MatchGlob prüft, ob target auf das Glob-Muster pattern (inkl. "**"-Segmenten) passt.
func MatchGlob(pattern, target string) bool {
	pat := normalizeSlashPath(pattern)
	tgt := normalizeRepoPath(target)
	if pat == "" || tgt == "" {
		return false
	}
	if !strings.Contains(pat, "**") {
		ok, err := path.Match(pat, tgt)
		return err == nil && ok
	}
	patSegs := strings.Split(pat, "/")
	tgtSegs := strings.Split(tgt, "/")
	return matchGlobSegments(patSegs, tgtSegs)
}

// MatchAnyGlob meldet, ob target mindestens auf ein Muster in patterns passt.
func MatchAnyGlob(patterns []string, target string) bool {
	for _, pat := range patterns {
		if MatchGlob(pat, target) {
			return true
		}
	}
	return false
}

func matchGlobSegments(patSegs, tgtSegs []string) bool {
	if len(patSegs) == 0 {
		return len(tgtSegs) == 0
	}
	if patSegs[0] == "**" {
		for len(patSegs) > 1 && patSegs[1] == "**" {
			patSegs = patSegs[1:]
		}
		if len(patSegs) == 1 {
			return true
		}
		for i := 0; i <= len(tgtSegs); i++ {
			if matchGlobSegments(patSegs[1:], tgtSegs[i:]) {
				return true
			}
		}
		return false
	}
	if len(tgtSegs) == 0 {
		return false
	}
	ok, err := path.Match(patSegs[0], tgtSegs[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobSegments(patSegs[1:], tgtSegs[1:])
}

func normalizeSlashPath(p string) string {
	s := strings.TrimSpace(filepath.ToSlash(p))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.Trim(s, "/")
	if s == "." {
		return ""
	}
	return s
}

// normalizeRepoPath normalisiert echte Git- und Dateisystempfade verlustfrei,
// ohne führende oder nachgestellte Leerzeichen in Dateinamen zu entfernen.
func normalizeRepoPath(p string) string {
	s := filepath.ToSlash(p)
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.Trim(s, "/")
	if s == "." {
		return ""
	}
	return s
}

func parseReviewMode(raw string) (string, bool) {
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

func parseRecordDir(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RecordDirHome:
		return RecordDirHome, true
	case RecordDirRepo:
		return RecordDirRepo, true
	default:
		return "", false
	}
}

func parseIntValue(val any) (int, bool) {
	switch v := val.(type) {
	case int:
		return v, true
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		if v < math.MinInt || v > math.MaxInt {
			return 0, false
		}
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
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

func parseModelsMap(val any) (map[string]ModelTriggerConfig, error) {
	switch m := val.(type) {
	case map[string]ModelTriggerConfig:
		out := make(map[string]ModelTriggerConfig, len(m))
		for k, entry := range m {
			ck := strings.TrimSpace(k)
			if ck == "" {
				return nil, errors.New("review.models: Schlüssel darf nicht leer sein")
			}
			cp := ModelTriggerConfig{
				Provider:  strings.TrimSpace(entry.Provider),
				Model:     strings.TrimSpace(entry.Model),
				Reasoning: strings.TrimSpace(entry.Reasoning),
			}
			if entry.Body != nil {
				cp.Body = llm.CloneAnyValue(entry.Body).(map[string]any)
			}
			out[ck] = cp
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
			rawEntry := m[k]
			if direct, ok := rawEntry.(ModelTriggerConfig); ok {
				cp := ModelTriggerConfig{
					Provider:  strings.TrimSpace(direct.Provider),
					Model:     strings.TrimSpace(direct.Model),
					Reasoning: strings.TrimSpace(direct.Reasoning),
				}
				if direct.Body != nil {
					cp.Body = llm.CloneAnyValue(direct.Body).(map[string]any)
				}
				out[ck] = cp
				continue
			}
			entryMap, ok := rawEntry.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("review.models.%s: Objekt erwartet (bekam %T)", ck, rawEntry)
			}
			var unknownModelKeys []string
			for fieldKey := range entryMap {
				if _, known := knownModelTriggerKeys[fieldKey]; !known {
					unknownModelKeys = append(unknownModelKeys, fieldKey)
				}
			}
			if len(unknownModelKeys) > 0 {
				slices.Sort(unknownModelKeys)
				return nil, fmt.Errorf("review.models.%s.%s: unbekannter Konfigurationsschlüssel", ck, unknownModelKeys[0])
			}
			var spec ModelTriggerConfig
			if rawProv, exists := entryMap["provider"]; exists && rawProv != nil {
				s, ok := rawProv.(string)
				if !ok {
					return nil, fmt.Errorf("review.models.%s.provider: Zeichenkette erwartet (bekam %T)", ck, rawProv)
				}
				spec.Provider = strings.TrimSpace(s)
			}
			if rawModel, exists := entryMap["model"]; exists && rawModel != nil {
				s, ok := rawModel.(string)
				if !ok {
					return nil, fmt.Errorf("review.models.%s.model: Zeichenkette erwartet (bekam %T)", ck, rawModel)
				}
				spec.Model = strings.TrimSpace(s)
			}
			if rawReasoning, exists := entryMap["reasoning"]; exists && rawReasoning != nil {
				s, ok := rawReasoning.(string)
				if !ok {
					return nil, fmt.Errorf("review.models.%s.reasoning: Zeichenkette erwartet (bekam %T)", ck, rawReasoning)
				}
				spec.Reasoning = strings.TrimSpace(s)
			}
			if rawBody, exists := entryMap["body"]; exists && rawBody != nil {
				bodyMap, ok := rawBody.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("review.models.%s.body: Objekt erwartet (bekam %T)", ck, rawBody)
				}
				spec.Body = llm.CloneAnyValue(bodyMap).(map[string]any)
			}
			out[ck] = spec
		}
		return out, nil
	default:
		return nil, fmt.Errorf("review.models: Objekt erwartet (bekam %T)", val)
	}
}
