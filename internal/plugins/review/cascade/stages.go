package cascade

import (
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"path"
	"slices"
	"strings"
	"time"
)

// Stage beschreibt die verbindliche Review-Stufe (0–3).
type Stage int

const (
	// Stage0 kennzeichnet reine nicht-normative Dokumentation ohne Risiko- oder Plan-Globs.
	Stage0 Stage = 0
	// Stage1 kennzeichnet kleine Änderungen mit Pflicht-Self-Check.
	Stage1 Stage = 1
	// Stage2 kennzeichnet Standard-Reviews mit mindestens einem unabhängigen Reviewer.
	Stage2 Stage = 2
	// Stage3 kennzeichnet kritische Änderungen mit Freigabe und Zweitreviewer-Signalen.
	Stage3 Stage = 3
)

// Valid meldet, ob die Stufe im zulässigen Bereich 0–3 liegt.
func (s Stage) Valid() bool {
	return s >= Stage0 && s <= Stage3
}

// String liefert die kanonische Textdarstellung der Review-Stufe.
func (s Stage) String() string {
	switch s {
	case Stage0:
		return "stage0"
	case Stage1:
		return "stage1"
	case Stage2:
		return "stage2"
	case Stage3:
		return "stage3"
	default:
		return fmt.Sprintf("stage(%d)", int(s))
	}
}

// Kanonische Trigger-Namen für den Stufen-Entscheidungsautomaten.
const (
	TriggerAuto            = ""
	TriggerStage0          = "stage0"
	TriggerStage1          = "stage1"
	TriggerStage2          = "stage2"
	TriggerBoundedStandard = "bounded-standard"
	TriggerCrossComponent  = "cross-component"
	TriggerMultipath       = "multipath"
	TriggerStage3          = "stage3"
)

// Kanonische Gesamturteile für die deterministische Urteilsaggregation.
const (
	VerdictErfuellt = "erfuellt"
	VerdictOffen    = "offen"
	VerdictGestoppt = "gestoppt"
)

// SelfCheck dokumentiert den verpflichtenden Selbsttest für Stufe-1-Nachweise.
type SelfCheck struct {
	Command   string    `json:"command"`
	ExitCode  int       `json:"exitCode"`
	Timestamp time.Time `json:"timestamp"`
}

// validateSelfCheck prüft fail-closed, ob ein Stufe-1-Self-Check vollständig und erfolgreich ist.
func validateSelfCheck(sc *SelfCheck) error {
	if sc == nil {
		return errors.New("Stufe 1 erfordert einen vollständigen selfCheck")
	}
	if strings.TrimSpace(sc.Command) == "" {
		return errors.New("selfCheck.command darf in Stufe 1 nicht leer sein")
	}
	if sc.ExitCode != 0 {
		return fmt.Errorf("selfCheck.exitCode ist %d (Stufe 1 erfordert 0)", sc.ExitCode)
	}
	if sc.Timestamp.IsZero() {
		return errors.New("selfCheck.timestamp muss in Stufe 1 gesetzt sein")
	}
	return nil
}

// ReviewSignals enthält die drei Zweitreviewer-Signale für Stufe 3.
// Fehlende bzw. nil-Signale gelten fail-closed als false.
type ReviewSignals struct {
	ContradictionResolved   *bool `json:"contradictionResolved,omitempty"`
	ProviderIndependent     *bool `json:"providerIndependent,omitempty"`
	CoreAssumptionsVerified *bool `json:"coreAssumptionsVerified,omitempty"`
}

// NormalizedReviewSignals stellt alle drei Stufe-3-Signale als boolesche Werte bereit.
type NormalizedReviewSignals struct {
	ContradictionResolved   bool `json:"contradictionResolved"`
	ProviderIndependent     bool `json:"providerIndependent"`
	CoreAssumptionsVerified bool `json:"coreAssumptionsVerified"`
}

func boolPtrValue(v *bool) bool {
	return v != nil && *v
}

// NormalizeSignals überführt ReviewSignals fail-closed in boolesche Werte (nil -> false).
func NormalizeSignals(s *ReviewSignals) NormalizedReviewSignals {
	if s == nil {
		return NormalizedReviewSignals{}
	}
	return NormalizedReviewSignals{
		ContradictionResolved:   boolPtrValue(s.ContradictionResolved),
		ProviderIndependent:     boolPtrValue(s.ProviderIndependent),
		CoreAssumptionsVerified: boolPtrValue(s.CoreAssumptionsVerified),
	}
}

// UserApproval beschreibt eine explizite Benutzerfreigabe (inkl. optionalem Override-Grund in Stufe 3).
type UserApproval struct {
	Approved       bool      `json:"approved"`
	ApprovedBy     string    `json:"approvedBy,omitempty"`
	ApprovedAt     time.Time `json:"approvedAt"`
	RunID          string    `json:"runId,omitempty"`
	RecordSHA256   string    `json:"recordSha256,omitempty"`
	OverrideReason string    `json:"overrideReason,omitempty"`
}

// IsApproved meldet, ob eine explizite Benutzerfreigabe vorliegt.
func (u *UserApproval) IsApproved() bool {
	return u != nil && u.Approved
}

// HasOverrideReason meldet, ob eine explizite Benutzerfreigabe mit nicht-leerem Override-Grund vorliegt.
func (u *UserApproval) HasOverrideReason() bool {
	return u.IsApproved() && strings.TrimSpace(u.OverrideReason) != ""
}

// StageInput bündelt alle Eingaben für den Stufen-Entscheidungsautomaten (Stufen 0–3).
type StageInput struct {
	Files                         []string                 `json:"files,omitempty"`
	Manifest                      []gitscope.ManifestEntry `json:"manifest,omitempty"`
	Bundles                       []gitscope.Bundle        `json:"bundles,omitempty"`
	BundleCount                   int                      `json:"bundleCount,omitempty"`
	Trigger                       string                   `json:"trigger,omitempty"`
	MultipleOptions               bool                     `json:"multipleOptions,omitempty"`
	OptionsCount                  int                      `json:"optionsCount,omitempty"`
	SelfCheck                     *SelfCheck               `json:"selfCheck,omitempty"`
	UserApproval                  *UserApproval            `json:"userApproval,omitempty"`
	Signals                       *ReviewSignals           `json:"signals,omitempty"`
	AllowSameVendorDifferentModel bool                     `json:"allowSameVendorDifferentModel,omitempty"`
	SecondReviewerVerified        bool                     `json:"secondReviewerVerified,omitempty"`
}

// StageDecision beschreibt das deterministische Ergebnis des Entscheidungsautomaten.
type StageDecision struct {
	Stage                           Stage                   `json:"stage"`
	EffectiveTrigger                string                  `json:"effectiveTrigger,omitempty"`
	FileCount                       int                     `json:"fileCount"`
	BundleCount                     int                     `json:"bundleCount"`
	NonNormativeDocsOnly            bool                    `json:"nonNormativeDocsOnly"`
	MatchedPlanPaths                []string                `json:"matchedPlanPaths,omitempty"`
	MatchedCriticalPaths            []string                `json:"matchedCriticalPaths,omitempty"`
	MatchedStage3Paths              []string                `json:"matchedStage3Paths,omitempty"`
	RequiresLLMReview               bool                    `json:"requiresLlmReview"`
	RequiresSelfCheck               bool                    `json:"requiresSelfCheck"`
	SelfCheckValid                  bool                    `json:"selfCheckValid"`
	RequiresUserApproval            bool                    `json:"requiresUserApproval"`
	UserApprovalValid               bool                    `json:"userApprovalValid"`
	Signals                         NormalizedReviewSignals `json:"signals"`
	SameVendorDifferentModelAllowed bool                    `json:"sameVendorDifferentModelAllowed"`
	SameVendorDifferentModelActive  bool                    `json:"sameVendorDifferentModelActive"`
	OverrideReasonPresent           bool                    `json:"overrideReasonPresent"`
	EffectiveProviderIndependent    bool                    `json:"effectiveProviderIndependent"`
	SecondReviewerRequired          bool                    `json:"secondReviewerRequired"`
	SecondReviewerVerified          bool                    `json:"secondReviewerVerified"`
	Reasons                         []string                `json:"reasons,omitempty"`
	Violations                      []string                `json:"violations,omitempty"`
}

// Validate prüft fail-closed, ob alle Pflichtanforderungen der ermittelten Stufe erfüllt sind.
func (d StageDecision) Validate() error {
	if !d.Stage.Valid() {
		return fmt.Errorf("ungültige Review-Stufe %d", int(d.Stage))
	}
	if len(d.Violations) > 0 {
		return errors.New(strings.Join(d.Violations, "; "))
	}
	return nil
}

// EvaluateStage wertet Dateipfade, Bundles, Globs und Trigger gemäß der Stufenlogik 0–3 aus.
//
// Stufe 0 greift nur, wenn alle Pfade als nicht-normative Dokumentation erkannt werden
// (siehe isNonNormativeDocPath) und kein Treffer in PlanGlobs, CriticalGlobs oder Stage3Globs
// sowie kein höherstufiger Trigger vorliegt. Projektspezifische normative Dokumente außerhalb
// der eingebauten Ausschlussliste (z. B. CONTRIBUTING.md oder SECURITY.md) werden gezielt
// über Config.PlanGlobs, Config.CriticalGlobs oder Config.Stage3Globs eskaliert.
func EvaluateStage(cfg Config, input StageInput) (StageDecision, error) {
	if err := validateStageConfig(cfg); err != nil {
		return StageDecision{}, err
	}
	if input.BundleCount < 0 {
		return StageDecision{}, fmt.Errorf("bundleCount %d darf nicht negativ sein", input.BundleCount)
	}
	if input.OptionsCount < 0 {
		return StageDecision{}, fmt.Errorf("optionsCount %d darf nicht negativ sein", input.OptionsCount)
	}

	rawTrigger, err := normalizeStageTrigger(input.Trigger)
	if err != nil {
		return StageDecision{}, err
	}

	paths := collectStagePaths(input.Files, input.Manifest)
	fileCount := len(paths)
	bundleCount := resolveStageBundleCount(paths, input.Bundles, input.BundleCount)
	nonNormativeOnly := fileCount > 0 && allNonNormativeDocs(paths)
	multipleOptions := input.MultipleOptions || input.OptionsCount > 1

	matchedPlan := matchGlobsForPaths(cfg.PlanGlobs, paths)
	matchedCritical := matchGlobsForPaths(cfg.CriticalGlobs, paths)
	matchedStage3 := matchGlobsForPaths(cfg.Stage3Globs, paths)

	dec := StageDecision{
		FileCount:              fileCount,
		BundleCount:            bundleCount,
		NonNormativeDocsOnly:   nonNormativeOnly,
		MatchedPlanPaths:       matchedPlan,
		MatchedCriticalPaths:   matchedCritical,
		MatchedStage3Paths:     matchedStage3,
		Signals:                NormalizeSignals(input.Signals),
		SecondReviewerVerified: input.SecondReviewerVerified,
	}

	var reasons []string
	switch {
	case len(matchedStage3) > 0 || rawTrigger == TriggerStage3:
		dec.Stage = Stage3
		dec.EffectiveTrigger = TriggerStage3
		if len(matchedStage3) > 0 {
			reasons = append(reasons, fmt.Sprintf("stage3Globs-Treffer (%d)", len(matchedStage3)))
		}
		if rawTrigger == TriggerStage3 {
			reasons = append(reasons, "Trigger stage3")
		}

	case len(matchedPlan) > 0 || len(matchedCritical) > 0 || isStage2Trigger(rawTrigger):
		dec.Stage = Stage2
		if len(matchedPlan) > 0 {
			reasons = append(reasons, fmt.Sprintf("planGlobs-Treffer (%d)", len(matchedPlan)))
		}
		if len(matchedCritical) > 0 {
			reasons = append(reasons, fmt.Sprintf("criticalGlobs-Treffer (%d)", len(matchedCritical)))
		}
		if isStage2Trigger(rawTrigger) {
			reasons = append(reasons, "Trigger "+rawTrigger)
		}
		dec.EffectiveTrigger = resolveStage2EffectiveTrigger(rawTrigger, len(matchedPlan) > 0, multipleOptions, bundleCount)

	case nonNormativeOnly && rawTrigger != TriggerStage1:
		dec.Stage = Stage0
		dec.EffectiveTrigger = TriggerStage0
		reasons = append(reasons, "rein nicht-normative Dokumentation ohne Risiko- oder Plan-Globs")

	case fileCount > cfg.Stage1MaxFiles || bundleCount > cfg.Stage1MaxBundles:
		dec.Stage = Stage2
		if fileCount > cfg.Stage1MaxFiles {
			reasons = append(reasons, fmt.Sprintf("Dateianzahl %d > stage1MaxFiles (%d)", fileCount, cfg.Stage1MaxFiles))
		}
		if bundleCount > cfg.Stage1MaxBundles {
			reasons = append(reasons, fmt.Sprintf("Bundle-Anzahl %d > stage1MaxBundles (%d)", bundleCount, cfg.Stage1MaxBundles))
		}
		dec.EffectiveTrigger = resolveStage2EffectiveTrigger(rawTrigger, false, multipleOptions, bundleCount)

	default:
		dec.Stage = Stage1
		dec.EffectiveTrigger = TriggerStage1
		reasons = append(reasons, fmt.Sprintf("kleine Änderung (Dateien=%d <= %d, Bundles=%d <= %d)", fileCount, cfg.Stage1MaxFiles, bundleCount, cfg.Stage1MaxBundles))
	}

	dec.Reasons = reasons
	applyStageObligations(&dec, input)
	return dec, nil
}

func applyStageObligations(dec *StageDecision, input StageInput) {
	switch dec.Stage {
	case Stage0:
		dec.RequiresLLMReview = false
		dec.RequiresSelfCheck = false
		dec.RequiresUserApproval = false
		dec.SecondReviewerRequired = false

	case Stage1:
		dec.RequiresLLMReview = false
		dec.RequiresSelfCheck = true
		if err := validateSelfCheck(input.SelfCheck); err != nil {
			dec.SelfCheckValid = false
			dec.Violations = append(dec.Violations, err.Error())
		} else {
			dec.SelfCheckValid = true
		}

	case Stage2:
		dec.RequiresLLMReview = true
		dec.SameVendorDifferentModelAllowed = true
		dec.SameVendorDifferentModelActive = input.AllowSameVendorDifferentModel
		dec.EffectiveProviderIndependent = dec.Signals.ProviderIndependent

	case Stage3:
		dec.RequiresLLMReview = true
		dec.RequiresUserApproval = true
		dec.UserApprovalValid = input.UserApproval.IsApproved()
		dec.OverrideReasonPresent = input.UserApproval.HasOverrideReason()
		dec.SameVendorDifferentModelAllowed = dec.OverrideReasonPresent
		dec.SameVendorDifferentModelActive = input.AllowSameVendorDifferentModel && dec.OverrideReasonPresent
		dec.EffectiveProviderIndependent = dec.Signals.ProviderIndependent || dec.SameVendorDifferentModelActive

		if !dec.Signals.ContradictionResolved || !dec.EffectiveProviderIndependent || !dec.Signals.CoreAssumptionsVerified {
			dec.SecondReviewerRequired = true
		}

		if !dec.UserApprovalValid {
			dec.Violations = append(dec.Violations, "Stufe 3 erfordert eine explizite userApproval")
		}
		if dec.SecondReviewerRequired && !input.SecondReviewerVerified {
			dec.Violations = append(dec.Violations, "Stufe 3 erzwingt einen zweiten unabhängigen Reviewer aufgrund fehlender oder negativer Signale")
		}
	}
}

func validateStageConfig(cfg Config) error {
	if cfg.Stage1MaxFiles < 0 {
		return fmt.Errorf("review.stage1MaxFiles: negative Schwelle %d unzulässig", cfg.Stage1MaxFiles)
	}
	if cfg.Stage1MaxBundles < 0 {
		return fmt.Errorf("review.stage1MaxBundles: negative Schwelle %d unzulässig", cfg.Stage1MaxBundles)
	}
	var errs []string
	validateGlobSlice("review.planGlobs", cfg.PlanGlobs, &errs)
	validateGlobSlice("review.criticalGlobs", cfg.CriticalGlobs, &errs)
	validateGlobSlice("review.stage3Globs", cfg.Stage3Globs, &errs)
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func normalizeStageTrigger(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "", "auto":
		return TriggerAuto, nil
	case TriggerStage0:
		return TriggerStage0, nil
	case TriggerStage1:
		return TriggerStage1, nil
	case TriggerStage2:
		return TriggerStage2, nil
	case TriggerBoundedStandard:
		return TriggerBoundedStandard, nil
	case TriggerCrossComponent:
		return TriggerCrossComponent, nil
	case TriggerMultipath:
		return TriggerMultipath, nil
	case TriggerStage3:
		return TriggerStage3, nil
	default:
		return "", fmt.Errorf("unbekannter Review-Trigger %q", raw)
	}
}

func isStage2Trigger(trigger string) bool {
	switch trigger {
	case TriggerStage2, TriggerBoundedStandard, TriggerCrossComponent, TriggerMultipath:
		return true
	default:
		return false
	}
}

func resolveStage2EffectiveTrigger(rawTrigger string, planMatched, multipleOptions bool, bundleCount int) string {
	if planMatched && multipleOptions {
		return TriggerMultipath
	}
	switch rawTrigger {
	case TriggerMultipath, TriggerCrossComponent, TriggerBoundedStandard:
		return rawTrigger
	}
	if bundleCount > 1 {
		return TriggerCrossComponent
	}
	return TriggerBoundedStandard
}

func collectStagePaths(files []string, manifest []gitscope.ManifestEntry) []string {
	seen := make(map[string]struct{}, len(files)+len(manifest))
	var out []string
	addPath := func(raw string) {
		norm := gitscope.NormalizeRepoPath(raw)
		if norm == "" {
			return
		}
		if _, dup := seen[norm]; dup {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, f := range files {
		addPath(f)
	}
	for _, entry := range manifest {
		addPath(entry.Path)
	}
	return out
}

func resolveStageBundleCount(paths []string, bundles []gitscope.Bundle, explicitCount int) int {
	if len(bundles) > 0 {
		if explicitCount > len(bundles) {
			return explicitCount
		}
		return len(bundles)
	}
	if explicitCount > 0 {
		return explicitCount
	}
	if len(paths) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		seen[gitscope.TopLevelBundle(p)] = struct{}{}
	}
	return len(seen)
}

func matchGlobsForPaths(patterns, paths []string) []string {
	if len(patterns) == 0 || len(paths) == 0 {
		return nil
	}
	var matched []string
	for _, p := range paths {
		if gitscope.MatchAnyGlob(patterns, p) {
			matched = append(matched, p)
		}
	}
	return matched
}

func allNonNormativeDocs(paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !isNonNormativeDocPath(p) {
			return false
		}
	}
	return true
}

// isNonNormativeDocPath klassifiziert Pfade für die Stufe-0-Erkennung.
// Standardmäßig gelten reine Dokumentationsendungen (.md, .markdown, .txt, .rst, .adoc, .asciidoc)
// sowie übliche Projekt-Textdateien ohne Endung (README, CHANGELOG, LICENSE usw.) als nicht-normativ,
// während bekannte Regel-/Governance-Dateien (AGENTS.md, CLAUDE.md, GEMINI.md, COPILOT.md,
// RULES.md, CODEOWNERS) fest ausgeschlossen sind und nie in Stufe 0 fallen.
// Weitere projektspezifische normative Dokumente (z. B. CONTRIBUTING.md, SECURITY.md) werden
// über Config.PlanGlobs, Config.CriticalGlobs oder Config.Stage3Globs aus Stufe 0 ausgeschlossen.
func isNonNormativeDocPath(p string) bool {
	norm := gitscope.NormalizeRepoPath(p)
	if norm == "" {
		return false
	}
	base := path.Base(norm)
	lowerBase := strings.ToLower(base)

	switch lowerBase {
	case "agents.md", "claude.md", "gemini.md", "copilot.md", "rules.md", "codeowners":
		return false
	}

	ext := strings.ToLower(path.Ext(lowerBase))
	switch ext {
	case ".md", ".markdown", ".txt", ".rst", ".adoc", ".asciidoc":
		return true
	case "":
		switch lowerBase {
		case "readme", "changelog", "changes", "history", "authors", "contributors", "license", "copying", "notice":
			return true
		}
	}
	return false
}

// AggregateVerdicts aggregiert mehrere Reviewer-Urteile deterministisch zum strengeren Urteil
// gemäß gestoppt > offen > erfuellt (fail-closed bei leeren oder unbekannten Werten).
func AggregateVerdicts(verdicts ...string) (string, error) {
	if len(verdicts) == 0 {
		return VerdictGestoppt, errors.New("mindestens ein Review-Urteil für Aggregation erforderlich")
	}

	bestRank := 0
	bestVerdict := VerdictGestoppt

	for _, raw := range verdicts {
		rank, norm, ok := VerdictSeverityRank(raw)
		if !ok {
			return VerdictGestoppt, fmt.Errorf("unbekanntes Review-Urteil %q (erlaubt: gestoppt, offen, erfuellt)", raw)
		}
		if rank > bestRank {
			bestRank = rank
			bestVerdict = norm
		}
	}
	return bestVerdict, nil
}

func VerdictSeverityRank(raw string) (int, string, bool) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case VerdictErfuellt:
		return 1, VerdictErfuellt, true
	case VerdictOffen:
		return 2, VerdictOffen, true
	case VerdictGestoppt:
		return 3, VerdictGestoppt, true
	default:
		return 0, "", false
	}
}

// CloneDecision liefert eine tiefe Kopie der StageDecision.
func (d StageDecision) Clone() StageDecision {
	cp := d
	cp.MatchedPlanPaths = slices.Clone(d.MatchedPlanPaths)
	cp.MatchedCriticalPaths = slices.Clone(d.MatchedCriticalPaths)
	cp.MatchedStage3Paths = slices.Clone(d.MatchedStage3Paths)
	cp.Reasons = slices.Clone(d.Reasons)
	cp.Violations = slices.Clone(d.Violations)
	return cp
}
