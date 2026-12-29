package tools

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// validateArgs prüft args deterministisch gegen ein JSON-Schema-Subset ohne stille Typ-Koerzierung.
// Bei schema == nil oder leerem Schema liefert ValidateArgs nil.
func validateArgs(schema map[string]any, args map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	if args == nil {
		args = map[string]any{}
	}
	return validateValue(schema, args, "")
}

func validateValue(schema map[string]any, val any, path string) error {
	if len(schema) == 0 {
		return nil
	}

	actualType, num, isNum, isNull := classifyValue(val)
	if allowedTypes, hasType := extractTypes(schema["type"]); hasType {
		if !matchesAnyType(actualType, isNum, num.isInt, allowedTypes) {
			return fmt.Errorf("%s must be %s (got %s)", fieldDesc(path), strings.Join(allowedTypes, " or "), actualType)
		}
	}

	if rawEnum, hasEnum := schema["enum"]; hasEnum && rawEnum != nil {
		if err := validateEnum(rawEnum, val, path); err != nil {
			return err
		}
	}

	if isNull {
		return nil
	}

	if s, ok := val.(string); ok {
		if minRaw, hasMinLen := schema["minLength"]; hasMinLen && minRaw != nil {
			if minNum, ok := parseNumber(minRaw); ok {
				runeCount := utf8.RuneCountInString(s)
				if new(big.Rat).SetInt64(int64(runeCount)).Cmp(minNum.rat) < 0 {
					return fmt.Errorf("%s must have length >= %s (got %d)", fieldDesc(path), minNum.raw, runeCount)
				}
			}
		}
		return nil
	}

	if isNum {
		if err := checkNumericBound(schema, "minimum", ">=", -1, path, num); err != nil {
			return err
		}
		return checkNumericBound(schema, "maximum", "<=", 1, path, num)
	}

	if arr, ok := extractSlice(val); ok {
		return validateArray(schema, arr, path)
	}

	if obj, ok := extractObject(val); ok {
		return validateObject(schema, obj, path)
	}

	return nil
}

func validateArray(schema map[string]any, arr []any, path string) error {
	rawItems, hasItems := schema["items"]
	if !hasItems || rawItems == nil {
		return nil
	}
	switch itemSchema := rawItems.(type) {
	case bool:
		if !itemSchema && len(arr) > 0 {
			return fmt.Errorf("field %q is not allowed", joinIndexPath(path, 0))
		}
	case map[string]any:
		for i, elem := range arr {
			if err := validateValue(itemSchema, elem, joinIndexPath(path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateObject(schema map[string]any, obj map[string]any, path string) error {
	for _, reqKey := range extractStringSlice(schema["required"]) {
		if _, exists := obj[reqKey]; !exists {
			return fmt.Errorf("field %q is required", joinKeyPath(path, reqKey))
		}
	}

	props, _ := schema["properties"].(map[string]any)
	if len(props) > 0 {
		propKeys := make([]string, 0, len(props))
		for k := range props {
			if _, exists := obj[k]; exists {
				propKeys = append(propKeys, k)
			}
		}
		slices.Sort(propKeys)
		for _, k := range propKeys {
			keyPath := joinKeyPath(path, k)
			switch propSchema := props[k].(type) {
			case bool:
				if !propSchema {
					return fmt.Errorf("field %q is not allowed", keyPath)
				}
			case map[string]any:
				if err := validateValue(propSchema, obj[k], keyPath); err != nil {
					return err
				}
			}
		}
	}

	var extraKeys []string
	for k := range obj {
		if _, inProps := props[k]; !inProps {
			extraKeys = append(extraKeys, k)
		}
	}
	if len(extraKeys) == 0 {
		return nil
	}
	slices.Sort(extraKeys)

	addl, hasAddl := schema["additionalProperties"]
	if !hasAddl || addl == nil {
		return nil
	}
	switch spec := addl.(type) {
	case bool:
		if !spec {
			return fmt.Errorf("field %q is not allowed", joinKeyPath(path, extraKeys[0]))
		}
	case map[string]any:
		for _, k := range extraKeys {
			if err := validateValue(spec, obj[k], joinKeyPath(path, k)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateEnum(rawEnum any, val any, path string) error {
	candidates, ok := extractSlice(rawEnum)
	if !ok {
		return nil
	}
	for _, cand := range candidates {
		if jsonEqual(val, cand) {
			return nil
		}
	}
	formatted := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		formatted = append(formatted, formatValue(cand))
	}
	return fmt.Errorf("%s must be one of [%s] (got %s)", fieldDesc(path), strings.Join(formatted, ", "), formatValue(val))
}

type parsedNumber struct {
	rat   *big.Rat
	isInt bool
	raw   string
}

func classifyValue(val any) (typeName string, num parsedNumber, isNum bool, isNull bool) {
	if isNullValue(val) {
		return "null", parsedNumber{}, false, true
	}
	switch v := val.(type) {
	case bool:
		return "boolean", parsedNumber{}, false, false
	case string:
		return "string", parsedNumber{}, false, false
	case json.Number, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		n, ok := parseNumber(v)
		if !ok {
			return "invalid number", parsedNumber{}, false, false
		}
		if n.isInt {
			return "integer", n, true, false
		}
		return "number", n, true, false
	}
	if _, ok := extractSlice(val); ok {
		return "array", parsedNumber{}, false, false
	}
	if _, ok := extractObject(val); ok {
		return "object", parsedNumber{}, false, false
	}
	return fmt.Sprintf("%T", val), parsedNumber{}, false, false
}

func matchesAnyType(actual string, isNum bool, isInt bool, allowed []string) bool {
	for _, t := range allowed {
		if t == actual {
			return true
		}
		if isNum && isInt && t == "number" {
			return true
		}
	}
	return false
}

func parseNumber(val any) (parsedNumber, bool) {
	switch v := val.(type) {
	case int:
		return parsedNumber{rat: new(big.Rat).SetInt64(int64(v)), isInt: true, raw: strconv.Itoa(v)}, true
	case int8:
		return parsedNumber{rat: new(big.Rat).SetInt64(int64(v)), isInt: true, raw: strconv.FormatInt(int64(v), 10)}, true
	case int16:
		return parsedNumber{rat: new(big.Rat).SetInt64(int64(v)), isInt: true, raw: strconv.FormatInt(int64(v), 10)}, true
	case int32:
		return parsedNumber{rat: new(big.Rat).SetInt64(int64(v)), isInt: true, raw: strconv.FormatInt(int64(v), 10)}, true
	case int64:
		return parsedNumber{rat: new(big.Rat).SetInt64(v), isInt: true, raw: strconv.FormatInt(v, 10)}, true
	case uint:
		return parsedNumber{rat: new(big.Rat).SetUint64(uint64(v)), isInt: true, raw: strconv.FormatUint(uint64(v), 10)}, true
	case uint8:
		return parsedNumber{rat: new(big.Rat).SetUint64(uint64(v)), isInt: true, raw: strconv.FormatUint(uint64(v), 10)}, true
	case uint16:
		return parsedNumber{rat: new(big.Rat).SetUint64(uint64(v)), isInt: true, raw: strconv.FormatUint(uint64(v), 10)}, true
	case uint32:
		return parsedNumber{rat: new(big.Rat).SetUint64(uint64(v)), isInt: true, raw: strconv.FormatUint(uint64(v), 10)}, true
	case uint64:
		return parsedNumber{rat: new(big.Rat).SetUint64(v), isInt: true, raw: strconv.FormatUint(v, 10)}, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return parsedNumber{}, false
		}
		r := new(big.Rat).SetFloat64(v)
		return parsedNumber{rat: r, isInt: r.IsInt(), raw: strconv.FormatFloat(v, 'g', -1, 64)}, true
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return parsedNumber{}, false
		}
		r := new(big.Rat).SetFloat64(f)
		return parsedNumber{rat: r, isInt: r.IsInt(), raw: strconv.FormatFloat(f, 'g', -1, 32)}, true
	case json.Number:
		s := string(v)
		if !isValidJSONNumber(s) {
			return parsedNumber{}, false
		}
		r, ok := new(big.Rat).SetString(s)
		if !ok {
			return parsedNumber{}, false
		}
		return parsedNumber{rat: r, isInt: r.IsInt(), raw: s}, true
	default:
		return parsedNumber{}, false
	}
}

// isValidJSONNumber prüft RFC-8259-Zahlenformat und begrenzt Exponenten gegen Speichererschöpfung.
func isValidJSONNumber(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i >= len(s) {
			return false
		}
	}
	switch {
	case s[i] == '0':
		i++
	case s[i] >= '1' && s[i] <= '9':
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	default:
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		expStart := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		expVal, err := strconv.Atoi(s[expStart:i])
		if err != nil || expVal > 1000 {
			return false
		}
	}
	return i == len(s)
}

func isNullValue(val any) bool {
	if val == nil {
		return true
	}
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map, reflect.Pointer:
		return rv.IsNil()
	default:
		return false
	}
}

func extractTypes(raw any) ([]string, bool) {
	if raw == nil {
		return nil, false
	}
	switch t := raw.(type) {
	case string:
		if t == "" {
			return nil, false
		}
		return []string{t}, true
	default:
		vals := extractStringSlice(raw)
		if len(vals) == 0 {
			return nil, false
		}
		return vals, true
	}
}

func extractStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func extractSlice(val any) ([]any, bool) {
	if val == nil {
		return nil, false
	}
	if _, isBytes := val.([]byte); isBytes {
		return nil, false
	}
	if s, ok := val.([]any); ok {
		if s == nil {
			return nil, false
		}
		return s, true
	}
	rv := reflect.ValueOf(val)
	if rv.Kind() != reflect.Slice || rv.IsNil() {
		return nil, false
	}
	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}
	return out, true
}

func extractObject(val any) (map[string]any, bool) {
	if val == nil {
		return nil, false
	}
	if m, ok := val.(map[string]any); ok {
		if m == nil {
			return nil, false
		}
		return m, true
	}
	rv := reflect.ValueOf(val)
	if rv.Kind() != reflect.Map || rv.IsNil() || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	out := make(map[string]any, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		out[iter.Key().String()] = iter.Value().Interface()
	}
	return out, true
}

func jsonEqual(a, b any) bool {
	if isNullValue(a) || isNullValue(b) {
		return isNullValue(a) && isNullValue(b)
	}
	if numA, okA := parseNumber(a); okA {
		numB, okB := parseNumber(b)
		return okB && numA.rat.Cmp(numB.rat) == 0
	}
	if _, okB := parseNumber(b); okB {
		return false
	}
	switch va := a.(type) {
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	}
	if sa, okA := extractSlice(a); okA {
		sb, okB := extractSlice(b)
		if !okB || len(sa) != len(sb) {
			return false
		}
		for i := range sa {
			if !jsonEqual(sa[i], sb[i]) {
				return false
			}
		}
		return true
	}
	if ma, okA := extractObject(a); okA {
		mb, okB := extractObject(b)
		if !okB || len(ma) != len(mb) {
			return false
		}
		for k, va := range ma {
			vb, exists := mb[k]
			if !exists || !jsonEqual(va, vb) {
				return false
			}
		}
		return true
	}
	return false
}

func formatValue(val any) string {
	if isNullValue(val) {
		return "null"
	}
	if n, ok := parseNumber(val); ok {
		return n.raw
	}
	if s, ok := val.(string); ok {
		return strconv.Quote(s)
	}
	return fmt.Sprintf("%v", val)
}

func fieldDesc(path string) string {
	if path == "" {
		return "root"
	}
	return fmt.Sprintf("field %q", path)
}

func joinKeyPath(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

func joinIndexPath(parent string, index int) string {
	return fmt.Sprintf("%s[%d]", parent, index)
}

func checkNumericBound(schema map[string]any, key, op string, failCmp int, path string, num parsedNumber) error {
	raw, has := schema[key]
	if !has || raw == nil {
		return nil
	}
	if bound, ok := parseNumber(raw); ok && num.rat.Cmp(bound.rat) == failCmp {
		return fmt.Errorf("%s must be %s %s (got %s)", fieldDesc(path), op, bound.raw, num.raw)
	}
	return nil
}
