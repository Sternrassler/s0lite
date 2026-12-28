package review

import (
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// PluginName ist der kanonische Name des gebündelten Review-Plugins.
	PluginName = "s0lite/review"
	// EnvReviewMode überschreibt review.mode über die Prozessumgebung.
	EnvReviewMode = "S0LITE_REVIEW_MODE"

	// ModeAssist aktiviert Review-Governance im Assist-Modus (Standard).
	ModeAssist = "assist"
	// ModeEnforce aktiviert den harten Delivery-Guard.
	ModeEnforce = "enforce"
	// ModeOff deaktiviert das Review-Plugin.
	ModeOff = "off"

	// RecordDirHome speichert Review-Nachweise unter <S0LITE_HOME>/reviews/<repo-id>/<task-id>/runs/<runId>/.
	RecordDirHome = "home"
	// RecordDirRepo speichert Review-Nachweise projektlokal unter docs/reviews/<task-id>/runs/<runId>/.
	RecordDirRepo = "repo"

	// DefaultMode ist der Standardmodus von s0lite/review.
	DefaultMode = ModeAssist
	// DefaultRecordDir ist das Standardziel für Review-Nachweise.
	DefaultRecordDir = RecordDirHome

	// DefaultStage1MaxFiles ist die maximale Dateizahl für Stufe 1.
	DefaultStage1MaxFiles = 5
	// DefaultStage1MaxBundles ist die maximale Bundle-Zahl für Stufe 1.
	DefaultStage1MaxBundles = 1

	// DefaultCandidateTimeoutSeconds ist das Standard-Timeout je Review-Kandidat.
	DefaultCandidateTimeoutSeconds = 120
	// DefaultTotalTimeoutSeconds ist das gesamte Review-Timeout.
	DefaultTotalTimeoutSeconds = 300
	// DefaultMaxDiffBytes ist das maximale Diff-Limit (256 KiB).
	DefaultMaxDiffBytes = 262144
	// DefaultMaxStepsPerReview ist das Schrittlimit pro Review-Lauf.
	DefaultMaxStepsPerReview = 12
	// DefaultMaxToolCallsTotal ist das Tool-Aufruf-Limit pro Review-Lauf.
	DefaultMaxToolCallsTotal = 24
	// DefaultMaxReadBytesTotal ist das Lese-Byte-Limit pro Review-Lauf (2 MiB).
	DefaultMaxReadBytesTotal = 2 * 1024 * 1024
	// DefaultMaxFilesScanned ist das Scan-Limit pro Review-Lauf.
	DefaultMaxFilesScanned = 500
	// DefaultMaxToolOutputBytes ist das Ausgabe-Limit je Tool-Aufruf (32 KiB).
	DefaultMaxToolOutputBytes = 32768
	// DefaultRateLimitMaxAgeSeconds ist das maximale Alter einer Rate-Limit-Evidenz.
	DefaultRateLimitMaxAgeSeconds = 120

	maxIDSegmentLen = 128
)

var defaultPlanGlobs = []string{
	"docs/plans/**",
	"docs/specs/**",
	"docs/architecture/**",
	"AGENTS.md",
}

// DefaultPlanGlobs liefert eine Kopie der Standard-Plan-Globs für automatische Stufe-2-Erkennung.
func DefaultPlanGlobs() []string {
	return slices.Clone(defaultPlanGlobs)
}

// ModelTriggerConfig beschreibt die modellspezifische Trigger-Konfiguration unter review.models.
type ModelTriggerConfig struct {
	Provider  string         `json:"provider,omitempty"`
	Model     string         `json:"model,omitempty"`
	Reasoning string         `json:"reasoning,omitempty"`
	Body      map[string]any `json:"body,omitempty"`
}

// Config enthält die geladene und fail-closed validierte Review-Konfiguration.
type Config struct {
	Mode         string                        `json:"mode"`
	ModeFromEnv  bool                          `json:"-"`
	RecordDir    string                        `json:"recordDir"`
	Cascade      []string                      `json:"cascade,omitempty"`
	Models       map[string]ModelTriggerConfig `json:"models,omitempty"`
	Vendors      map[string]string             `json:"vendors,omitempty"`
	ModelVendors map[string]string             `json:"modelVendors,omitempty"`

	PlanGlobs        []string `json:"planGlobs,omitempty"`
	CriticalGlobs    []string `json:"criticalGlobs,omitempty"`
	Stage3Globs      []string `json:"stage3Globs,omitempty"`
	ExcludeGlobs     []string `json:"excludeGlobs,omitempty"`
	AllowedReadGlobs []string `json:"allowedReadGlobs,omitempty"`

	Stage1MaxFiles   int `json:"stage1MaxFiles"`
	Stage1MaxBundles int `json:"stage1MaxBundles"`

	CandidateTimeoutSeconds int `json:"candidateTimeoutSeconds"`
	TotalTimeoutSeconds     int `json:"totalTimeoutSeconds"`
	MaxDiffBytes            int `json:"maxDiffBytes"`
	MaxStepsPerReview       int `json:"maxStepsPerReview"`
	MaxToolCallsTotal       int `json:"maxToolCallsTotal"`
	MaxReadBytesTotal       int `json:"maxReadBytesTotal"`
	MaxFilesScanned         int `json:"maxFilesScanned"`
	MaxToolOutputBytes      int `json:"maxToolOutputBytes"`
	RateLimitMaxAgeSeconds  int `json:"rateLimitMaxAgeSeconds"`
}

// DefaultConfig liefert die Standardkonfiguration von s0lite/review.
func DefaultConfig() Config {
	return Config{
		Mode:                    DefaultMode,
		RecordDir:               DefaultRecordDir,
		Models:                  make(map[string]ModelTriggerConfig),
		Vendors:                 make(map[string]string),
		ModelVendors:            make(map[string]string),
		PlanGlobs:               DefaultPlanGlobs(),
		Stage1MaxFiles:          DefaultStage1MaxFiles,
		Stage1MaxBundles:        DefaultStage1MaxBundles,
		CandidateTimeoutSeconds: DefaultCandidateTimeoutSeconds,
		TotalTimeoutSeconds:     DefaultTotalTimeoutSeconds,
		MaxDiffBytes:            DefaultMaxDiffBytes,
		MaxStepsPerReview:       DefaultMaxStepsPerReview,
		MaxToolCallsTotal:       DefaultMaxToolCallsTotal,
		MaxReadBytesTotal:       DefaultMaxReadBytesTotal,
		MaxFilesScanned:         DefaultMaxFilesScanned,
		MaxToolOutputBytes:      DefaultMaxToolOutputBytes,
		RateLimitMaxAgeSeconds:  DefaultRateLimitMaxAgeSeconds,
	}
}

// LoadConfig lädt die Sektion "review" aus cfg inklusive S0LITE_REVIEW_MODE-Override
// und validiert alle Felder strikt fail-closed.
func LoadConfig(cfg *core.Config) (Config, error) {
	out := DefaultConfig()
	var errs []string

	if cfg != nil {
		if rawReview, exists := cfg.Get("review"); exists && rawReview != nil {
			reviewMap, ok := rawReview.(map[string]any)
			if !ok {
				errs = append(errs, fmt.Sprintf("review: Objekt erwartet (bekam %T)", rawReview))
			} else {
				parseReviewMap(reviewMap, &out, &errs)
			}
		}
	}

	if envModeRaw, ok := os.LookupEnv(EnvReviewMode); ok && strings.TrimSpace(envModeRaw) != "" {
		norm, valid := parseReviewMode(envModeRaw)
		if !valid {
			errs = append(errs, fmt.Sprintf("%s: ungültiger Modus %q (erlaubt: assist, enforce, off)", EnvReviewMode, envModeRaw))
		} else {
			out.Mode = norm
			out.ModeFromEnv = true
		}
	}

	if err := out.validateFields(&errs); err != nil {
		return Config{}, err
	}
	return out, nil
}

var (
	knownReviewKeys = map[string]struct{}{
		"mode":                    {},
		"recordDir":               {},
		"cascade":                 {},
		"models":                  {},
		"vendors":                 {},
		"modelVendors":            {},
		"planGlobs":               {},
		"criticalGlobs":           {},
		"stage3Globs":             {},
		"excludeGlobs":            {},
		"allowedReadGlobs":        {},
		"stage1MaxFiles":          {},
		"stage1MaxBundles":        {},
		"budget":                  {},
		"candidateTimeoutSeconds": {},
		"totalTimeoutSeconds":     {},
		"maxDiffBytes":            {},
		"maxStepsPerReview":       {},
		"maxToolCallsTotal":       {},
		"maxReadBytesTotal":       {},
		"maxFilesScanned":         {},
		"maxToolOutputBytes":      {},
		"rateLimitMaxAgeSeconds":  {},
	}

	knownBudgetKeys = map[string]struct{}{
		"candidateTimeoutSeconds": {},
		"totalTimeoutSeconds":     {},
		"maxDiffBytes":            {},
		"maxStepsPerReview":       {},
		"maxToolCallsTotal":       {},
		"maxReadBytesTotal":       {},
		"maxFilesScanned":         {},
		"maxToolOutputBytes":      {},
		"rateLimitMaxAgeSeconds":  {},
	}

	knownModelTriggerKeys = map[string]struct{}{
		"provider":  {},
		"model":     {},
		"reasoning": {},
		"body":      {},
	}
)

func rejectUnknownKeys(m map[string]any, prefix string, allowed map[string]struct{}, errs *[]string) {
	var unknown []string
	for k := range m {
		if _, ok := allowed[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	slices.Sort(unknown)
	for _, k := range unknown {
		*errs = append(*errs, fmt.Sprintf("%s%s: unbekannter Konfigurationsschlüssel", prefix, k))
	}
}

func parseReviewMap(m map[string]any, out *Config, errs *[]string) {
	rejectUnknownKeys(m, "review.", knownReviewKeys, errs)

	if rawMode, exists := m["mode"]; exists && rawMode != nil {
		s, ok := rawMode.(string)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("review.mode: Zeichenkette erwartet (bekam %T)", rawMode))
		} else if norm, valid := parseReviewMode(s); valid {
			out.Mode = norm
		} else {
			*errs = append(*errs, fmt.Sprintf("review.mode: ungültiger Modus %q (erlaubt: assist, enforce, off)", s))
		}
	}

	if rawRecordDir, exists := m["recordDir"]; exists && rawRecordDir != nil {
		s, ok := rawRecordDir.(string)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("review.recordDir: Zeichenkette erwartet (bekam %T)", rawRecordDir))
		} else if norm, valid := parseRecordDir(s); valid {
			out.RecordDir = norm
		} else {
			*errs = append(*errs, fmt.Sprintf("review.recordDir: ungültiger Wert %q (erlaubt: home, repo)", s))
		}
	}

	if rawCascade, exists := m["cascade"]; exists && rawCascade != nil {
		list, err := parseNonEmptyStringSlice(rawCascade, "review.cascade")
		if err != nil {
			*errs = append(*errs, err.Error())
		} else {
			out.Cascade = list
		}
	}

	if rawModels, exists := m["models"]; exists && rawModels != nil {
		models, err := parseModelsMap(rawModels)
		if err != nil {
			*errs = append(*errs, err.Error())
		} else {
			out.Models = models
		}
	}

	if rawVendors, exists := m["vendors"]; exists && rawVendors != nil {
		vendors, err := parseStringMap(rawVendors, "review.vendors")
		if err != nil {
			*errs = append(*errs, err.Error())
		} else {
			out.Vendors = vendors
		}
	}

	if rawModelVendors, exists := m["modelVendors"]; exists && rawModelVendors != nil {
		mv, err := parseStringMap(rawModelVendors, "review.modelVendors")
		if err != nil {
			*errs = append(*errs, err.Error())
		} else {
			out.ModelVendors = mv
		}
	}

	parseGlobListField(m, "planGlobs", &out.PlanGlobs, errs)
	parseGlobListField(m, "criticalGlobs", &out.CriticalGlobs, errs)
	parseGlobListField(m, "stage3Globs", &out.Stage3Globs, errs)
	parseGlobListField(m, "excludeGlobs", &out.ExcludeGlobs, errs)
	parseGlobListField(m, "allowedReadGlobs", &out.AllowedReadGlobs, errs)

	parseThresholdField(m, "stage1MaxFiles", &out.Stage1MaxFiles, errs)
	parseThresholdField(m, "stage1MaxBundles", &out.Stage1MaxBundles, errs)

	// Budget-Felder dürfen gruppiert unter review.budget.* oder direkt unter review.*
	// konfiguriert werden, jedoch fail-closed nicht doppelt an beiden Stellen gleichzeitig.
	var budgetKeysFromSub map[string]struct{}
	if rawBudget, exists := m["budget"]; exists && rawBudget != nil {
		budgetMap, ok := rawBudget.(map[string]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("review.budget: Objekt erwartet (bekam %T)", rawBudget))
		} else {
			rejectUnknownKeys(budgetMap, "review.budget.", knownBudgetKeys, errs)
			budgetKeysFromSub = parseBudgetFields(budgetMap, "review.budget.", nil, out, errs)
		}
	}
	parseBudgetFields(m, "review.", budgetKeysFromSub, out, errs)
}

func parseBudgetFields(m map[string]any, prefix string, alreadySet map[string]struct{}, out *Config, errs *[]string) map[string]struct{} {
	type intField struct {
		key string
		dst *int
	}
	fields := []intField{
		{key: "candidateTimeoutSeconds", dst: &out.CandidateTimeoutSeconds},
		{key: "totalTimeoutSeconds", dst: &out.TotalTimeoutSeconds},
		{key: "maxDiffBytes", dst: &out.MaxDiffBytes},
		{key: "maxStepsPerReview", dst: &out.MaxStepsPerReview},
		{key: "maxToolCallsTotal", dst: &out.MaxToolCallsTotal},
		{key: "maxReadBytesTotal", dst: &out.MaxReadBytesTotal},
		{key: "maxFilesScanned", dst: &out.MaxFilesScanned},
		{key: "maxToolOutputBytes", dst: &out.MaxToolOutputBytes},
		{key: "rateLimitMaxAgeSeconds", dst: &out.RateLimitMaxAgeSeconds},
	}
	seen := make(map[string]struct{})
	for _, f := range fields {
		raw, exists := m[f.key]
		if !exists || raw == nil {
			continue
		}
		if alreadySet != nil {
			if _, dup := alreadySet[f.key]; dup {
				*errs = append(*errs, fmt.Sprintf("%s%s: doppelte Budget-Definition (bereits unter review.budget.%s gesetzt)", prefix, f.key, f.key))
				continue
			}
		}
		seen[f.key] = struct{}{}
		n, ok := core.ParseIntValue(raw)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("%s%s: Ganzzahl erwartet (bekam %T)", prefix, f.key, raw))
			continue
		}
		*f.dst = n
	}
	return seen
}

func parseThresholdField(m map[string]any, key string, dst *int, errs *[]string) {
	raw, exists := m[key]
	if !exists || raw == nil {
		return
	}
	n, ok := core.ParseIntValue(raw)
	if !ok {
		*errs = append(*errs, fmt.Sprintf("review.%s: Ganzzahl erwartet (bekam %T)", key, raw))
		return
	}
	*dst = n
}

func parseGlobListField(m map[string]any, key string, dst *[]string, errs *[]string) {
	raw, exists := m[key]
	if !exists || raw == nil {
		return
	}
	list, err := parseRawStringSlice(raw, "review."+key)
	if err != nil {
		*errs = append(*errs, err.Error())
		return
	}
	*dst = list
}

// SnapshotOptions leitet die Snapshot-Ausschlüsse und Budgetgrenzen aus der Konfiguration ab.
func (c Config) SnapshotOptions() SnapshotOptions {
	return SnapshotOptions{
		ExcludeGlobs:      slices.Clone(c.ExcludeGlobs),
		MaxFilesScanned:   c.MaxFilesScanned,
		MaxReadBytesTotal: c.MaxReadBytesTotal,
	}
}

// Validate prüft alle Felder der Konfiguration fail-closed.
func (c Config) Validate() error {
	var errs []string
	return c.validateFields(&errs)
}

func (c Config) validateFields(errs *[]string) error {
	if _, ok := parseReviewMode(c.Mode); !ok {
		*errs = append(*errs, fmt.Sprintf("review.mode: ungültiger Modus %q (erlaubt: assist, enforce, off)", c.Mode))
	}
	if _, ok := parseRecordDir(c.RecordDir); !ok {
		*errs = append(*errs, fmt.Sprintf("review.recordDir: ungültiger Wert %q (erlaubt: home, repo)", c.RecordDir))
	}

	validateGlobSlice("review.planGlobs", c.PlanGlobs, errs)
	validateGlobSlice("review.criticalGlobs", c.CriticalGlobs, errs)
	validateGlobSlice("review.stage3Globs", c.Stage3Globs, errs)
	validateGlobSlice("review.excludeGlobs", c.ExcludeGlobs, errs)
	validateGlobSlice("review.allowedReadGlobs", c.AllowedReadGlobs, errs)

	if c.Stage1MaxFiles < 0 {
		*errs = append(*errs, fmt.Sprintf("review.stage1MaxFiles: negative Schwelle %d unzulässig", c.Stage1MaxFiles))
	}
	if c.Stage1MaxBundles < 0 {
		*errs = append(*errs, fmt.Sprintf("review.stage1MaxBundles: negative Schwelle %d unzulässig", c.Stage1MaxBundles))
	}

	budgets := []struct {
		name string
		val  int
	}{
		{"candidateTimeoutSeconds", c.CandidateTimeoutSeconds},
		{"totalTimeoutSeconds", c.TotalTimeoutSeconds},
		{"maxDiffBytes", c.MaxDiffBytes},
		{"maxStepsPerReview", c.MaxStepsPerReview},
		{"maxToolCallsTotal", c.MaxToolCallsTotal},
		{"maxReadBytesTotal", c.MaxReadBytesTotal},
		{"maxFilesScanned", c.MaxFilesScanned},
		{"maxToolOutputBytes", c.MaxToolOutputBytes},
		{"rateLimitMaxAgeSeconds", c.RateLimitMaxAgeSeconds},
	}
	for _, b := range budgets {
		if b.val <= 0 {
			*errs = append(*errs, fmt.Sprintf("review.%s: positives Budget > 0 erwartet (bekam %d)", b.name, b.val))
		}
	}

	if len(*errs) > 0 {
		return errors.New(strings.Join(*errs, "; "))
	}
	return nil
}

func validateGlobSlice(field string, patterns []string, errs *[]string) {
	for idx, pat := range patterns {
		if err := gitscope.ValidateGlob(pat); err != nil {
			*errs = append(*errs, fmt.Sprintf("%s[%d]: ungültiges Glob-Muster %q: %v", field, idx, pat, err))
		}
	}
}

// ResolveRunDir löst den zulässigen Nachweispfad für (repoID, taskID, runID) gemäß RecordDir auf
// und verhindert Path-Traversal sowie freie Pfade.
func (c Config) ResolveRunDir(repoRoot, repoID, taskID, runID string) (string, error) {
	dirKind, ok := parseRecordDir(c.RecordDir)
	if !ok {
		return "", fmt.Errorf("review.recordDir: ungültiger Wert %q (erlaubt: home, repo)", c.RecordDir)
	}
	if err := ValidatePathSegment("task-id", taskID); err != nil {
		return "", err
	}
	if err := ValidatePathSegment("runId", runID); err != nil {
		return "", err
	}

	switch dirKind {
	case RecordDirHome:
		if err := ValidatePathSegment("repo-id", repoID); err != nil {
			return "", err
		}
		base := filepath.Join(core.Home(), "reviews")
		target := filepath.Join(base, repoID, taskID, "runs", runID)
		if !isWithinBaseDir(base, target) {
			return "", fmt.Errorf("Nachweispfad %q verlässt Basisverzeichnis %q", target, base)
		}
		return target, nil
	case RecordDirRepo:
		if repoID != "" {
			if err := ValidatePathSegment("repo-id", repoID); err != nil {
				return "", err
			}
		}
		relTarget := filepath.Join("docs", "reviews", taskID, "runs", runID)
		if strings.TrimSpace(repoRoot) == "" {
			return relTarget, nil
		}
		cleanRoot := filepath.Clean(repoRoot)
		base := filepath.Join(cleanRoot, "docs", "reviews")
		target := filepath.Join(cleanRoot, relTarget)
		if !isWithinBaseDir(base, target) {
			return "", fmt.Errorf("Nachweispfad %q verlässt Basisverzeichnis %q", target, base)
		}
		return target, nil
	default:
		return "", fmt.Errorf("review.recordDir: ungültiger Wert %q", c.RecordDir)
	}
}

func isWithinBaseDir(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ValidatePathSegment prüft repo-id, task-id oder runId strikt gegen Path-Traversal und Steuerzeichen.
func ValidatePathSegment(kind, value string) error {
	if value == "" || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s darf nicht leer sein", kind)
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("%s %q darf keine führenden oder nachfolgenden Leerzeichen enthalten", kind, value)
	}
	if len(value) > maxIDSegmentLen {
		return fmt.Errorf("%s überschreitet Maximallänge von %d Zeichen", kind, maxIDSegmentLen)
	}
	if value == "." || value == ".." || strings.Contains(value, "..") || strings.HasPrefix(value, ".") {
		return fmt.Errorf("%s %q enthält unzulässige Pfadbestandteile", kind, value)
	}
	if strings.ContainsAny(value, `/\:`+"\x00") || filepath.IsAbs(value) || filepath.Base(value) != value {
		return fmt.Errorf("%s %q enthält unzulässige Pfadtrennzeichen", kind, value)
	}
	for i := range len(value) {
		c := value[i]
		isValid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !isValid {
			return fmt.Errorf("%s %q enthält unzulässiges Zeichen %q", kind, value, c)
		}
	}
	return nil
}

// gitscope.ValidateGlob prüft die Syntax eines Glob-Musters (inkl. "**").
