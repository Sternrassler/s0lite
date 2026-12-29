package cascade

import (
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

func newTestCoreConfig(t *testing.T, reviewSection any) *core.Config {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv(EnvReviewMode, "")

	cfg, err := core.NewConfig(base, "")
	if err != nil {
		t.Fatalf("NewConfig fehlgeschlagen: %v", err)
	}
	if reviewSection != nil {
		if err := cfg.Save(map[string]any{"review": reviewSection}, false); err != nil {
			t.Fatalf("cfg.Save fehlgeschlagen: %v", err)
		}
	}
	return cfg
}

func TestLoadConfigDefaults(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv(EnvReviewMode, "")

	for _, tc := range []struct {
		name string
		cfg  *core.Config
	}{
		{name: "nil-config", cfg: nil},
		{name: "empty-review-section", cfg: newTestCoreConfig(t, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadConfig(tc.cfg)
			if err != nil {
				t.Fatalf("LoadConfig(%s) unerwarteter Fehler: %v", tc.name, err)
			}
			if got.Mode != ModeAssist || got.ModeFromEnv {
				t.Fatalf("Mode=%q ModeFromEnv=%v, erwartet assist/false", got.Mode, got.ModeFromEnv)
			}
			if got.RecordDir != RecordDirHome {
				t.Fatalf("RecordDir=%q, erwartet %q", got.RecordDir, RecordDirHome)
			}
			wantPlans := []string{"docs/plans/**", "docs/specs/**", "docs/architecture/**", "AGENTS.md"}
			if !slices.Equal(got.PlanGlobs, wantPlans) {
				t.Fatalf("PlanGlobs=%v, erwartet %v", got.PlanGlobs, wantPlans)
			}
			if got.Stage1MaxFiles != 5 || got.Stage1MaxBundles != 1 {
				t.Fatalf("Stage1-Schwellen=(%d,%d), erwartet (5,1)", got.Stage1MaxFiles, got.Stage1MaxBundles)
			}
			if got.CandidateTimeoutSeconds != 120 ||
				got.TotalTimeoutSeconds != 300 ||
				got.MaxDiffBytes != 262144 ||
				got.MaxStepsPerReview != 12 ||
				got.MaxToolCallsTotal != 24 ||
				got.MaxReadBytesTotal != 2097152 ||
				got.MaxFilesScanned != 500 ||
				got.MaxToolOutputBytes != 32768 ||
				got.RateLimitMaxAgeSeconds != 120 {
				t.Fatalf("unerwartete Budget-Defaults: %+v", got)
			}
		})
	}
}

func TestLoadConfigParsingEnvOverrideAndRecordDir(t *testing.T) {
	cfg := newTestCoreConfig(t, map[string]any{
		"mode":      "assist",
		"recordDir": "repo",
		"cascade":   []any{"codex", "gemini-oauth", "anthropic"},
		"models": map[string]any{
			"stage2": map[string]any{
				"provider":  "codex",
				"model":     "gpt-5.4",
				"reasoning": "high",
				"body": map[string]any{
					"temperature": 0.1,
				},
			},
		},
		"vendors": map[string]any{
			"custom-openai": "openai",
		},
		"modelVendors": map[string]any{
			"openrouter/auto": "openai",
		},
		"planGlobs":        []any{"docs/plans/**"},
		"criticalGlobs":    []any{"internal/core/**"},
		"stage3Globs":      []any{"internal/llm/**"},
		"excludeGlobs":     []any{"**/*.gen.go"},
		"allowedReadGlobs": []any{"**/*.go", "go.mod"},
		"stage1MaxFiles":   0,
		"stage1MaxBundles": 2,
		"budget": map[string]any{
			"candidateTimeoutSeconds": 90,
			"totalTimeoutSeconds":     240,
		},
		"maxDiffBytes":           131072,
		"maxStepsPerReview":      8,
		"maxToolCallsTotal":      16,
		"maxReadBytesTotal":      262144,
		"maxFilesScanned":        250,
		"maxToolOutputBytes":     16384,
		"rateLimitMaxAgeSeconds": 60,
	})

	t.Setenv(EnvReviewMode, "ENFORCE")
	got, err := LoadConfig(cfg)
	if err != nil {
		t.Fatalf("LoadConfig Fehler: %v", err)
	}
	if got.Mode != ModeEnforce || !got.ModeFromEnv {
		t.Fatalf("Mode=%q ModeFromEnv=%v, erwartet enforce/true", got.Mode, got.ModeFromEnv)
	}
	if got.RecordDir != RecordDirRepo {
		t.Fatalf("RecordDir=%q, erwartet repo", got.RecordDir)
	}
	if !slices.Equal(got.Cascade, []string{"codex", "gemini-oauth", "anthropic"}) {
		t.Fatalf("Cascade=%v", got.Cascade)
	}
	trig, ok := got.Models["stage2"]
	if !ok || trig.Provider != "codex" || trig.Model != "gpt-5.4" || trig.Reasoning != "high" || trig.Body["temperature"] != 0.1 {
		t.Fatalf("Models[stage2]=%+v", trig)
	}
	if got.Vendors["custom-openai"] != "openai" || got.ModelVendors["openrouter/auto"] != "openai" {
		t.Fatalf("Vendors/ModelVendors unerwartet: %v / %v", got.Vendors, got.ModelVendors)
	}
	if !slices.Equal(got.PlanGlobs, []string{"docs/plans/**"}) ||
		!slices.Equal(got.CriticalGlobs, []string{"internal/core/**"}) ||
		!slices.Equal(got.Stage3Globs, []string{"internal/llm/**"}) ||
		!slices.Equal(got.ExcludeGlobs, []string{"**/*.gen.go"}) ||
		!slices.Equal(got.AllowedReadGlobs, []string{"**/*.go", "go.mod"}) {
		t.Fatalf("Globs unerwartet: %+v", got)
	}
	if got.Stage1MaxFiles != 0 || got.Stage1MaxBundles != 2 {
		t.Fatalf("Schwellen=(%d,%d), erwartet (0,2)", got.Stage1MaxFiles, got.Stage1MaxBundles)
	}
	if got.CandidateTimeoutSeconds != 90 || got.TotalTimeoutSeconds != 240 ||
		got.MaxDiffBytes != 131072 || got.MaxStepsPerReview != 8 ||
		got.MaxToolCallsTotal != 16 || got.MaxReadBytesTotal != 262144 ||
		got.MaxFilesScanned != 250 || got.MaxToolOutputBytes != 16384 ||
		got.RateLimitMaxAgeSeconds != 60 {
		t.Fatalf("Budgets unerwartet: %+v", got)
	}

	repoRunDir, err := got.ResolveRunDir("/tmp/repo", "s0lite", "issue-44", "run-1")
	if err != nil {
		t.Fatalf("ResolveRunDir(repo) Fehler: %v", err)
	}
	wantRepo := filepath.Join("/tmp/repo", "docs", "reviews", "issue-44", "runs", "run-1")
	if repoRunDir != wantRepo {
		t.Fatalf("ResolveRunDir(repo)=%q, erwartet %q", repoRunDir, wantRepo)
	}

	got.RecordDir = RecordDirHome
	homeRunDir, err := got.ResolveRunDir("/tmp/repo", "s0lite", "issue-44", "run-1")
	if err != nil {
		t.Fatalf("ResolveRunDir(home) Fehler: %v", err)
	}
	wantHome := filepath.Join(core.Home(), "reviews", "s0lite", "issue-44", "runs", "run-1")
	if homeRunDir != wantHome {
		t.Fatalf("ResolveRunDir(home)=%q, erwartet %q", homeRunDir, wantHome)
	}
}

func TestLoadConfigFailClosedValidation(t *testing.T) {
	cases := []struct {
		name      string
		envMode   string
		section   any
		wantInErr string
	}{
		{
			name:      "invalid-config-mode",
			section:   map[string]any{"mode": "strict"},
			wantInErr: "review.mode",
		},
		{
			name:      "empty-config-mode",
			section:   map[string]any{"mode": ""},
			wantInErr: "review.mode",
		},
		{
			name:      "invalid-env-mode",
			envMode:   "strict",
			section:   map[string]any{"mode": "assist"},
			wantInErr: EnvReviewMode,
		},
		{
			name:      "invalid-config-mode-even-with-valid-env",
			envMode:   "enforce",
			section:   map[string]any{"mode": "bogus"},
			wantInErr: "review.mode",
		},
		{
			name:      "recordDir-free-path",
			section:   map[string]any{"recordDir": "/tmp/free-reviews"},
			wantInErr: "review.recordDir",
		},
		{
			name:      "recordDir-relative-path",
			section:   map[string]any{"recordDir": "./docs/reviews"},
			wantInErr: "review.recordDir",
		},
		{
			name:      "recordDir-unknown-value",
			section:   map[string]any{"recordDir": "cloud"},
			wantInErr: "review.recordDir",
		},
		{
			name:      "recordDir-wrong-type",
			section:   map[string]any{"recordDir": 42},
			wantInErr: "review.recordDir",
		},
		{
			name:      "review-not-object",
			section:   "assist",
			wantInErr: "review: Objekt erwartet",
		},
		{
			name:      "bad-glob-planGlobs",
			section:   map[string]any{"planGlobs": []any{"docs/[unclosed"}},
			wantInErr: "review.planGlobs",
		},
		{
			name:      "empty-glob-excludeGlobs",
			section:   map[string]any{"excludeGlobs": []any{""}},
			wantInErr: "review.excludeGlobs",
		},
		{
			name:      "bad-glob-allowedReadGlobs",
			section:   map[string]any{"allowedReadGlobs": []any{"src/[bad/**"}},
			wantInErr: "review.allowedReadGlobs",
		},
		{
			name:      "wrong-type-cascade",
			section:   map[string]any{"cascade": "codex"},
			wantInErr: "review.cascade",
		},
		{
			name:      "wrong-type-cascade-elem",
			section:   map[string]any{"cascade": []any{123}},
			wantInErr: "review.cascade",
		},
		{
			name:      "wrong-type-vendors",
			section:   map[string]any{"vendors": []any{"openai"}},
			wantInErr: "review.vendors",
		},
		{
			name:      "empty-modelVendors-value",
			section:   map[string]any{"modelVendors": map[string]any{"m": ""}},
			wantInErr: "review.modelVendors",
		},
		{
			name:      "wrong-type-models-body",
			section:   map[string]any{"models": map[string]any{"t": map[string]any{"body": "not-obj"}}},
			wantInErr: "review.models.t.body",
		},
		{
			name:      "negative-stage1MaxFiles",
			section:   map[string]any{"stage1MaxFiles": -1},
			wantInErr: "review.stage1MaxFiles",
		},
		{
			name:      "negative-stage1MaxBundles",
			section:   map[string]any{"stage1MaxBundles": -2},
			wantInErr: "review.stage1MaxBundles",
		},
		{
			name:      "float-budget",
			section:   map[string]any{"candidateTimeoutSeconds": 12.5},
			wantInErr: "candidateTimeoutSeconds",
		},
		{
			name:      "zero-candidateTimeoutSeconds",
			section:   map[string]any{"candidateTimeoutSeconds": 0},
			wantInErr: "candidateTimeoutSeconds",
		},
		{
			name:      "negative-totalTimeoutSeconds",
			section:   map[string]any{"totalTimeoutSeconds": -10},
			wantInErr: "totalTimeoutSeconds",
		},
		{
			name:      "zero-maxDiffBytes",
			section:   map[string]any{"maxDiffBytes": 0},
			wantInErr: "maxDiffBytes",
		},
		{
			name:      "zero-maxStepsPerReview",
			section:   map[string]any{"maxStepsPerReview": 0},
			wantInErr: "maxStepsPerReview",
		},
		{
			name:      "zero-maxToolCallsTotal",
			section:   map[string]any{"maxToolCallsTotal": 0},
			wantInErr: "maxToolCallsTotal",
		},
		{
			name:      "zero-maxReadBytesTotal",
			section:   map[string]any{"maxReadBytesTotal": 0},
			wantInErr: "maxReadBytesTotal",
		},
		{
			name:      "zero-maxFilesScanned",
			section:   map[string]any{"maxFilesScanned": 0},
			wantInErr: "maxFilesScanned",
		},
		{
			name:      "zero-maxToolOutputBytes",
			section:   map[string]any{"maxToolOutputBytes": 0},
			wantInErr: "maxToolOutputBytes",
		},
		{
			name:      "zero-rateLimitMaxAgeSeconds",
			section:   map[string]any{"rateLimitMaxAgeSeconds": 0},
			wantInErr: "rateLimitMaxAgeSeconds",
		},
		{
			name:      "unknown-top-level-key-typo",
			section:   map[string]any{"recorddir": "/tmp/x"},
			wantInErr: "review.recorddir: unbekannter Konfigurationsschlüssel",
		},
		{
			name:      "unknown-top-level-key-glob",
			section:   map[string]any{"excludeGlob": []any{"*.tmp"}},
			wantInErr: "review.excludeGlob: unbekannter Konfigurationsschlüssel",
		},
		{
			name:      "unknown-budget-key",
			section:   map[string]any{"budget": map[string]any{"maxDiffByte": 100}},
			wantInErr: "review.budget.maxDiffByte: unbekannter Konfigurationsschlüssel",
		},
		{
			name:      "unknown-model-trigger-key",
			section:   map[string]any{"models": map[string]any{"s2": map[string]any{"provder": "codex"}}},
			wantInErr: "review.models.s2.provder: unbekannter Konfigurationsschlüssel",
		},
		{
			name:      "duplicate-budget-top-and-sub",
			section:   map[string]any{"budget": map[string]any{"maxDiffBytes": 1000}, "maxDiffBytes": 2000},
			wantInErr: "doppelte Budget-Definition",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestCoreConfig(t, tc.section)
			if tc.envMode != "" {
				t.Setenv(EnvReviewMode, tc.envMode)
			}
			_, err := LoadConfig(cfg)
			if err == nil {
				t.Fatalf("%s: erwartete Validierungsfehler, bekam nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("%s: Fehler %q enthält nicht %q", tc.name, err.Error(), tc.wantInErr)
			}
		})
	}
}

func TestResolveRunDirPathTraversalRejected(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	cfg := DefaultConfig()
	badSegments := []string{
		"",
		" ",
		".",
		"..",
		"../evil",
		"a/b",
		`a\b`,
		".hidden",
		"foo..bar",
		"bad:id",
		"bad\x00id",
		" leadingspace",
	}

	for _, bad := range badSegments {
		if _, err := cfg.ResolveRunDir(base, bad, "task-1", "run-1"); err == nil {
			t.Fatalf("ResolveRunDir(home) hätte repo-id %q ablehnen müssen", bad)
		}
		if _, err := cfg.ResolveRunDir(base, "repo-1", bad, "run-1"); err == nil {
			t.Fatalf("ResolveRunDir(home) hätte task-id %q ablehnen müssen", bad)
		}
		if _, err := cfg.ResolveRunDir(base, "repo-1", "task-1", bad); err == nil {
			t.Fatalf("ResolveRunDir(home) hätte runId %q ablehnen müssen", bad)
		}
	}

	repoCfg := DefaultConfig()
	repoCfg.RecordDir = RecordDirRepo
	for _, bad := range badSegments {
		if _, err := repoCfg.ResolveRunDir(base, "repo-1", bad, "run-1"); err == nil {
			t.Fatalf("ResolveRunDir(repo) hätte task-id %q ablehnen müssen", bad)
		}
		if _, err := repoCfg.ResolveRunDir(base, "repo-1", "task-1", bad); err == nil {
			t.Fatalf("ResolveRunDir(repo) hätte runId %q ablehnen müssen", bad)
		}
	}

	freeCfg := DefaultConfig()
	freeCfg.RecordDir = "/tmp/arbitrary"
	if _, err := freeCfg.ResolveRunDir(base, "repo-1", "task-1", "run-1"); err == nil {
		t.Fatal("ResolveRunDir hätte freien Pfad in RecordDir ablehnen müssen")
	}
}

func TestMatchGlob(t *testing.T) {
	if !gitscope.MatchGlob("docs/plans/**", "docs/plans/review-plugin.md") {
		t.Fatal("docs/plans/** muss docs/plans/review-plugin.md treffen")
	}
	if !gitscope.MatchGlob("docs/plans/**", "docs/plans/sub/deep.md") {
		t.Fatal("docs/plans/** muss verschachtelte Dateien treffen")
	}
	if gitscope.MatchGlob("docs/plans/**", "docs/reviews/a.md") {
		t.Fatal("docs/plans/** darf docs/reviews/a.md nicht treffen")
	}
	if !gitscope.MatchGlob("**/*.go", "main.go") || !gitscope.MatchGlob("**/*.go", "internal/plugins/review/git.go") {
		t.Fatal("**/*.go muss Root- und Unterverzeichnis-Go-Dateien treffen")
	}
	if !gitscope.MatchGlob("AGENTS.md", "AGENTS.md") {
		t.Fatal("AGENTS.md muss exakt passen")
	}
	if gitscope.MatchGlob("*.go", "evil.go ") {
		t.Fatal("*.go darf Dateinamen mit nachgestelltem Leerzeichen nicht treffen")
	}
}
