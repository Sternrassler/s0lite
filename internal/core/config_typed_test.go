package core

import "testing"

type sampleTypedSection struct {
	Enabled   bool     `json:"enabled"`
	MaxItems  int      `json:"max_items"`
	Name      string   `json:"name"`
	AllowList []string `json:"allow_list"`
}

func TestDecodeSectionDefaultsExplicitZeroAndAtomicError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg, err := NewConfig(dir, dir)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}

	if _, err := DecodeSection[sampleTypedSection](cfg, nil, "sample"); err == nil {
		t.Fatal("expected error for nil destination pointer")
	}

	defaults := sampleTypedSection{
		Enabled:   true,
		MaxItems:  42,
		Name:      "default",
		AllowList: []string{"a"},
	}

	got := defaults
	found, err := DecodeSection(nil, &got, "sample")
	if err != nil || found || got.MaxItems != 42 {
		t.Fatalf("nil config unexpected result: found=%v err=%v got=%+v", found, err, got)
	}

	found, err = DecodeSection(cfg, &got, "missing", "section")
	if err != nil || found || !got.Enabled || got.MaxItems != 42 {
		t.Fatalf("missing section modified defaults: found=%v err=%v got=%+v", found, err, got)
	}

	if err := cfg.Save(map[string]any{
		"nested": map[string]any{
			"sample": map[string]any{
				"enabled":   false,
				"max_items": 0,
			},
			"broken": "not-an-object",
		},
	}, true); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}

	got = defaults
	found, err = DecodeSection(cfg, &got, "nested", "sample")
	if err != nil || !found {
		t.Fatalf("DecodeSection valid: found=%v err=%v", found, err)
	}
	if got.Enabled || got.MaxItems != 0 || got.Name != "default" {
		t.Fatalf("explicit false/0 or untouched default mismatch: %+v", got)
	}

	got = defaults
	found, err = DecodeSection(cfg, &got, "nested", "broken")
	if err == nil || !found {
		t.Fatalf("expected decode error for invalid section, got found=%v err=%v", found, err)
	}
	if !got.Enabled || got.MaxItems != 42 || got.Name != "default" {
		t.Fatalf("failed decode must not mutate destination: %+v", got)
	}
}
