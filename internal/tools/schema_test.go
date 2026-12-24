package tools

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func decodeArgsWithUnmarshal(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("json.Unmarshal(%s): %v", raw, err)
	}
	return m
}

func decodeArgsWithUseNumber(t *testing.T, raw string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("json.Decoder.Decode(%s): %v", raw, err)
	}
	return m
}

func TestValidateArgsNilAndEmptySchema(t *testing.T) {
	args := map[string]any{"anything": "goes", "n": 42}
	if err := ValidateArgs(nil, args); err != nil {
		t.Fatalf("nil schema sollte nil liefern, bekam: %v", err)
	}
	if err := ValidateArgs(map[string]any{}, args); err != nil {
		t.Fatalf("leeres Schema sollte nil liefern, bekam: %v", err)
	}
	if err := ValidateArgs(map[string]any{"type": "object"}, nil); err != nil {
		t.Fatalf("nil args ohne required sollte nil liefern, bekam: %v", err)
	}
	if err := ValidateArgs(map[string]any{"type": "object", "required": []string{"q"}}, nil); err == nil {
		t.Fatal("nil args mit required muss Fehler liefern")
	}
}

func TestValidateArgsTypesAndStrictNoCoercion(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"s":   map[string]any{"type": "string"},
			"i":   map[string]any{"type": "integer"},
			"n":   map[string]any{"type": "number"},
			"b":   map[string]any{"type": "boolean"},
			"arr": map[string]any{"type": "array"},
			"obj": map[string]any{"type": "object"},
			"nul": map[string]any{"type": "null"},
		},
	}

	valid := map[string]any{
		"s":   "hello",
		"i":   float64(2),
		"n":   float64(2.5),
		"b":   true,
		"arr": []any{"x"},
		"obj": map[string]any{"k": "v"},
		"nul": nil,
	}
	if err := ValidateArgs(schema, valid); err != nil {
		t.Fatalf("gültige Typen unerwartet fehlgeschlagen: %v", err)
	}

	// Auch 2.0 (float64 und json.Number) und ganzzahlige Exponentialschreibweise sind integer.
	for _, intVal := range []any{
		2,
		int64(2),
		float64(2.0),
		json.Number("2"),
		json.Number("2.0"),
		json.Number("2.00"),
		json.Number("2e2"),
		json.Number("2.5e1"),
		json.Number("-0"),
	} {
		if err := ValidateArgs(schema, map[string]any{"i": intVal, "n": intVal}); err != nil {
			t.Fatalf("ganzzahliger Wert %#v (%T) muss integer und number bestehen: %v", intVal, intVal, err)
		}
	}

	// Go-native Slices/Maps und json.Number-Brüche.
	if err := ValidateArgs(schema, map[string]any{
		"arr": []string{"a", "b"},
		"obj": map[string]string{"k": "v"},
		"n":   json.Number("3.14"),
	}); err != nil {
		t.Fatalf("Go-Slice/Map/json.Number unerwartet fehlgeschlagen: %v", err)
	}

	// Strikte Ablehnung ohne Koerzierung.
	invalidCases := []struct {
		name    string
		args    map[string]any
		wantSub string
	}{
		{"string-for-integer", map[string]any{"i": "2"}, `field "i" must be integer (got string)`},
		{"bool-for-integer", map[string]any{"i": true}, `field "i" must be integer (got boolean)`},
		{"float-fraction-for-integer", map[string]any{"i": 2.5}, `field "i" must be integer (got number)`},
		{"json-number-fraction-for-integer", map[string]any{"i": json.Number("2.5")}, `field "i" must be integer (got number)`},
		{"json-number-exp-fraction-for-integer", map[string]any{"i": json.Number("1e-1")}, `field "i" must be integer (got number)`},
		{"string-for-number", map[string]any{"n": "2.5"}, `field "n" must be number (got string)`},
		{"bool-for-number", map[string]any{"n": false}, `field "n" must be number (got boolean)`},
		{"int-for-string", map[string]any{"s": 2}, `field "s" must be string (got integer)`},
		{"string-for-boolean", map[string]any{"b": "true"}, `field "b" must be boolean (got string)`},
		{"string-for-array", map[string]any{"arr": "abc"}, `field "arr" must be array (got string)`},
		{"array-for-object", map[string]any{"obj": []any{1}}, `field "obj" must be object (got array)`},
		{"string-for-null", map[string]any{"nul": "null"}, `field "nul" must be null (got string)`},
		{"nan-for-number", map[string]any{"n": math.NaN()}, `field "n" must be number (got invalid number)`},
		{"inf-for-number", map[string]any{"n": math.Inf(1)}, `field "n" must be number (got invalid number)`},
		{"bad-json-number", map[string]any{"i": json.Number("01")}, `field "i" must be integer (got invalid number)`},
		{"non-numeric-json-number", map[string]any{"n": json.Number("abc")}, `field "n" must be number (got invalid number)`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateArgs(schema, tc.args)
			if err == nil {
				t.Fatalf("erwartete Fehler für %v, bekam nil", tc.args)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Fehler = %q, erwartet Substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestValidateArgsUnionTypesAndNullHandling(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"opt_str":       map[string]any{"type": "string"},
			"nullable_str":  map[string]any{"type": []any{"string", "null"}},
			"nullable_int":  map[string]any{"type": []string{"integer", "null"}},
			"unconstrained": map[string]any{"description": "no type constraint"},
			"enum_only":     map[string]any{"enum": []string{"a", "b"}},
		},
	}

	// Ausgelassene optionale Felder sind gültig.
	if err := ValidateArgs(schema, map[string]any{}); err != nil {
		t.Fatalf("ausgelassene Felder müssen gültig sein: %v", err)
	}

	// Explizites null nur bei erlaubtem "null" oder fehlendem type.
	if err := ValidateArgs(schema, decodeArgsWithUnmarshal(t, `{
		"nullable_str": null,
		"nullable_int": null,
		"unconstrained": null
	}`)); err != nil {
		t.Fatalf("erlaubtes null fehlgeschlagen: %v", err)
	}

	if err := ValidateArgs(schema, map[string]any{"nullable_str": "ok", "nullable_int": 7}); err != nil {
		t.Fatalf("Union-Werte fehlgeschlagen: %v", err)
	}

	// Explizites null für reines string-Feld scheitert.
	err := ValidateArgs(schema, decodeArgsWithUnmarshal(t, `{"opt_str": null}`))
	if err == nil || !strings.Contains(err.Error(), `field "opt_str" must be string (got null)`) {
		t.Fatalf("unerwarteter Fehler für explizites null bei string: %v", err)
	}

	// Falscher Typ bei Union-Type scheitert mit sauberer Meldung.
	err = ValidateArgs(schema, map[string]any{"nullable_int": 2.5})
	if err == nil || !strings.Contains(err.Error(), `field "nullable_int" must be integer or null (got number)`) {
		t.Fatalf("unerwarteter Fehler für 2.5 bei integer|null: %v", err)
	}

	// Explizites null bei enum ohne null-Eintrag scheitert.
	err = ValidateArgs(schema, map[string]any{"enum_only": nil})
	if err == nil || !strings.Contains(err.Error(), `field "enum_only" must be one of`) {
		t.Fatalf("unerwarteter Fehler für null bei enum_only: %v", err)
	}
}

func TestValidateArgs64BitPrecisionWithJSONNumber(t *testing.T) {
	// 9007199254740993 = 2^53 + 1; als float64 würde es auf 9007199254740992 gerundet.
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{
				"type":    "integer",
				"minimum": json.Number("9007199254740993"),
				"maximum": json.Number("9223372036854775807"),
				"enum":    []any{json.Number("9007199254740993"), int64(9223372036854775807)},
			},
			"u64": map[string]any{
				"type":    "integer",
				"maximum": uint64(18446744073709551615),
			},
			"neg": map[string]any{
				"type":    "integer",
				"minimum": int64(math.MinInt64),
			},
		},
	}

	// Exakt 2^53+1 und MaxInt64/MaxUint64/MinInt64 bestehen.
	validRaw := `{"id": 9007199254740993, "u64": 18446744073709551615, "neg": -9223372036854775808}`
	if err := ValidateArgs(schema, decodeArgsWithUseNumber(t, validRaw)); err != nil {
		t.Fatalf("64-Bit json.Number gültig fehlgeschlagen: %v", err)
	}

	// 2^53 (9007199254740992) unterscheidet sich präzisionssicher von 2^53+1 (9007199254740993).
	belowRaw := `{"id": 9007199254740992}`
	err := ValidateArgs(schema, decodeArgsWithUseNumber(t, belowRaw))
	if err == nil {
		t.Fatal("9007199254740992 muss gegen enum/minimum 9007199254740993 scheitern")
	}
}

func TestValidateArgsKeywordsConstraintsAndUnknownIgnored(t *testing.T) {
	schema := map[string]any{
		"$schema":              "https://json-schema.org/draft/2020-12/schema",
		"title":                "Test",
		"x-custom":             true,
		"type":                 "object",
		"additionalProperties": map[string]any{"type": "string", "minLength": 2},
		"properties": map[string]any{
			"name": map[string]any{
				"type":      "string",
				"minLength": 3,
				"pattern":   "^[a-z]+$", // unbekannt -> ignoriert
			},
			"count": map[string]any{
				"type":    "integer",
				"minimum": 1,
				"maximum": 10,
			},
			"mode": map[string]any{
				"type": "string",
				"enum": []string{"fast", "safe"},
			},
			"tags": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string", "minLength": 2},
			},
			"self_check": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []any{"command", "exitCode"},
				"properties": map[string]any{
					"command":  map[string]any{"type": "string", "minLength": 1},
					"exitCode": map[string]any{"type": "integer"},
				},
			},
		},
		"required": []string{"name"},
	}

	valid := map[string]any{
		"name":  "äöü", // 3 Unicode-Runen (6 Bytes) -> gültig für minLength 3
		"count": 10,
		"mode":  "safe",
		"tags":  []any{"go", "🚀✨"},
		"self_check": map[string]any{
			"command":  "go test",
			"exitCode": 0,
		},
		"extra_note": "ok",
	}
	if err := ValidateArgs(schema, valid); err != nil {
		t.Fatalf("gültige Constraints fehlgeschlagen: %v", err)
	}

	// minLength zählt Unicode-Runen, nicht UTF-8-Bytes ("äö" = 4 Bytes, aber nur 2 Runen).
	err := ValidateArgs(schema, map[string]any{"name": "äö"})
	if err == nil || !strings.Contains(err.Error(), `field "name" must have length >= 3 (got 2)`) {
		t.Fatalf("minLength Unicode-Runen-Fehler unerwartet: %v", err)
	}

	// minimum / maximum
	if err := ValidateArgs(schema, map[string]any{"name": "abc", "count": 0}); err == nil || !strings.Contains(err.Error(), `field "count" must be >= 1`) {
		t.Fatalf("minimum-Fehler unerwartet: %v", err)
	}
	if err := ValidateArgs(schema, map[string]any{"name": "abc", "count": 11}); err == nil || !strings.Contains(err.Error(), `field "count" must be <= 10`) {
		t.Fatalf("maximum-Fehler unerwartet: %v", err)
	}

	// enum
	if err := ValidateArgs(schema, map[string]any{"name": "abc", "mode": "turbo"}); err == nil || !strings.Contains(err.Error(), `field "mode" must be one of`) {
		t.Fatalf("enum-Fehler unerwartet: %v", err)
	}

	// items Array-Index-Pfad
	if err := ValidateArgs(schema, map[string]any{"name": "abc", "tags": []any{"ok", "x"}}); err == nil || !strings.Contains(err.Error(), `field "tags[1]" must have length >= 2`) {
		t.Fatalf("Array-Index-Pfad unerwartet: %v", err)
	}

	// Verschachteltes Objekt mit Typfehler (Beispiel aus Spezifikation)
	err = ValidateArgs(schema, map[string]any{
		"name": "abc",
		"self_check": map[string]any{
			"command":  "go test",
			"exitCode": "0",
		},
	})
	if err == nil || err.Error() != `field "self_check.exitCode" must be integer (got string)` {
		t.Fatalf("verschachtelter Objektfehler = %v, erwartet field \"self_check.exitCode\" must be integer (got string)", err)
	}

	// additionalProperties Sub-Schema-Validierung
	err = ValidateArgs(schema, map[string]any{"name": "abc", "extra": 123})
	if err == nil || !strings.Contains(err.Error(), `field "extra" must be string (got integer)`) {
		t.Fatalf("additionalProperties Sub-Schema-Fehler unerwartet: %v", err)
	}

	// Verschachteltes additionalProperties: false
	err = ValidateArgs(schema, map[string]any{
		"name": "abc",
		"self_check": map[string]any{
			"command":  "go test",
			"exitCode": 0,
			"bogus":    true,
		},
	})
	if err == nil || !strings.Contains(err.Error(), `field "self_check.bogus" is not allowed`) {
		t.Fatalf("additionalProperties:false Fehler unerwartet: %v", err)
	}
}

func TestValidateArgsDeterministicErrorOrder(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"zeta", "alpha"},
		"properties": map[string]any{
			"zeta":  map[string]any{"type": "string"},
			"alpha": map[string]any{"type": "integer"},
			"beta":  map[string]any{"type": "integer"},
		},
	}

	// 1. required-Reihenfolge folgt Deklaration ("zeta" vor "alpha"), auch bei Verletzungen in properties/additionalProperties.
	argsMissingAll := map[string]any{
		"beta":   "bad",
		"extraZ": 1,
		"extraA": 2,
	}
	for i := range 30 {
		err := ValidateArgs(schema, argsMissingAll)
		if err == nil || err.Error() != `field "zeta" is required` {
			t.Fatalf("Lauf %d: erwartet field \"zeta\" is required, bekam: %v", i, err)
		}
	}

	// 2. Sind required-Felder vorhanden, werden properties lexikografisch geprüft ("alpha" vor "beta" vor "zeta").
	argsBadProps := map[string]any{
		"zeta":   123,
		"beta":   "bad",
		"alpha":  "bad",
		"extraZ": 1,
		"extraA": 2,
	}
	for i := range 30 {
		err := ValidateArgs(schema, argsBadProps)
		if err == nil || err.Error() != `field "alpha" must be integer (got string)` {
			t.Fatalf("Lauf %d: erwartet field \"alpha\" must be integer (got string), bekam: %v", i, err)
		}
	}

	// 3. Sind properties gültig, werden additionalProperties lexikografisch geprüft ("extraA" vor "extraZ").
	argsBadExtra := map[string]any{
		"zeta":   "ok",
		"alpha":  1,
		"beta":   2,
		"extraZ": 1,
		"extraA": 2,
	}
	for i := range 30 {
		err := ValidateArgs(schema, argsBadExtra)
		if err == nil || err.Error() != `field "extraA" is not allowed` {
			t.Fatalf("Lauf %d: erwartet field \"extraA\" is not allowed, bekam: %v", i, err)
		}
	}
}

func TestValidateArgsBuiltInToolSchemas(t *testing.T) {
	// Abbild der produktiven Built-in-Tool-Schemata aus cmd/s0lite und internal/plugins/*.
	builtinSchemas := map[string]map[string]any{
		"terminal": {
			"type": "object",
			"properties": map[string]any{
				"command":    map[string]any{"type": "string"},
				"input":      map[string]any{"type": "string"},
				"session":    map[string]any{"type": "integer"},
				"background": map[string]any{"type": "boolean"},
				"reset":      map[string]any{"type": "boolean"},
			},
		},
		"web_search": {
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"model": map[string]any{"type": "string"},
			},
			"required": []string{"query"},
		},
		"switch_model_tier": {
			"type": "object",
			"properties": map[string]any{
				"tier":   map[string]any{"type": "string"},
				"reason": map[string]any{"type": "string"},
			},
			"required": []string{"tier", "reason"},
		},
		"memory_recall": {
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
				"scope": map[string]any{"type": "string", "enum": []string{"project", "global", "all"}},
				"kind":  map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
			},
			"required": []string{"query"},
		},
		"memory_remember": {
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{"type": "string"},
				"scope":   map[string]any{"type": "string", "enum": []string{"project", "global"}},
				"kind":    map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"source":  map[string]any{"type": "string"},
			},
			"required": []string{"content"},
		},
		"memory_forget": {
			"type": "object",
			"properties": map[string]any{
				"id":    map[string]any{"type": "string"},
				"scope": map[string]any{"type": "string", "enum": []string{"project", "global"}},
			},
			"required": []string{"id"},
		},
		"memory_list": {
			"type": "object",
			"properties": map[string]any{
				"scope":  map[string]any{"type": "string", "enum": []string{"project", "global", "all"}},
				"kind":   map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"offset": map[string]any{"type": "integer", "minimum": 0},
			},
		},
		"memory_get": {
			"type": "object",
			"properties": map[string]any{
				"id":    map[string]any{"type": "string"},
				"scope": map[string]any{"type": "string", "enum": []string{"project", "global"}},
			},
			"required": []string{"id"},
		},
		"memory_update": {
			"type": "object",
			"properties": map[string]any{
				"id":      map[string]any{"type": "string"},
				"scope":   map[string]any{"type": "string", "enum": []string{"project", "global"}},
				"content": map[string]any{"type": "string"},
				"kind":    map[string]any{"type": "string", "enum": []string{"semantic", "episodic", "procedural"}},
				"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"required": []string{"id"},
		},
		"memory_consolidate": {
			"type": "object",
			"properties": map[string]any{
				"scope": map[string]any{"type": "string", "enum": []string{"project", "global"}},
			},
		},
		"memory_health": {
			"type":       "object",
			"properties": map[string]any{},
		},
		"review_read_file": {
			"type": "object",
			"properties": map[string]any{
				"path":       map[string]any{"type": "string"},
				"ref":        map[string]any{"type": "string", "enum": []string{"head", "base"}},
				"start_line": map[string]any{"type": "integer"},
				"end_line":   map[string]any{"type": "integer"},
			},
			"required": []string{"path"},
		},
		"review_list_files": {
			"type": "object",
			"properties": map[string]any{
				"ref":    map[string]any{"type": "string", "enum": []string{"head", "base"}},
				"prefix": map[string]any{"type": "string"},
				"glob":   map[string]any{"type": "string"},
			},
		},
		"review_grep": {
			"type": "object",
			"properties": map[string]any{
				"pattern":          map[string]any{"type": "string"},
				"ref":              map[string]any{"type": "string", "enum": []string{"head", "base"}},
				"path":             map[string]any{"type": "string"},
				"glob":             map[string]any{"type": "string"},
				"case_insensitive": map[string]any{"type": "boolean"},
				"max_matches":      map[string]any{"type": "integer"},
			},
			"required": []string{"pattern"},
		},
		"review_scope": {
			"type": "object",
			"properties": map[string]any{
				"trigger":          map[string]any{"type": "string"},
				"range":            map[string]any{"type": "string"},
				"base_ref":         map[string]any{"type": "string"},
				"head_ref":         map[string]any{"type": "string"},
				"task_id":          map[string]any{"type": "string"},
				"multiple_options": map[string]any{"type": "boolean"},
				"options_count":    map[string]any{"type": "integer"},
				"self_check":       map[string]any{"type": "object"},
			},
		},
		"review_run": {
			"type": "object",
			"properties": map[string]any{
				"trigger":                           map[string]any{"type": "string"},
				"range":                             map[string]any{"type": "string"},
				"base_ref":                          map[string]any{"type": "string"},
				"head_ref":                          map[string]any{"type": "string"},
				"task_id":                           map[string]any{"type": "string"},
				"objective":                         map[string]any{"type": "string"},
				"success_criteria":                  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"previous_run_id":                   map[string]any{"type": "string"},
				"self_check":                        map[string]any{"type": "object"},
				"allow_same_vendor_different_model": map[string]any{"type": "boolean"},
				"multiple_options":                  map[string]any{"type": "boolean"},
				"options_count":                     map[string]any{"type": "integer"},
			},
		},
		"review_verify": {
			"type": "object",
			"properties": map[string]any{
				"task_id":  map[string]any{"type": "string"},
				"run_id":   map[string]any{"type": "string"},
				"head_ref": map[string]any{"type": "string"},
			},
		},
		"review_plan": {
			"type": "object",
			"properties": map[string]any{
				"plan_path":                         map[string]any{"type": "string"},
				"context_paths":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"objective":                         map[string]any{"type": "string"},
				"lenses":                            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"allow_same_vendor_different_model": map[string]any{"type": "boolean"},
			},
			"required": []string{"plan_path"},
		},
	}

	validPayloads := []struct {
		tool     string
		minimal  string
		complete string
	}{
		{"terminal", `{}`, `{"command":"ls -la","session":0,"background":false,"reset":false}`},
		{"web_search", `{"query":"golang"}`, `{"query":"golang","model":"gemini-3.5-flash-lite"}`},
		{"switch_model_tier", `{"tier":"fast","reason":"simple edit"}`, `{"tier":"deep","reason":"complex refactor"}`},
		{"memory_recall", `{"query":"auth"}`, `{"query":"auth","scope":"project","kind":"semantic","tags":["jwt"],"limit":10}`},
		{"memory_remember", `{"content":"Use UTC"}`, `{"content":"Use UTC","scope":"global","kind":"procedural","tags":["time"],"source":"adr"}`},
		{"memory_forget", `{"id":"mem-1"}`, `{"id":"mem-1","scope":"project"}`},
		{"memory_list", `{}`, `{"scope":"all","kind":"episodic","tags":["bug"],"limit":50,"offset":0}`},
		{"memory_get", `{"id":"mem-1"}`, `{"id":"mem-1","scope":"global"}`},
		{"memory_update", `{"id":"mem-1"}`, `{"id":"mem-1","scope":"project","content":"Updated","kind":"semantic","tags":["v2"]}`},
		{"memory_consolidate", `{}`, `{"scope":"project"}`},
		{"memory_health", `{}`, `{}`},
		{"review_read_file", `{"path":"README.md"}`, `{"path":"README.md","ref":"base","start_line":1,"end_line":20}`},
		{"review_list_files", `{}`, `{"ref":"head","prefix":"internal/","glob":"*.go"}`},
		{"review_grep", `{"pattern":"ValidateArgs"}`, `{"pattern":"ValidateArgs","ref":"head","path":"internal/tools/schema.go","glob":"*.go","case_insensitive":true,"max_matches":25}`},
		{"review_scope", `{}`, `{"trigger":"stage1","range":"HEAD~1..HEAD","base_ref":"main","head_ref":"HEAD","task_id":"146","multiple_options":false,"options_count":1,"self_check":{"command":"go test ./...","exitCode":0}}`},
		{"review_run", `{}`, `{"trigger":"auto","objective":"Check schema","success_criteria":["all tests pass"],"previous_run_id":"r1","self_check":{"command":"go test ./...","exitCode":0},"allow_same_vendor_different_model":true,"multiple_options":true,"options_count":2}`},
		{"review_verify", `{}`, `{"task_id":"146","run_id":"r1","head_ref":"HEAD"}`},
		{"review_plan", `{"plan_path":"docs/plans/plan.md"}`, `{"plan_path":"docs/plans/plan.md","context_paths":["README.md"],"objective":"Check readiness","lenses":["comprehension","readiness"],"allow_same_vendor_different_model":false}`},
	}

	for _, tc := range validPayloads {
		schema, ok := builtinSchemas[tc.tool]
		if !ok {
			t.Fatalf("Schema für %s fehlt im Test", tc.tool)
		}
		t.Run(tc.tool+"/minimal", func(t *testing.T) {
			if err := ValidateArgs(schema, decodeArgsWithUnmarshal(t, tc.minimal)); err != nil {
				t.Fatalf("Unmarshal minimal fehlgeschlagen: %v", err)
			}
			if err := ValidateArgs(schema, decodeArgsWithUseNumber(t, tc.minimal)); err != nil {
				t.Fatalf("UseNumber minimal fehlgeschlagen: %v", err)
			}
		})
		t.Run(tc.tool+"/complete", func(t *testing.T) {
			if err := ValidateArgs(schema, decodeArgsWithUnmarshal(t, tc.complete)); err != nil {
				t.Fatalf("Unmarshal complete fehlgeschlagen: %v", err)
			}
			if err := ValidateArgs(schema, decodeArgsWithUseNumber(t, tc.complete)); err != nil {
				t.Fatalf("UseNumber complete fehlgeschlagen: %v", err)
			}
		})
	}

	// Ungültige Built-in-Aufrufe werden zuverlässig abgewiesen.
	badBuiltins := []struct {
		tool string
		raw  string
	}{
		{"terminal", `{"session":"1"}`},
		{"web_search", `{}`},
		{"switch_model_tier", `{"tier":"fast"}`},
		{"memory_recall", `{"query":"x","limit":51}`},
		{"memory_recall", `{"query":"x","scope":"invalid"}`},
		{"memory_list", `{"offset":-1}`},
		{"review_read_file", `{"path":"a.go","ref":"other"}`},
		{"review_plan", `{"plan_path":"p.md","lenses":[123]}`},
	}
	for _, tc := range badBuiltins {
		t.Run(tc.tool+"/invalid", func(t *testing.T) {
			if err := ValidateArgs(builtinSchemas[tc.tool], decodeArgsWithUnmarshal(t, tc.raw)); err == nil {
				t.Fatalf("%s mit %s hätte scheitern müssen", tc.tool, tc.raw)
			}
		})
	}
}
