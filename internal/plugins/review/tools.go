package review

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/llm"
)

const (
	// ToolReviewReadFile liest eine freigegebene Datei aus dem fixierten Quellstand.
	ToolReviewReadFile = "review_read_file"
	// ToolReviewListFiles listet freigegebene Dateien aus dem fixierten Quellstand auf.
	ToolReviewListFiles = "review_list_files"
	// ToolReviewGrep durchsucht freigegebene Dateien im fixierten Quellstand nach Mustern.
	ToolReviewGrep = "review_grep"
)

var (
	// ErrDisallowedTool signalisiert einen fail-closed abgelehnten unbekannten oder nicht erlaubten Tool-Namen.
	ErrDisallowedTool = errors.New("Tool ist im Review-Loop nicht zulässig")
	// ErrPathNotAllowed signalisiert einen durch allowedReads[] oder harte Sicherheitsregeln blockierten Pfad.
	ErrPathNotAllowed = errors.New("Pfad ist für den Review-Lesezugriff nicht freigegeben")
	// ErrBudgetExceeded signalisiert die Überschreitung eines Review-Budgets (setzt coverageDeficit: true).
	ErrBudgetExceeded = errors.New("Review-Budget überschritten")
)

// IsAllowedReviewTool meldet, ob name eines der exakt drei zulässigen Read-only-Review-Tools ist.
func IsAllowedReviewTool(name string) bool {
	switch strings.TrimSpace(name) {
	case ToolReviewReadFile, ToolReviewListFiles, ToolReviewGrep:
		return true
	default:
		return false
	}
}

// ReviewToolDefs liefert exakt die drei Read-only-Tool-Definitionen für NativeTransport.
func ReviewToolDefs() []llm.ToolDef {
	return []llm.ToolDef{
		{
			Type: "function",
			Function: llm.ToolDefFunction{
				Name:        ToolReviewReadFile,
				Description: "Liest eine freigegebene reguläre Textdatei aus dem fixierten Review-Quellstand (Commit BASE/HEAD oder eingefrorener Snapshot).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{
							"type":        "string",
							"description": "Repository-relativer Dateipfad innerhalb von allowedReads.",
						},
						"ref": map[string]any{
							"type":        "string",
							"enum":        []string{"head", "base"},
							"description": "Quellstand im Commit-Modus: head (Standard) oder base.",
						},
						"start_line": map[string]any{
							"type":        "integer",
							"description": "Optionale 1-basierte Startzeile.",
						},
						"end_line": map[string]any{
							"type":        "integer",
							"description": "Optionale 1-basierte Endzeile (inklusiv).",
						},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.ToolDefFunction{
				Name:        ToolReviewListFiles,
				Description: "Listet freigegebene reguläre Dateien aus dem fixierten Review-Quellstand auf.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"ref": map[string]any{
							"type":        "string",
							"enum":        []string{"head", "base"},
							"description": "Quellstand im Commit-Modus: head (Standard) oder base.",
						},
						"prefix": map[string]any{
							"type":        "string",
							"description": "Optionales Pfadpräfix zur Einschränkung.",
						},
						"glob": map[string]any{
							"type":        "string",
							"description": "Optionales Glob-Muster zur Einschränkung.",
						},
					},
				},
			},
		},
		{
			Type: "function",
			Function: llm.ToolDefFunction{
				Name:        ToolReviewGrep,
				Description: "Durchsucht freigegebene reguläre Textdateien im fixierten Review-Quellstand nach einem Muster.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern": map[string]any{
							"type":        "string",
							"description": "Regulärer Ausdruck oder Suchbegriff.",
						},
						"ref": map[string]any{
							"type":        "string",
							"enum":        []string{"head", "base"},
							"description": "Quellstand im Commit-Modus: head (Standard) oder base.",
						},
						"path": map[string]any{
							"type":        "string",
							"description": "Optionaler einzelner Dateipfad innerhalb von allowedReads.",
						},
						"glob": map[string]any{
							"type":        "string",
							"description": "Optionales Glob-Muster zur Dateifilterung.",
						},
						"case_insensitive": map[string]any{
							"type":        "boolean",
							"description": "Groß-/Kleinschreibung ignorieren.",
						},
						"max_matches": map[string]any{
							"type":        "integer",
							"description": "Maximale Anzahl zurückgegebener Treffer.",
						},
					},
					"required": []string{"pattern"},
				},
			},
		},
	}
}

// ReadPolicy erzwingt explizite allowedReads[] sowie harte Ausschlüsse (.git/**, .s0lite/**,
// excludeGlobs, Path-Traversal und ungültige Pfade).
type ReadPolicy struct {
	AllowedExact map[string]struct{}
	AllowedGlobs []string
	ExcludeGlobs []string
}

// ValidateSafeRepoPath prüft einen Repository-relativen Pfad strikt gegen Traversal,
// absolute Pfade, NUL-Bytes sowie .git/** und .s0lite/** auf jeder Tiefe.
func ValidateSafeRepoPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: leerer Pfad", ErrPathNotAllowed)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: NUL-Byte im Pfad unzulässig", ErrPathNotAllowed)
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) || filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: absoluter Pfad %q unzulässig", ErrPathNotAllowed, raw)
	}
	// Windows-Laufwerkspräfixe (z. B. C:\...) oder versteckte Backslash-Traversals verhindern.
	if len(raw) >= 2 && raw[1] == ':' && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) {
		return "", fmt.Errorf("%w: absoluter Pfad %q unzulässig", ErrPathNotAllowed, raw)
	}

	slashed := strings.ReplaceAll(raw, `\`, "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: Path-Traversal in %q blockiert", ErrPathNotAllowed, raw)
		}
		if strings.EqualFold(seg, ".git") || strings.EqualFold(seg, ".s0lite") {
			return "", fmt.Errorf("%w: gesperrtes Verzeichnis %q in Pfad %q blockiert", ErrPathNotAllowed, seg, raw)
		}
	}

	norm := normalizeRepoPath(slashed)
	if norm == "" || norm == "." {
		return "", fmt.Errorf("%w: ungültiger Pfad %q", ErrPathNotAllowed, raw)
	}
	if isReservedPath(norm) {
		return "", fmt.Errorf("%w: gesperrter Pfad %q blockiert", ErrPathNotAllowed, norm)
	}
	return norm, nil
}

func isReservedPath(relSlash string) bool {
	if isReservedSnapshotDir(relSlash) {
		return true
	}
	for _, seg := range strings.Split(relSlash, "/") {
		if strings.EqualFold(seg, ".git") || strings.EqualFold(seg, ".s0lite") {
			return true
		}
	}
	return false
}

func looksLikeGlob(pattern string) bool {
	return strings.ContainsAny(pattern, "*?[")
}

// NewReadPolicy erzeugt die Lesepolicy aus expliziten allowedReads[] oder dem Standard
// (alle im Manifest berührten Pfade inkl. OldPath + Config.AllowedReadGlobs).
// Harte Sperren (.git/**, .s0lite/**, ExcludeGlobs, Traversal) gelten immer vorrangig.
func NewReadPolicy(cfg Config, manifest []ManifestEntry, explicitAllowedReads []string) (ReadPolicy, error) {
	for idx, pat := range cfg.ExcludeGlobs {
		if err := ValidateGlob(pat); err != nil {
			return ReadPolicy{}, fmt.Errorf("excludeGlobs[%d]: %w", idx, err)
		}
	}
	for idx, pat := range cfg.AllowedReadGlobs {
		if err := ValidateGlob(pat); err != nil {
			return ReadPolicy{}, fmt.Errorf("allowedReadGlobs[%d]: %w", idx, err)
		}
	}

	policy := ReadPolicy{
		AllowedExact: make(map[string]struct{}),
		ExcludeGlobs: slices.Clone(cfg.ExcludeGlobs),
	}

	if len(explicitAllowedReads) > 0 {
		for idx, raw := range explicitAllowedReads {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				return ReadPolicy{}, fmt.Errorf("allowedReads[%d]: darf nicht leer sein", idx)
			}
			if looksLikeGlob(trimmed) {
				if err := ValidateGlob(trimmed); err != nil {
					return ReadPolicy{}, fmt.Errorf("allowedReads[%d]: %w", idx, err)
				}
				policy.AllowedGlobs = append(policy.AllowedGlobs, trimmed)
				continue
			}
			// Ungültige/gesperrte Einträge werden niemals freigegeben; harte Sperre bleibt in CheckPath wirksam.
			if norm, err := ValidateSafeRepoPath(trimmed); err == nil {
				policy.AllowedExact[norm] = struct{}{}
			}
		}
		return policy, nil
	}

	for _, entry := range manifest {
		if entry.Path != "" {
			if norm, err := ValidateSafeRepoPath(entry.Path); err == nil {
				policy.AllowedExact[norm] = struct{}{}
			}
		}
		if entry.OldPath != "" {
			if norm, err := ValidateSafeRepoPath(entry.OldPath); err == nil {
				policy.AllowedExact[norm] = struct{}{}
			}
		}
	}
	policy.AllowedGlobs = slices.Clone(cfg.AllowedReadGlobs)
	return policy, nil
}

// CheckPath prüft fail-closed, ob relPath alle harten Sperren passiert und durch allowedReads[]
// freigegeben ist.
func (p ReadPolicy) CheckPath(relPath string) (string, error) {
	norm, err := ValidateSafeRepoPath(relPath)
	if err != nil {
		return "", err
	}
	if MatchAnyGlob(p.ExcludeGlobs, norm) {
		return "", fmt.Errorf("%w: Pfad %q durch excludeGlobs ausgeschlossen", ErrPathNotAllowed, norm)
	}
	if _, ok := p.AllowedExact[norm]; ok {
		return norm, nil
	}
	if MatchAnyGlob(p.AllowedGlobs, norm) {
		return norm, nil
	}
	return "", fmt.Errorf("%w: Pfad %q ist nicht in allowedReads enthalten", ErrPathNotAllowed, norm)
}

// BudgetTracker überwacht alle 6 Review-Budgets thread-sicher und protokolliert Coverage-Defizite.
type BudgetTracker struct {
	mu                 sync.Mutex
	maxSteps           int
	maxToolCalls       int
	maxReadBytes       int
	maxFilesScanned    int
	maxToolOutputBytes int
	maxDiffBytes       int

	usage          BudgetUsage
	deficit        bool
	deficitReasons []string
}

// NewBudgetTracker initialisiert einen BudgetTracker aus Config (Fallback auf Standard-Budgets).
func NewBudgetTracker(cfg Config) *BudgetTracker {
	maxSteps := cfg.MaxStepsPerReview
	if maxSteps <= 0 {
		maxSteps = DefaultMaxStepsPerReview
	}
	maxToolCalls := cfg.MaxToolCallsTotal
	if maxToolCalls <= 0 {
		maxToolCalls = DefaultMaxToolCallsTotal
	}
	maxReadBytes := cfg.MaxReadBytesTotal
	if maxReadBytes <= 0 {
		maxReadBytes = DefaultMaxReadBytesTotal
	}
	maxFiles := cfg.MaxFilesScanned
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFilesScanned
	}
	maxOut := cfg.MaxToolOutputBytes
	if maxOut <= 0 {
		maxOut = DefaultMaxToolOutputBytes
	}
	maxDiff := cfg.MaxDiffBytes
	if maxDiff <= 0 {
		maxDiff = DefaultMaxDiffBytes
	}
	return &BudgetTracker{
		maxSteps:           maxSteps,
		maxToolCalls:       maxToolCalls,
		maxReadBytes:       maxReadBytes,
		maxFilesScanned:    maxFiles,
		maxToolOutputBytes: maxOut,
		maxDiffBytes:       maxDiff,
	}
}

// RecordDeficit markiert ein Coverage-Defizit samt eindeutigem Grund.
func (b *BudgetTracker) RecordDeficit(reason string) {
	if b == nil {
		return
	}
	clean := strings.TrimSpace(SanitizeAndScan(reason).Text)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deficit = true
	if clean != "" && !slices.Contains(b.deficitReasons, clean) {
		b.deficitReasons = append(b.deficitReasons, clean)
	}
}

// CoverageDeficit meldet, ob mindestens eine Budget- oder Abdeckungseinschränkung auftrat.
func (b *BudgetTracker) CoverageDeficit() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deficit
}

// DeficitReasons liefert eine Kopie aller protokollierten Coverage-Defizit-Gründe.
func (b *BudgetTracker) DeficitReasons() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.deficitReasons)
}

// Usage liefert eine Momentaufnahme des aktuellen Budgetverbrauchs.
func (b *BudgetTracker) Usage() BudgetUsage {
	if b == nil {
		return BudgetUsage{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usage
}

// ConsumeStep verbraucht einen Review-Loop-Schritt und meldet bei Überschreitung ErrBudgetExceeded.
func (b *BudgetTracker) ConsumeStep() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.usage.Steps+1 > b.maxSteps {
		b.deficit = true
		reason := fmt.Sprintf("maxStepsPerReview-Budget (%d) überschritten", b.maxSteps)
		if !slices.Contains(b.deficitReasons, reason) {
			b.deficitReasons = append(b.deficitReasons, reason)
		}
		return fmt.Errorf("%w: %s", ErrBudgetExceeded, reason)
	}
	b.usage.Steps++
	return nil
}

// ConsumeToolCall verbraucht einen Tool-Aufruf und meldet bei Überschreitung ErrBudgetExceeded.
func (b *BudgetTracker) ConsumeToolCall() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.usage.ToolCalls+1 > b.maxToolCalls {
		b.deficit = true
		reason := fmt.Sprintf("maxToolCallsTotal-Budget (%d) überschritten", b.maxToolCalls)
		if !slices.Contains(b.deficitReasons, reason) {
			b.deficitReasons = append(b.deficitReasons, reason)
		}
		return fmt.Errorf("%w: %s", ErrBudgetExceeded, reason)
	}
	b.usage.ToolCalls++
	return nil
}

// ConsumeFileScan verbraucht eine gescannte Datei und meldet bei Überschreitung ErrBudgetExceeded.
func (b *BudgetTracker) ConsumeFileScan() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.usage.FilesScanned+1 > b.maxFilesScanned {
		b.deficit = true
		reason := fmt.Sprintf("maxFilesScanned-Budget (%d) überschritten", b.maxFilesScanned)
		if !slices.Contains(b.deficitReasons, reason) {
			b.deficitReasons = append(b.deficitReasons, reason)
		}
		return fmt.Errorf("%w: %s", ErrBudgetExceeded, reason)
	}
	b.usage.FilesScanned++
	return nil
}

// BudgetLimits beschreibt die konfigurierten Obergrenzen eines BudgetTrackers.
type BudgetLimits struct {
	MaxSteps           int
	MaxToolCalls       int
	MaxReadBytes       int
	MaxFilesScanned    int
	MaxToolOutputBytes int
	MaxDiffBytes       int
}

// Limits liefert die aktiven Budget-Obergrenzen.
func (b *BudgetTracker) Limits() BudgetLimits {
	if b == nil {
		return BudgetLimits{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return BudgetLimits{
		MaxSteps:           b.maxSteps,
		MaxToolCalls:       b.maxToolCalls,
		MaxReadBytes:       b.maxReadBytes,
		MaxFilesScanned:    b.maxFilesScanned,
		MaxToolOutputBytes: b.maxToolOutputBytes,
		MaxDiffBytes:       b.maxDiffBytes,
	}
}

// RemainingSteps liefert die verbleibenden Review-Loop-Schritte.
func (b *BudgetTracker) RemainingSteps() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.maxSteps - b.usage.Steps
	if rem < 0 {
		return 0
	}
	return rem
}

// RemainingToolCalls liefert die verbleibenden Tool-Aufrufe.
func (b *BudgetTracker) RemainingToolCalls() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.maxToolCalls - b.usage.ToolCalls
	if rem < 0 {
		return 0
	}
	return rem
}

// RemainingReadBytes liefert das noch verfügbare Lese-Byte-Budget.
func (b *BudgetTracker) RemainingReadBytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.maxReadBytes - b.usage.ReadBytes
	if rem < 0 {
		return 0
	}
	return rem
}

// CheckReadBytes prüft vor dem Lesen, ob size Bytes in das verbleibende Lese-Budget passen.
func (b *BudgetTracker) CheckReadBytes(size int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if size < 0 || int64(b.usage.ReadBytes)+size > int64(b.maxReadBytes) {
		b.deficit = true
		reason := fmt.Sprintf("maxReadBytesTotal-Budget (%d Bytes) überschritten", b.maxReadBytes)
		if !slices.Contains(b.deficitReasons, reason) {
			b.deficitReasons = append(b.deficitReasons, reason)
		}
		return fmt.Errorf("%w: %s", ErrBudgetExceeded, reason)
	}
	return nil
}

// ConsumeReadBytes verbucht gelesene Bytes gegen maxReadBytesTotal.
func (b *BudgetTracker) ConsumeReadBytes(n int) error {
	if n < 0 {
		n = 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.usage.ReadBytes+n > b.maxReadBytes {
		b.deficit = true
		reason := fmt.Sprintf("maxReadBytesTotal-Budget (%d Bytes) überschritten", b.maxReadBytes)
		if !slices.Contains(b.deficitReasons, reason) {
			b.deficitReasons = append(b.deficitReasons, reason)
		}
		return fmt.Errorf("%w: %s", ErrBudgetExceeded, reason)
	}
	b.usage.ReadBytes += n
	return nil
}

// RecordDiffBytes vermerkt die Diff-Größe und prüft gegen maxDiffBytes.
func (b *BudgetTracker) RecordDiffBytes(diffBytes int, truncated bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.usage.DiffBytes = diffBytes
	if truncated {
		b.deficit = true
		reason := fmt.Sprintf("maxDiffBytes-Budget (%d Bytes) überschritten", b.maxDiffBytes)
		if !slices.Contains(b.deficitReasons, reason) {
			b.deficitReasons = append(b.deficitReasons, reason)
		}
	}
}

// ClampToolOutput begrenzt eine Tool-Ausgabe auf maxToolOutputBytes und bereinigt sie per SanitizeAndScan.
func (b *BudgetTracker) ClampToolOutput(raw string) (string, bool) {
	san := SanitizeAndScan(raw).Text
	b.mu.Lock()
	maxOut := b.maxToolOutputBytes
	b.mu.Unlock()

	truncated := false
	out := san
	if len(out) > maxOut {
		truncated = true
		const suffix = "\n[truncated: maxToolOutputBytes]"
		if maxOut <= len(suffix) {
			out = truncateUTF8Bytes(out, maxOut)
		} else {
			out = truncateUTF8Bytes(out, maxOut-len(suffix)) + suffix
		}
		b.RecordDeficit(fmt.Sprintf("maxToolOutputBytes-Budget (%d Bytes) überschritten", maxOut))
	}

	b.mu.Lock()
	if len(out) > b.usage.MaxToolOutUsed {
		b.usage.MaxToolOutUsed = len(out)
	}
	b.mu.Unlock()
	return out, truncated
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// BlockedDiffPath protokolliert einen im Diff gesperrten oder ausgelassenen Pfad samt Grund.
