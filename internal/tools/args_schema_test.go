package tools

import (
	"encoding/json"
	"testing"
)

func TestObjectSchemaAndArgExtractors(t *testing.T) {
	schema := ObjectSchema(map[string]Prop{
		"query": StringProp("Search query"),
		"scope": EnumProp("Target scope", "project", "global"),
		"limit": IntRangeProp("Max results", 1, 50),
		"off":   IntMinProp("Offset", 0),
		"tags":  StringArrayProp("Filter tags"),
		"force": BoolProp("Force execution"),
		"meta":  ObjectProp("Metadata"),
	}, "query")

	validArgs := map[string]any{
		"query": "  anti-slop  ",
		"scope": "project",
		"limit": json.Number("25"),
		"off":   float64(0),
		"tags":  []any{" arch ", "", "clean"},
		"force": true,
		"meta":  map[string]any{"k": "v"},
	}
	if err := ValidateArgs(schema, validArgs); err != nil {
		t.Fatalf("ValidateArgs rejected valid args: %v", err)
	}
	if err := ValidateArgs(schema, map[string]any{"scope": "invalid"}); err == nil {
		t.Fatal("ValidateArgs accepted missing required query and invalid enum")
	}

	if got := StringArg(validArgs, "query"); got != "anti-slop" {
		t.Fatalf("StringArg = %q, want %q", got, "anti-slop")
	}
	if !BoolArg(validArgs, "force") || BoolArg(validArgs, "missing") {
		t.Fatal("BoolArg mismatch")
	}
	if n, err := IntArg(validArgs, "limit"); err != nil || n != 25 {
		t.Fatalf("IntArg(json.Number) = (%d, %v), want (25, nil)", n, err)
	}
	if _, err := IntArg(map[string]any{"limit": 1.5}, "limit"); err == nil {
		t.Fatal("IntArg accepted non-integer float")
	}
	if got := ClampedIntArg(map[string]any{"limit": 999}, "limit", 10, 1, 50); got != 50 {
		t.Fatalf("ClampedIntArg max = %d, want 50", got)
	}
	if got := ClampedIntArg(nil, "limit", 10, 1, 50); got != 10 {
		t.Fatalf("ClampedIntArg default = %d, want 10", got)
	}
	tags, err := StringSliceArg(validArgs, "tags", true)
	if err != nil || len(tags) != 2 || tags[0] != "arch" || tags[1] != "clean" {
		t.Fatalf("StringSliceArg = (%v, %v)", tags, err)
	}
}
