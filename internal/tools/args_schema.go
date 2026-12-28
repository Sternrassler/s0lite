package tools

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

// Prop beschreibt eine einzelne JSON-Schema-Eigenschaft eines Tool-Objektparameters.
type Prop struct {
	Type        string
	Description string
	Enum        []string
	ItemsType   string
	Minimum     *int
	Maximum     *int
}

func StringProp(desc string) Prop { return Prop{Type: "string", Description: desc} }
func BoolProp(desc string) Prop   { return Prop{Type: "boolean", Description: desc} }
func IntProp(desc string) Prop    { return Prop{Type: "integer", Description: desc} }
func ObjectProp(desc string) Prop { return Prop{Type: "object", Description: desc} }
func StringArrayProp(desc string) Prop {
	return Prop{Type: "array", ItemsType: "string", Description: desc}
}

func EnumProp(desc string, values ...string) Prop {
	return Prop{Type: "string", Description: desc, Enum: slices.Clone(values)}
}

func IntMinProp(desc string, minV int) Prop {
	return Prop{Type: "integer", Description: desc, Minimum: &minV}
}

func IntRangeProp(desc string, minV, maxV int) Prop {
	return Prop{Type: "integer", Description: desc, Minimum: &minV, Maximum: &maxV}
}

func (p Prop) toMap() map[string]any {
	m := map[string]any{"type": p.Type}
	if p.Description != "" {
		m["description"] = p.Description
	}
	if len(p.Enum) > 0 {
		m["enum"] = slices.Clone(p.Enum)
	}
	if p.ItemsType != "" {
		m["items"] = map[string]any{"type": p.ItemsType}
	}
	if p.Minimum != nil {
		m["minimum"] = *p.Minimum
	}
	if p.Maximum != nil {
		m["maximum"] = *p.Maximum
	}
	return m
}

// ObjectSchema erzeugt ein JSON-Schema-Objekt für Tool.Parameters aus typisierten Properties.
func ObjectSchema(props map[string]Prop, required ...string) map[string]any {
	propMap := make(map[string]any, len(props))
	for k, p := range props {
		propMap[k] = p.toMap()
	}
	schema := map[string]any{
		"type":       "object",
		"properties": propMap,
	}
	if len(required) > 0 {
		schema["required"] = slices.Clone(required)
	}
	return schema
}

// StringArg liest einen getrimmten String-Parameter aus args (oder "" falls fehlend/kein String).
func StringArg(args map[string]any, key string) string {
	if len(args) == 0 {
		return ""
	}
	s, ok := args[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

// BoolArg liest einen booleschen Parameter aus args (oder false falls fehlend/kein bool).
func BoolArg(args map[string]any, key string) bool {
	if len(args) == 0 {
		return false
	}
	b, _ := args[key].(bool)
	return b
}

// IntArg liest einen ganzzahligen Parameter aus args und prüft auf gültige Ganzzahlen.
func IntArg(args map[string]any, key string) (int, error) {
	if len(args) == 0 {
		return 0, nil
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return 0, nil
	}
	switch v := raw.(type) {
	case int:
		return v, nil
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, fmt.Errorf("Parameter %q außerhalb des int-Bereichs", key)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("Parameter %q muss eine Ganzzahl sein", key)
		}
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("Parameter %q muss eine Ganzzahl sein: %w", key, err)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("Parameter %q muss eine Ganzzahl sein (bekam %T)", key, raw)
	}
}

// ClampedIntArg liest einen Ganzzahlparameter mit Standardwert def und begrenzt ihn auf [minV, maxV].
func ClampedIntArg(args map[string]any, key string, def, minV, maxV int) int {
	if len(args) == 0 {
		return def
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return def
	}
	n, err := IntArg(args, key)
	if err != nil {
		return def
	}
	if n < minV {
		return minV
	}
	if n > maxV {
		return maxV
	}
	return n
}

// StringSliceArg liest einen String-Array-Parameter aus args ([]string oder []any).
func StringSliceArg(args map[string]any, key string, trimAndSkipEmpty bool) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, nil
	}
	switch val := raw.(type) {
	case []string:
		if !trimAndSkipEmpty {
			return slices.Clone(val), nil
		}
		out := make([]string, 0, len(val))
		for _, s := range val {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(val))
		for idx, item := range val {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d]: Zeichenkette erwartet (bekam %T)", key, idx, item)
			}
			if trimAndSkipEmpty {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			} else {
				out = append(out, s)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("Parameter %q muss ein Array von Zeichenketten sein (bekam %T)", key, raw)
	}
}
