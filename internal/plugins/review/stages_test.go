package review

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func boolPtr(v bool) *bool {
	return &v
}

func TestEvaluateStage0NonNormativeDocsOnly(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CriticalGlobs = []string{"internal/core/**", "SECURITY.md"}
	cfg.Stage3Globs = []string{"internal/llm/**"}

	// Reine nicht-normative Dokumentation (auch über >1 Bundle) bleibt Stufe 0.
	dec, err := EvaluateStage(cfg, StageInput{
		Files: []string{"README.md", "docs/guide.md", "LICENSE"},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage0) unerwarteter Fehler: %v", err)
	}
	if dec.Stage != Stage0 || !dec.NonNormativeDocsOnly || dec.RequiresLLMReview || dec.RequiresSelfCheck {
		t.Fatalf("erwartete Stufe 0 für reine Doku, bekam %+v", dec)
	}
	if err := dec.Validate(); err != nil {
		t.Fatalf("Stage0.Validate() unerwarteter Fehler: %v", err)
	}

	// Gemischte Doku + Code darf nicht Stufe 0 sein.
	decMixed, err := EvaluateStage(cfg, StageInput{
		Files: []string{"README.md", "main.go"},
		SelfCheck: &SelfCheck{
			Command:   "go test ./...",
			ExitCode:  0,
			Timestamp: time.Now().UTC(),
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Mixed) unerwarteter Fehler: %v", err)
	}
	if decMixed.Stage != Stage1 || decMixed.NonNormativeDocsOnly {
		t.Fatalf("erwartete Stufe 1 bei Doku+Code, bekam %+v", decMixed)
	}

	// Doku-Treffer in CriticalGlobs darf nicht Stufe 0 bleiben.
	decCrit, err := EvaluateStage(cfg, StageInput{
		Files: []string{"SECURITY.md"},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(CriticalDoc) unerwarteter Fehler: %v", err)
	}
	if decCrit.Stage != Stage2 {
		t.Fatalf("erwartete Stufe 2 bei CriticalGlobs-Doku, bekam %+v", decCrit)
	}

	// Höherstufiger Trigger hebt auch reine Doku aus Stufe 0.
	decTrig, err := EvaluateStage(cfg, StageInput{
		Files: []string{"README.md"},
		SelfCheck: &SelfCheck{
			Command:   "markdownlint README.md",
			ExitCode:  0,
			Timestamp: time.Now().UTC(),
		},
		Trigger: TriggerStage1,
	})
	if err != nil {
		t.Fatalf("EvaluateStage(TriggerStage1) unerwarteter Fehler: %v", err)
	}
	if decTrig.Stage != Stage1 {
		t.Fatalf("erwartete Stufe 1 bei Trigger stage1, bekam %+v", decTrig)
	}

	// Normative Dateien wie CLAUDE.md sind keine nicht-normative Doku.
	decNorm, err := EvaluateStage(cfg, StageInput{
		Files: []string{"CLAUDE.md"},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(CLAUDE.md) unerwarteter Fehler: %v", err)
	}
	if decNorm.Stage != Stage1 {
		t.Fatalf("erwartete Stufe 1 für normative CLAUDE.md, bekam %+v", decNorm)
	}
}

func TestEvaluateStage1ThresholdsAndMandatorySelfCheck(t *testing.T) {
	cfg := DefaultConfig()
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)

	// Genau 5 Dateien in 1 Bundle -> Stufe 1.
	files := []string{
		"internal/a/1.go",
		"internal/a/2.go",
		"internal/a/3.go",
		"internal/a/4.go",
		"internal/a/5.go",
	}
	decOK, err := EvaluateStage(cfg, StageInput{
		Files: files,
		SelfCheck: &SelfCheck{
			Command:   "go test ./internal/a/...",
			ExitCode:  0,
			Timestamp: now,
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage1 OK) Fehler: %v", err)
	}
	if decOK.Stage != Stage1 || !decOK.RequiresSelfCheck || !decOK.SelfCheckValid {
		t.Fatalf("erwartete gültige Stufe 1, bekam %+v", decOK)
	}
	if err := decOK.Validate(); err != nil {
		t.Fatalf("Stage1 Validate() unerwarteter Fehler: %v", err)
	}

	// Fail-closed bei fehlendem oder unvollständigem selfCheck.
	badChecks := []struct {
		name string
		sc   *SelfCheck
	}{
		{name: "nil", sc: nil},
		{name: "empty-command", sc: &SelfCheck{Command: "   ", ExitCode: 0, Timestamp: now}},
		{name: "nonzero-exit", sc: &SelfCheck{Command: "go test ./...", ExitCode: 1, Timestamp: now}},
		{name: "zero-timestamp", sc: &SelfCheck{Command: "go test ./...", ExitCode: 0}},
	}
	for _, tc := range badChecks {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := EvaluateStage(cfg, StageInput{
				Files:     []string{"internal/a/1.go"},
				SelfCheck: tc.sc,
			})
			if err != nil {
				t.Fatalf("EvaluateStage(%s) unerwarteter Fehler: %v", tc.name, err)
			}
			if dec.Stage != Stage1 || dec.SelfCheckValid {
				t.Fatalf("%s: erwartete Stage1 mit SelfCheckValid=false, bekam %+v", tc.name, dec)
			}
			if err := dec.Validate(); err == nil {
				t.Fatalf("%s: Validate() hätte fail-closed fehlschlagen müssen", tc.name)
			}
		})
	}
}

func TestEvaluateStage2EscalationsPlanGlobsAndSameVendorException(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CriticalGlobs = []string{"internal/core/**"}

	// > 5 Dateien in 1 Bundle -> Stufe 2 (bounded-standard).
	decFiles, err := EvaluateStage(cfg, StageInput{
		Files: []string{
			"internal/a/1.go",
			"internal/a/2.go",
			"internal/a/3.go",
			"internal/a/4.go",
			"internal/a/5.go",
			"internal/a/6.go",
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(>5 files) Fehler: %v", err)
	}
	if decFiles.Stage != Stage2 || decFiles.EffectiveTrigger != TriggerBoundedStandard {
		t.Fatalf("erwartete Stufe 2 (bounded-standard), bekam %+v", decFiles)
	}

	// > 1 Bundle bei <= 5 Dateien -> Stufe 2 (cross-component).
	decBundles, err := EvaluateStage(cfg, StageInput{
		Files: []string{"pkg1/a.go", "pkg2/b.go"},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(>1 bundle) Fehler: %v", err)
	}
	if decBundles.Stage != Stage2 || decBundles.BundleCount != 2 || decBundles.EffectiveTrigger != TriggerCrossComponent {
		t.Fatalf("erwartete Stufe 2 (cross-component), bekam %+v", decBundles)
	}

	// CriticalGlobs-Treffer bei kleiner Änderung -> Stufe 2.
	decCritical, err := EvaluateStage(cfg, StageInput{
		Files: []string{"internal/core/hooks.go"},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(criticalGlobs) Fehler: %v", err)
	}
	if decCritical.Stage != Stage2 || !slices.Equal(decCritical.MatchedCriticalPaths, []string{"internal/core/hooks.go"}) {
		t.Fatalf("erwartete Stufe 2 bei CriticalGlobs, bekam %+v", decCritical)
	}

	// PlanGlobs-Treffer erzwingen mindestens Stufe 2; bei mehreren Optionen -> multipath.
	for _, planPath := range []string{"docs/plans/new-feature.md", "docs/specs/api.md", "docs/architecture/overview.md", "AGENTS.md"} {
		decSingle, err := EvaluateStage(cfg, StageInput{
			Files: []string{planPath},
		})
		if err != nil {
			t.Fatalf("EvaluateStage(plan=%s) Fehler: %v", planPath, err)
		}
		if decSingle.Stage != Stage2 {
			t.Fatalf("PlanGlobs %s muss Stufe 2 erzwingen, bekam %+v", planPath, decSingle)
		}

		decMulti, err := EvaluateStage(cfg, StageInput{
			Files:           []string{planPath},
			MultipleOptions: true,
		})
		if err != nil {
			t.Fatalf("EvaluateStage(plan-multi=%s) Fehler: %v", planPath, err)
		}
		if decMulti.Stage != Stage2 || decMulti.EffectiveTrigger != TriggerMultipath {
			t.Fatalf("PlanGlobs %s mit mehreren Optionen muss multipath setzen, bekam %+v", planPath, decMulti)
		}
	}

	// Explizite Stage-2-Trigger + reguläres allowSameVendorDifferentModel.
	for _, trig := range []string{TriggerBoundedStandard, TriggerCrossComponent, TriggerMultipath} {
		decTrig, err := EvaluateStage(cfg, StageInput{
			Files:                         []string{"internal/a/1.go"},
			Trigger:                       trig,
			AllowSameVendorDifferentModel: true,
		})
		if err != nil {
			t.Fatalf("EvaluateStage(trig=%s) Fehler: %v", trig, err)
		}
		if decTrig.Stage != Stage2 || decTrig.EffectiveTrigger != trig || !decTrig.SameVendorDifferentModelAllowed || !decTrig.SameVendorDifferentModelActive {
			t.Fatalf("Stage2 Trigger %s unerwartet: %+v", trig, decTrig)
		}
		if err := decTrig.Validate(); err != nil {
			t.Fatalf("Stage2 Validate(%s) unerwarteter Fehler: %v", trig, err)
		}
	}
}

func TestEvaluateStage3SignalsApprovalAndOverrides(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Stage3Globs = []string{"internal/llm/**"}

	// Stage3Globs-Treffer ohne userApproval und ohne Signale -> fail-closed + Zweitreviewer.
	decMissing, err := EvaluateStage(cfg, StageInput{
		Files: []string{"internal/llm/client.go"},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage3 missing) Fehler: %v", err)
	}
	if decMissing.Stage != Stage3 || !decMissing.RequiresUserApproval || decMissing.UserApprovalValid || !decMissing.SecondReviewerRequired {
		t.Fatalf("erwartete Stufe 3 mit Pflicht-Approval & Zweitreviewer, bekam %+v", decMissing)
	}
	if err := decMissing.Validate(); err == nil {
		t.Fatal("Stage3 ohne userApproval/Signale hätte fehlschlagen müssen")
	}

	// Fehlende/nil Signale gelten als false und erzwingen zweiten unabhängigen Reviewer.
	partialSignals := []*ReviewSignals{
		nil,
		{ContradictionResolved: nil, ProviderIndependent: boolPtr(true), CoreAssumptionsVerified: boolPtr(true)},
		{ContradictionResolved: boolPtr(true), ProviderIndependent: nil, CoreAssumptionsVerified: boolPtr(true)},
		{ContradictionResolved: boolPtr(true), ProviderIndependent: boolPtr(true), CoreAssumptionsVerified: nil},
		{ContradictionResolved: boolPtr(false), ProviderIndependent: boolPtr(true), CoreAssumptionsVerified: boolPtr(true)},
	}
	for i, sig := range partialSignals {
		dec, err := EvaluateStage(cfg, StageInput{
			Files:        []string{"internal/a/1.go"},
			Trigger:      TriggerStage3,
			UserApproval: &UserApproval{Approved: true},
			Signals:      sig,
		})
		if err != nil {
			t.Fatalf("case %d: unerwarteter Fehler: %v", i, err)
		}
		if dec.Stage != Stage3 || !dec.SecondReviewerRequired {
			t.Fatalf("case %d: fehlendes/negatives Signal muss Zweitreviewer erzwingen: %+v", i, dec)
		}
		if err := dec.Validate(); err == nil {
			t.Fatalf("case %d: Validate() hätte ohne bestätigten Zweitreviewer fehlschlagen müssen", i)
		}

		// Mit bestätigtem zweiten unabhängigen Reviewer ist die Gate-Prüfung erfüllt.
		decVerified, err := EvaluateStage(cfg, StageInput{
			Files:                  []string{"internal/a/1.go"},
			Trigger:                TriggerStage3,
			UserApproval:           &UserApproval{Approved: true},
			Signals:                sig,
			SecondReviewerVerified: true,
		})
		if err != nil {
			t.Fatalf("case %d verified: Fehler: %v", i, err)
		}
		if err := decVerified.Validate(); err != nil {
			t.Fatalf("case %d verified: Validate() unerwarteter Fehler: %v", i, err)
		}
	}

	// Alle drei Signale == true + userApproval -> kein Zweitreviewer nötig.
	decAllTrue, err := EvaluateStage(cfg, StageInput{
		Files:        []string{"internal/llm/client.go"},
		UserApproval: &UserApproval{Approved: true},
		Signals: &ReviewSignals{
			ContradictionResolved:   boolPtr(true),
			ProviderIndependent:     boolPtr(true),
			CoreAssumptionsVerified: boolPtr(true),
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage3 all true) Fehler: %v", err)
	}
	if decAllTrue.SecondReviewerRequired {
		t.Fatalf("bei allen drei true-Signalen darf kein Zweitreviewer erzwungen werden: %+v", decAllTrue)
	}
	if err := decAllTrue.Validate(); err != nil {
		t.Fatalf("Stage3 all-true Validate() Fehler: %v", err)
	}

	// Stufe-3-Ausnahme: allowSameVendorDifferentModel ohne overrideReason hebt providerIndependent: false NICHT auf.
	decNoOverrideReason, err := EvaluateStage(cfg, StageInput{
		Files:                         []string{"internal/llm/client.go"},
		UserApproval:                  &UserApproval{Approved: true, OverrideReason: "   "},
		AllowSameVendorDifferentModel: true,
		Signals: &ReviewSignals{
			ContradictionResolved:   boolPtr(true),
			ProviderIndependent:     boolPtr(false),
			CoreAssumptionsVerified: boolPtr(true),
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage3 no overrideReason) Fehler: %v", err)
	}
	if decNoOverrideReason.SameVendorDifferentModelAllowed || decNoOverrideReason.SameVendorDifferentModelActive || !decNoOverrideReason.SecondReviewerRequired {
		t.Fatalf("ohne overrideReason darf providerIndependent: false nicht aufgehoben werden: %+v", decNoOverrideReason)
	}
	if err := decNoOverrideReason.Validate(); err == nil {
		t.Fatal("Validate() hätte ohne overrideReason fehlschlagen müssen")
	}

	// Mit expliziter userApproval + nicht-leerem overrideReason greift die Ausnahme für providerIndependent: false.
	decWithOverrideReason, err := EvaluateStage(cfg, StageInput{
		Files: []string{"internal/llm/client.go"},
		UserApproval: &UserApproval{
			Approved:       true,
			OverrideReason: "Alle anderen Provider erschöpft, abweichendes Modell freigegeben",
		},
		AllowSameVendorDifferentModel: true,
		Signals: &ReviewSignals{
			ContradictionResolved:   boolPtr(true),
			ProviderIndependent:     boolPtr(false),
			CoreAssumptionsVerified: boolPtr(true),
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage3 with overrideReason) Fehler: %v", err)
	}
	if !decWithOverrideReason.SameVendorDifferentModelAllowed || !decWithOverrideReason.SameVendorDifferentModelActive || !decWithOverrideReason.EffectiveProviderIndependent || decWithOverrideReason.SecondReviewerRequired {
		t.Fatalf("mit overrideReason muss providerIndependent-Ausnahme greifen: %+v", decWithOverrideReason)
	}
	if err := decWithOverrideReason.Validate(); err != nil {
		t.Fatalf("Stage3 mit overrideReason Validate() Fehler: %v", err)
	}

	// Trotz overrideReason erzwingt ein fehlendes anderes Signal weiterhin den Zweitreviewer.
	decOverrideOtherFalse, err := EvaluateStage(cfg, StageInput{
		Files: []string{"internal/llm/client.go"},
		UserApproval: &UserApproval{
			Approved:       true,
			OverrideReason: "begründeter Override",
		},
		AllowSameVendorDifferentModel: true,
		Signals: &ReviewSignals{
			ContradictionResolved:   boolPtr(false),
			ProviderIndependent:     boolPtr(false),
			CoreAssumptionsVerified: boolPtr(true),
		},
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Stage3 override+other false) Fehler: %v", err)
	}
	if !decOverrideOtherFalse.SecondReviewerRequired {
		t.Fatalf("anderes negatives Signal muss trotz overrideReason Zweitreviewer erzwingen: %+v", decOverrideOtherFalse)
	}
}

func TestAggregateVerdictsDeterministicAndFailClosed(t *testing.T) {
	validCases := []struct {
		verdicts []string
		want     string
	}{
		{[]string{"erfuellt"}, VerdictErfuellt},
		{[]string{"erfuellt", "erfuellt"}, VerdictErfuellt},
		{[]string{"erfuellt", "offen"}, VerdictOffen},
		{[]string{"offen", "erfuellt"}, VerdictOffen},
		{[]string{"offen", "offen"}, VerdictOffen},
		{[]string{"erfuellt", "gestoppt"}, VerdictGestoppt},
		{[]string{"gestoppt", "erfuellt"}, VerdictGestoppt},
		{[]string{"offen", "gestoppt"}, VerdictGestoppt},
		{[]string{"gestoppt", "offen"}, VerdictGestoppt},
		{[]string{"  OFFEN ", "ErFuElLt"}, VerdictOffen},
	}

	for _, tc := range validCases {
		got, err := AggregateVerdicts(tc.verdicts...)
		if err != nil {
			t.Fatalf("AggregateVerdicts(%v) unerwarteter Fehler: %v", tc.verdicts, err)
		}
		if got != tc.want {
			t.Fatalf("AggregateVerdicts(%v)=%q, erwartet %q", tc.verdicts, got, tc.want)
		}
	}

	invalidCases := [][]string{
		nil,
		{""},
		{"erfuellt", "unknown"},
		{"gestoppt", "passed"},
		{"erfüllt", "erfuellt"},
	}
	for _, verdicts := range invalidCases {
		got, err := AggregateVerdicts(verdicts...)
		if err == nil {
			t.Fatalf("AggregateVerdicts(%v) hätte fail-closed Fehler liefern müssen", verdicts)
		}
		if got != VerdictGestoppt {
			t.Fatalf("AggregateVerdicts(%v) bei Fehler muss fail-closed %q liefern, bekam %q", verdicts, VerdictGestoppt, got)
		}
	}
}

func TestEvaluateStageInvalidInputsFailClosed(t *testing.T) {
	cfg := DefaultConfig()
	if _, err := EvaluateStage(cfg, StageInput{Trigger: "unknown-trigger"}); err == nil {
		t.Fatal("unbekannter Trigger muss Fehler liefern")
	}

	badCfg := DefaultConfig()
	badCfg.Stage1MaxFiles = -1
	if _, err := EvaluateStage(badCfg, StageInput{}); err == nil {
		t.Fatal("negatives Stage1MaxFiles muss Fehler liefern")
	}

	badGlobCfg := DefaultConfig()
	badGlobCfg.Stage3Globs = []string{"[unclosed"}
	if _, err := EvaluateStage(badGlobCfg, StageInput{}); err == nil {
		t.Fatal("ungültiges Stage3-Glob muss Fehler liefern")
	}

	// Über Manifest übergebene Pfade werden ebenfalls erkannt.
	dec, err := EvaluateStage(DefaultConfig(), StageInput{
		Manifest: []ManifestEntry{
			{Path: "docs/plans/roadmap.md", Status: "M"},
		},
		OptionsCount: 2,
	})
	if err != nil {
		t.Fatalf("EvaluateStage(Manifest) unerwarteter Fehler: %v", err)
	}
	if dec.Stage != Stage2 || dec.EffectiveTrigger != TriggerMultipath || !strings.Contains(strings.Join(dec.Reasons, " "), "planGlobs") {
		t.Fatalf("Manifest-Plan-Erkennung unerwartet: %+v", dec)
	}
}
