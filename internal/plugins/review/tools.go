package review

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
type BlockedDiffPath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// DiffPrepareInput bündelt alle Eingaben zur Vorabprüfung und Filterung eines Commit- oder Arbeitsbaum-Diffs.
type DiffPrepareInput struct {
	Config           Config
	Policy           ReadPolicy
	SnapshotMode     string
	RepoDir          string
	BaseSHA          string
	HeadSHA          string
	Snapshot         *WorkingTreeSnapshot
	Manifest         []ManifestEntry
	Patch            string
	FailOnDisallowed bool
	Budget           *BudgetTracker
}

// PreparedDiff enthält das bereinigte, gefilterte und budgetierte Diff-Ergebnis vor Promptaufbau und Persistierung.
type PreparedDiff struct {
	Patch                  string
	DiffSHA256             string
	DiffBytes              int
	Manifest               []ManifestEntry
	BlockedPaths           []BlockedDiffPath
	CoverageDeficit        bool
	CoverageDeficitReasons []string
	Redacted               bool
	Truncated              bool
}

// PrepareDiffForReview wendet dieselbe allowedReads[]- und Ausschlussprüfung (.git/**, .s0lite/**,
// excludeGlobs, Traversal, Symlinks, FIFOs/nicht-reguläre Dateien) sowie maxDiffBytes und
// SanitizeAndScan vor Promptaufbau und Persistierung auf direkt übergebene Commit- und
// Arbeitsbaum-Diffs an.
func PrepareDiffForReview(ctx context.Context, input DiffPrepareInput) (PreparedDiff, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	maxDiffBytes := input.Config.MaxDiffBytes
	if maxDiffBytes <= 0 {
		maxDiffBytes = DefaultMaxDiffBytes
	}

	var (
		baseTree     map[string]headTreeEntry
		headTree     map[string]headTreeEntry
		extraCfgArgs []string
	)
	if input.SnapshotMode == SnapshotModeCommit && strings.TrimSpace(input.RepoDir) != "" {
		var err error
		extraCfgArgs, err = collectLocalConfigNeutralizationArgs(ctx, input.RepoDir)
		if err != nil {
			return PreparedDiff{}, err
		}
		if IsValidSHA40(input.BaseSHA) {
			baseTree, err = loadHeadTree(ctx, input.RepoDir, extraCfgArgs, input.BaseSHA)
			if err != nil {
				return PreparedDiff{}, err
			}
		}
		if IsValidSHA40(input.HeadSHA) {
			headTree, err = loadHeadTree(ctx, input.RepoDir, extraCfgArgs, input.HeadSHA)
			if err != nil {
				return PreparedDiff{}, err
			}
		}
	}

	snapshotFiles := make(map[string]SnapshotFile)
	skippedSymlinks := make(map[string]struct{})
	snapshotExcluded := make(map[string]struct{})
	if input.Snapshot != nil {
		for _, f := range input.Snapshot.Files {
			snapshotFiles[f.Path] = f
		}
		for _, s := range input.Snapshot.SkippedSymlinks {
			skippedSymlinks[normalizeRepoPath(s)] = struct{}{}
		}
		for _, e := range input.Snapshot.Excluded {
			snapshotExcluded[normalizeRepoPath(e)] = struct{}{}
		}
	}

	checkDiffPath := func(rawPath string) error {
		norm, err := input.Policy.CheckPath(rawPath)
		if err != nil {
			return err
		}
		if input.SnapshotMode == SnapshotModeCommit {
			if e, ok := headTree[norm]; ok {
				if e.Mode == "120000" {
					return fmt.Errorf("%w: Symlink (120000) %q im HEAD-Baum blockiert", ErrPathNotAllowed, norm)
				}
				if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
					return fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q im HEAD-Baum blockiert", ErrPathNotAllowed, e.Type, e.Mode, norm)
				}
			}
			if e, ok := baseTree[norm]; ok {
				if e.Mode == "120000" {
					return fmt.Errorf("%w: Symlink (120000) %q im BASE-Baum blockiert", ErrPathNotAllowed, norm)
				}
				if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
					return fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q im BASE-Baum blockiert", ErrPathNotAllowed, e.Type, e.Mode, norm)
				}
			}
			return nil
		}

		// Arbeitsbaum-Modus: Snapshot-Metadaten prüfen + nicht-blockierendes os.Lstat auf Disk (kein Open auf FIFO!).
		if _, isSym := skippedSymlinks[norm]; isSym {
			return fmt.Errorf("%w: Symlink %q im Arbeitsbaum-Snapshot blockiert", ErrPathNotAllowed, norm)
		}
		if _, isExcl := snapshotExcluded[norm]; isExcl {
			return fmt.Errorf("%w: ausgeschlossener Pfad %q im Arbeitsbaum-Snapshot blockiert", ErrPathNotAllowed, norm)
		}
		if sf, ok := snapshotFiles[norm]; ok {
			if sf.Mode&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: Symlink %q im Snapshot blockiert", ErrPathNotAllowed, norm)
			}
			if sf.Mode&os.ModeType != 0 {
				return fmt.Errorf("%w: nicht-reguläre Datei (%s) %q im Snapshot blockiert", ErrPathNotAllowed, sf.Mode.String(), norm)
			}
		}
		diskRoot := strings.TrimSpace(input.RepoDir)
		if diskRoot == "" && input.Snapshot != nil {
			diskRoot = strings.TrimSpace(input.Snapshot.RepoDir)
		}
		if diskRoot != "" {
			if err := checkWorkingTreeDiskPathLstat(diskRoot, norm); err != nil {
				return err
			}
		}
		return nil
	}

	var (
		res           PreparedDiff
		blockedByPath = make(map[string]string)
		filteredMan   []ManifestEntry
		keptPatchBuf  bytes.Buffer
	)
	recordBlocked := func(p, reason string) error {
		cleanReason := SanitizeAndScan(reason).Text
		if input.FailOnDisallowed {
			return fmt.Errorf("%w: %s (%s)", ErrPathNotAllowed, p, cleanReason)
		}
		if _, exists := blockedByPath[p]; !exists {
			blockedByPath[p] = cleanReason
			res.BlockedPaths = append(res.BlockedPaths, BlockedDiffPath{
				Path:   p,
				Reason: cleanReason,
			})
		}
		res.CoverageDeficit = true
		msg := fmt.Sprintf("Diff-Pfad %q ausgelassen: %s", p, cleanReason)
		if !slices.Contains(res.CoverageDeficitReasons, msg) {
			res.CoverageDeficitReasons = append(res.CoverageDeficitReasons, msg)
		}
		if input.Budget != nil {
			input.Budget.RecordDeficit(msg)
		}
		return nil
	}

	// 1. Manifest prüfen und filtern.
	for _, entry := range input.Manifest {
		var entryErr error
		if entry.Path != "" {
			if err := checkDiffPath(entry.Path); err != nil {
				entryErr = err
				if rErr := recordBlocked(entry.Path, err.Error()); rErr != nil {
					return PreparedDiff{}, rErr
				}
			}
		}
		if entryErr == nil && entry.OldPath != "" {
			if err := checkDiffPath(entry.OldPath); err != nil {
				entryErr = err
				if rErr := recordBlocked(entry.OldPath, err.Error()); rErr != nil {
					return PreparedDiff{}, rErr
				}
			}
		}
		if entryErr == nil {
			filteredMan = append(filteredMan, entry)
		}
	}

	// 2. Patch sektionsweise prüfen und filtern.
	rawPatch := []byte(input.Patch)
	if len(rawPatch) > 0 {
		sections, prefix := parseDiffSections(rawPatch)
		if len(sections) == 0 && len(bytes.TrimSpace(prefix)) > 0 {
			// Nicht als diff --git strukturierter Text (z. B. einfaches Patch-Fragment):
			// zumindest keine unkontrollierten Spezialdateien; bei Strukturfehler fail-closed prüfen.
			if strings.Contains(string(prefix), "120000") {
				if rErr := recordBlocked("<patch>", "Symlink-Modus 120000 im Diff blockiert"); rErr != nil {
					return PreparedDiff{}, rErr
				}
			} else {
				keptPatchBuf.Write(prefix)
			}
		} else {
			if len(prefix) > 0 {
				keptPatchBuf.Write(prefix)
			}
			for _, sec := range sections {
				paths, modeErr := inspectDiffSectionPathsAndModes(sec)
				if modeErr != nil {
					label := "<unknown>"
					if len(paths) > 0 {
						label = paths[0]
					}
					if rErr := recordBlocked(label, modeErr.Error()); rErr != nil {
						return PreparedDiff{}, rErr
					}
					continue
				}
				if len(paths) == 0 {
					if rErr := recordBlocked(sec.headerLine, "Diff-Abschnitt ohne eindeutig zuordenbaren Pfad blockiert"); rErr != nil {
						return PreparedDiff{}, rErr
					}
					continue
				}
				blocked := false
				for _, p := range paths {
					if err := checkDiffPath(p); err != nil {
						blocked = true
						if rErr := recordBlocked(p, err.Error()); rErr != nil {
							return PreparedDiff{}, rErr
						}
						break
					}
				}
				if !blocked {
					keptPatchBuf.Write(sec.raw)
				}
			}
		}
	}

	// 3. SanitizeAndScan vor Promptaufbau und Persistierung.
	sanRes := SanitizeAndScan(keptPatchBuf.String())
	patchStr := sanRes.Text
	res.Redacted = sanRes.Redacted

	// 4. maxDiffBytes-Budget erzwingen.
	if len(patchStr) > maxDiffBytes {
		res.Truncated = true
		res.CoverageDeficit = true
		const suffix = "\n[truncated: maxDiffBytes]\n"
		if maxDiffBytes <= len(suffix) {
			patchStr = truncateUTF8Bytes(patchStr, maxDiffBytes)
		} else {
			patchStr = truncateUTF8Bytes(patchStr, maxDiffBytes-len(suffix)) + suffix
		}
		reason := fmt.Sprintf("maxDiffBytes-Budget (%d Bytes) überschritten", maxDiffBytes)
		if !slices.Contains(res.CoverageDeficitReasons, reason) {
			res.CoverageDeficitReasons = append(res.CoverageDeficitReasons, reason)
		}
		if input.Budget != nil {
			input.Budget.RecordDiffBytes(len(patchStr), true)
		}
	} else if input.Budget != nil {
		input.Budget.RecordDiffBytes(len(patchStr), false)
	}

	res.Patch = patchStr
	res.DiffBytes = len(patchStr)
	res.DiffSHA256 = sha256HexBytes([]byte(patchStr))
	res.Manifest = filteredMan
	return res, nil
}

// checkWorkingTreeDiskPathLstat prüft über os.Lstat (niemals Open, daher kein Blockieren auf FIFOs!),
// ob ein Pfad oder eines seiner übergeordneten Segmente im Arbeitsbaum ein Symlink oder eine
// nicht-reguläre Datei (z. B. FIFO/Named Pipe, Socket, Device) ist.
func checkWorkingTreeDiskPathLstat(repoDir, normSlash string) error {
	cleanRoot := filepath.Clean(repoDir)
	segs := strings.Split(normSlash, "/")
	cur := cleanRoot
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Gelöschte Datei im Arbeitsbaum ist zulässig (nicht mehr vorhanden).
				return nil
			}
			return fmt.Errorf("%w: Lstat für %q fehlgeschlagen: %v", ErrPathNotAllowed, normSlash, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: Symlink %q im Arbeitsbaum blockiert", ErrPathNotAllowed, normSlash)
		}
		isLast := i == len(segs)-1
		if isLast {
			if !info.Mode().IsRegular() {
				kind := "nicht-reguläre Datei"
				if info.Mode()&os.ModeNamedPipe != 0 {
					kind = "FIFO/Named Pipe"
				}
				return fmt.Errorf("%w: %s %q im Arbeitsbaum blockiert", ErrPathNotAllowed, kind, normSlash)
			}
		} else if !info.IsDir() {
			return fmt.Errorf("%w: nicht-Verzeichnis-Segment in %q blockiert", ErrPathNotAllowed, normSlash)
		}
	}
	return nil
}

func inspectDiffSectionPathsAndModes(sec parsedDiffSection) ([]string, error) {
	seen := make(map[string]struct{})
	var paths []string
	add := func(p string) {
		p = strings.TrimSuffix(p, "\t")
		if p == "" || p == "/dev/null" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}

	add(sec.renameFrom)
	add(sec.renameTo)
	add(sec.copyFrom)
	add(sec.copyTo)
	add(sec.minusPath)
	add(sec.plusPath)

	if oldP, newP, ok := parseDiffGitQuotedPair(sec.headerLine); ok {
		add(oldP)
		add(newP)
	} else if oldP, newP, ok := parseDiffGitUnquotedPair(sec.headerLine); ok {
		add(oldP)
		add(newP)
	}

	// Header-Zeilen der Diff-Sektion (vor erstem Hunk @@) auf Symlink-/Submodul-Modi prüfen.
	lines := strings.Split(string(sec.raw), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "@@ ") {
			break
		}
		if isDisallowedDiffModeLine(line) {
			return paths, fmt.Errorf("%w: unzulässiger Git-Dateimodus in Diff-Header (%s)", ErrPathNotAllowed, strings.TrimSpace(line))
		}
	}
	return paths, nil
}

func parseDiffGitUnquotedPair(headerLine string) (oldPath, newPath string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(headerLine, "diff --git ")
	if !hasPrefix || !strings.HasPrefix(rest, "a/") {
		return "", "", false
	}
	// Suche die Trennung " b/" (bei identischen Pfaden eindeutig die Mitte, sonst letztes/passendes " b/").
	body := rest[2:]
	if len(body) >= 3 && (len(body)-3)%2 == 0 {
		half := (len(body) - 3) / 2
		if body[half:half+3] == " b/" && body[:half] == body[half+3:] {
			return body[:half], body[half+3:], true
		}
	}
	idx := strings.Index(body, " b/")
	if idx <= 0 {
		return "", "", false
	}
	return body[:idx], body[idx+3:], true
}

func isDisallowedDiffModeLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, prefix := range []string{
		"new file mode ",
		"deleted file mode ",
		"old mode ",
		"new mode ",
	} {
		if mode, ok := strings.CutPrefix(trimmed, prefix); ok {
			m := strings.TrimSpace(mode)
			return m != "100644" && m != "100755"
		}
	}
	if rest, ok := strings.CutPrefix(trimmed, "index "); ok {
		fields := strings.Fields(rest)
		if len(fields) >= 2 {
			m := fields[1]
			return m != "100644" && m != "100755"
		}
	}
	return false
}

// ReviewToolExecutorConfig konfiguriert den Snapshot-gebundenen Read-only-Tool-Executor.
type ReviewToolExecutorConfig struct {
	Config       Config
	Policy       ReadPolicy
	Budget       *BudgetTracker
	SnapshotMode string
	RepoDir      string
	BaseSHA      string
	HeadSHA      string
	Snapshot     *WorkingTreeSnapshot
}

// ReviewToolExecutor führt ausschließlich die drei Read-only-Tools gegen den fixierten
// Quellstand (Commit BASE/HEAD oder eingefrorenes WorkingTreeSnapshot) unter strikter
// Durchsetzung von allowedReads[], harten Ausschlüssen und allen Budgets aus.
type ReviewToolExecutor struct {
	cfg           Config
	seenReads     map[string]struct{}
	policy        ReadPolicy
	budget        *BudgetTracker
	mode          string
	repoDir       string
	baseSHA       string
	headSHA       string
	snapshot      *WorkingTreeSnapshot
	snapshotIndex map[string]SnapshotFile

	mu             sync.Mutex
	extraCfgLoaded bool
	extraCfgArgs   []string
}

// NewReviewToolExecutor erstellt und validiert einen ReviewToolExecutor.
func NewReviewToolExecutor(cfg ReviewToolExecutorConfig) (*ReviewToolExecutor, error) {
	if err := cfg.Config.Validate(); err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(cfg.SnapshotMode)
	if mode != SnapshotModeCommit && mode != SnapshotModeWorkingTree {
		return nil, fmt.Errorf("ungültiger snapshotMode %q (erlaubt: commit, working-tree)", cfg.SnapshotMode)
	}
	if mode == SnapshotModeCommit {
		if strings.TrimSpace(cfg.RepoDir) == "" {
			return nil, errors.New("Commit-Modus erfordert RepoDir")
		}
		if !IsValidSHA40(cfg.BaseSHA) {
			return nil, fmt.Errorf("Commit-Modus erfordert gültige BaseSHA (bekam %q)", cfg.BaseSHA)
		}
		if !IsValidSHA40(cfg.HeadSHA) {
			return nil, fmt.Errorf("Commit-Modus erfordert gültige HeadSHA (bekam %q)", cfg.HeadSHA)
		}
	}
	var snapIdx map[string]SnapshotFile
	if mode == SnapshotModeWorkingTree {
		if cfg.Snapshot == nil {
			return nil, errors.New("Arbeitsbaum-Modus erfordert einen eingefrorenen WorkingTreeSnapshot")
		}
		snapIdx = make(map[string]SnapshotFile, len(cfg.Snapshot.Files))
		for _, f := range cfg.Snapshot.Files {
			snapIdx[f.Path] = f
		}
	}

	budget := cfg.Budget
	if budget == nil {
		budget = NewBudgetTracker(cfg.Config)
	}
	repoDir := strings.TrimSpace(cfg.RepoDir)
	if repoDir == "" && cfg.Snapshot != nil {
		repoDir = strings.TrimSpace(cfg.Snapshot.RepoDir)
	}

	return &ReviewToolExecutor{
		cfg:           cfg.Config,
		seenReads:     make(map[string]struct{}),
		policy:        cfg.Policy,
		budget:        budget,
		mode:          mode,
		repoDir:       repoDir,
		baseSHA:       strings.ToLower(strings.TrimSpace(cfg.BaseSHA)),
		headSHA:       strings.ToLower(strings.TrimSpace(cfg.HeadSHA)),
		snapshot:      cfg.Snapshot,
		snapshotIndex: snapIdx,
	}, nil
}

// Budget liefert den zugehörigen BudgetTracker.
func (e *ReviewToolExecutor) Budget() *BudgetTracker {
	return e.budget
}

// Policy liefert die aktive ReadPolicy.
func (e *ReviewToolExecutor) Policy() ReadPolicy {
	return e.policy
}

func (e *ReviewToolExecutor) gitNeutralizationArgs(ctx context.Context) ([]string, error) {
	e.mu.Lock()
	if e.extraCfgLoaded {
		args := slices.Clone(e.extraCfgArgs)
		e.mu.Unlock()
		return args, nil
	}
	e.mu.Unlock()

	if strings.TrimSpace(e.repoDir) == "" {
		return nil, nil
	}
	args, err := collectLocalConfigNeutralizationArgs(ctx, e.repoDir)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if !e.extraCfgLoaded {
		e.extraCfgArgs = slices.Clone(args)
		e.extraCfgLoaded = true
	}
	out := slices.Clone(e.extraCfgArgs)
	e.mu.Unlock()
	return out, nil
}

func (e *ReviewToolExecutor) resolveCommitRefSHA(ref string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(ref))
	switch norm {
	case "", "head":
		return e.headSHA, nil
	case "base":
		return e.baseSHA, nil
	default:
		return "", fmt.Errorf("ungültiger ref %q im Commit-Modus (erlaubt: head, base)", ref)
	}
}

func (e *ReviewToolExecutor) validateWorkingTreeRef(ref string) error {
	norm := strings.ToLower(strings.TrimSpace(ref))
	switch norm {
	case "", "head", "snapshot":
		return nil
	default:
		return fmt.Errorf("ungültiger ref %q im Arbeitsbaum-Modus (erlaubt: head, snapshot)", ref)
	}
}

// Execute führt genau eines der drei erlaubten Read-only-Tools aus, begrenzt die Ausgabe auf
// maxToolOutputBytes und bereinigt sie per SanitizeAndScan. Unbekannte Tool-Namen werden
// strikt fail-closed mit ErrDisallowedTool abgelehnt.
func (e *ReviewToolExecutor) Execute(ctx context.Context, toolName, rawArgs string) (string, error) {
	if e == nil {
		return "", errors.New("ReviewToolExecutor darf nicht nil sein")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(toolName)
	if !IsAllowedReviewTool(name) {
		return "", fmt.Errorf("%w: %q", ErrDisallowedTool, name)
	}
	if err := e.budget.ConsumeToolCall(); err != nil {
		return "", err
	}

	var (
		rawOut string
		err    error
	)
	switch name {
	case ToolReviewReadFile:
		rawOut, err = e.execReadFile(ctx, rawArgs)
	case ToolReviewListFiles:
		rawOut, err = e.execListFiles(ctx, rawArgs)
	case ToolReviewGrep:
		rawOut, err = e.execGrep(ctx, rawArgs)
	default:
		return "", fmt.Errorf("%w: %q", ErrDisallowedTool, name)
	}
	if err != nil {
		return "", err
	}

	clamped, _ := e.budget.ClampToolOutput(rawOut)
	return clamped, nil
}

type readFileArgs struct {
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

func (e *ReviewToolExecutor) execReadFile(ctx context.Context, rawArgs string) (string, error) {
	var args readFileArgs
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return "", fmt.Errorf("review_read_file Argumente ungültig: %w", err)
		}
	}
	normPath, err := e.policy.CheckPath(args.Path)
	if err != nil {
		return "", err
	}
	if args.StartLine < 0 || args.EndLine < 0 {
		return "", errors.New("start_line und end_line dürfen nicht negativ sein")
	}
	if args.StartLine > 0 && args.EndLine > 0 && args.EndLine < args.StartLine {
		return "", errors.New("end_line darf nicht kleiner als start_line sein")
	}
	readKey := fmt.Sprintf("%s|%s|%d|%d", normPath, strings.TrimSpace(args.Ref), args.StartLine, args.EndLine)
	if _, seen := e.seenReads[readKey]; seen {
		return fmt.Sprintf("[Bereits in diesem Review gelesen: %s (ref=%q, start_line=%d, end_line=%d) – siehe vorherige Tool-Ausgabe]", normPath, strings.TrimSpace(args.Ref), args.StartLine, args.EndLine), nil
	}

	if err := e.budget.ConsumeFileScan(); err != nil {
		return "", err
	}

	var data []byte
	switch e.mode {
	case SnapshotModeCommit:
		targetSHA, err := e.resolveCommitRefSHA(args.Ref)
		if err != nil {
			return "", err
		}
		data, err = e.readCommitBlob(ctx, targetSHA, normPath)
		if err != nil {
			return "", err
		}
	case SnapshotModeWorkingTree:
		if err := e.validateWorkingTreeRef(args.Ref); err != nil {
			return "", err
		}
		data, err = e.readSnapshotBlob(ctx, normPath)
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unbekannter snapshotMode %q", e.mode)
	}

	if isBinaryContent(data) {
		return fmt.Sprintf("[Binärdatei %s (%d Bytes) – Inhalt nicht als Text darstellbar]", normPath, len(data)), nil
	}

	e.seenReads[readKey] = struct{}{}
	text := string(data)
	if args.StartLine > 0 || args.EndLine > 0 {
		text = sliceLines(text, args.StartLine, args.EndLine)
	} else {
		lines := strings.Split(text, "\n")
		const defaultReadMaxLines = 200
		if len(lines) > defaultReadMaxLines {
			text = strings.Join(lines[:defaultReadMaxLines], "\n") +
				fmt.Sprintf("\n\n[Ausgabe auf Zeilen 1-%d von %d gekürzt; für weitere Bereiche start_line/end_line angeben]", defaultReadMaxLines, len(lines))
		}
	}
	return text, nil
}

func (e *ReviewToolExecutor) readCommitBlob(ctx context.Context, commitSHA, normPath string) ([]byte, error) {
	extraCfg, err := e.gitNeutralizationArgs(ctx)
	if err != nil {
		return nil, err
	}
	treeRaw, err := runGitRaw(ctx, e.repoDir, extraCfg, "--literal-pathspecs", "ls-tree", "-z", "-l", commitSHA, "--", normPath)
	if err != nil {
		return nil, err
	}
	var (
		found   bool
		mode    string
		objType string
		blobSHA string
		size    int64
	)
	for _, tok := range splitNulTokens(treeRaw) {
		meta, entryPath, ok := strings.Cut(tok, "\t")
		if !ok || normalizeRepoPath(entryPath) != normPath {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 4 {
			return nil, fmt.Errorf("unvollständige ls-tree-Metadaten für %q", normPath)
		}
		mode, objType, blobSHA = fields[0], fields[1], fields[2]
		if fields[3] != "-" {
			parsedSize, parseErr := strconv.ParseInt(fields[3], 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("ungültige Blob-Größe für %q: %w", normPath, parseErr)
			}
			size = parsedSize
		}
		found = true
		break
	}
	if !found {
		return nil, fmt.Errorf("Datei %q im Commit %s nicht gefunden", normPath, commitSHA)
	}
	if mode == "120000" {
		return nil, fmt.Errorf("%w: Symlink (120000) %q blockiert", ErrPathNotAllowed, normPath)
	}
	if objType != "blob" || (mode != "100644" && mode != "100755") {
		return nil, fmt.Errorf("%w: nicht-regulärer Git-Eintrag (%s/%s) %q blockiert", ErrPathNotAllowed, objType, mode, normPath)
	}
	if err := e.budget.CheckReadBytes(size); err != nil {
		return nil, err
	}
	blobData, err := runGitRaw(ctx, e.repoDir, extraCfg, "cat-file", "blob", blobSHA)
	if err != nil {
		return nil, err
	}
	if err := e.budget.ConsumeReadBytes(len(blobData)); err != nil {
		return nil, err
	}
	return blobData, nil
}

func (e *ReviewToolExecutor) readSnapshotBlob(ctx context.Context, normPath string) ([]byte, error) {
	sf, ok := e.snapshotIndex[normPath]
	if !ok {
		return nil, fmt.Errorf("Datei %q nicht im eingefrorenen Snapshot vorhanden", normPath)
	}
	if sf.Mode&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: Symlink %q im Snapshot blockiert", ErrPathNotAllowed, normPath)
	}
	if sf.Mode&os.ModeType != 0 {
		return nil, fmt.Errorf("%w: nicht-reguläre Datei %q im Snapshot blockiert", ErrPathNotAllowed, normPath)
	}

	if sf.SHA256 == "" && sf.BlobSHA != "" {
		if !IsValidSHA40(sf.BlobSHA) {
			return nil, fmt.Errorf("ungültige BlobSHA %q für %q im Snapshot", sf.BlobSHA, normPath)
		}
		if err := e.budget.CheckReadBytes(sf.Size); err != nil {
			return nil, err
		}
		extraCfg, err := e.gitNeutralizationArgs(ctx)
		if err != nil {
			return nil, err
		}
		data, err := runGitRaw(ctx, e.repoDir, extraCfg, "cat-file", "blob", sf.BlobSHA)
		if err != nil {
			return nil, err
		}
		if err := e.budget.ConsumeReadBytes(len(data)); err != nil {
			return nil, err
		}
		return data, nil
	}

	if err := e.budget.CheckReadBytes(int64(len(sf.Content))); err != nil {
		return nil, err
	}
	if err := e.budget.ConsumeReadBytes(len(sf.Content)); err != nil {
		return nil, err
	}
	return slices.Clone(sf.Content), nil
}

type listFilesArgs struct {
	Ref    string `json:"ref"`
	Prefix string `json:"prefix"`
	Glob   string `json:"glob"`
}

func (e *ReviewToolExecutor) execListFiles(ctx context.Context, rawArgs string) (string, error) {
	var args listFilesArgs
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return "", fmt.Errorf("review_list_files Argumente ungültig: %w", err)
		}
	}
	if strings.TrimSpace(args.Glob) != "" {
		if err := ValidateGlob(args.Glob); err != nil {
			return "", fmt.Errorf("ungültiges glob-Muster %q: %w", args.Glob, err)
		}
	}
	prefix := ""
	if strings.TrimSpace(args.Prefix) != "" {
		normPref, err := ValidateSafeRepoPath(args.Prefix)
		if err != nil {
			return "", err
		}
		prefix = normPref
	}

	candidates, err := e.listAllowedCandidatePaths(ctx, args.Ref, prefix, args.Glob)
	if err != nil {
		return "", err
	}

	var listed []string
	truncatedByScanBudget := false
	for _, p := range candidates {
		if err := e.budget.ConsumeFileScan(); err != nil {
			truncatedByScanBudget = true
			break
		}
		listed = append(listed, p)
	}
	if truncatedByScanBudget {
		listed = append(listed, "[truncated: maxFilesScanned]")
	}
	return strings.Join(listed, "\n"), nil
}

func (e *ReviewToolExecutor) listAllowedCandidatePaths(ctx context.Context, ref, prefix, glob string) ([]string, error) {
	var rawPaths []string

	switch e.mode {
	case SnapshotModeCommit:
		targetSHA, err := e.resolveCommitRefSHA(ref)
		if err != nil {
			return nil, err
		}
		extraCfg, err := e.gitNeutralizationArgs(ctx)
		if err != nil {
			return nil, err
		}
		treeRaw, err := runGitRaw(ctx, e.repoDir, extraCfg, "--literal-pathspecs", "ls-tree", "-z", "-r", targetSHA, "--")
		if err != nil {
			return nil, err
		}
		for _, tok := range splitNulTokens(treeRaw) {
			meta, entryPath, ok := strings.Cut(tok, "\t")
			if !ok {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) < 3 {
				continue
			}
			mode, objType := fields[0], fields[1]
			if objType != "blob" || (mode != "100644" && mode != "100755") {
				continue
			}
			norm, err := e.policy.CheckPath(entryPath)
			if err != nil {
				continue
			}
			rawPaths = append(rawPaths, norm)
		}
	case SnapshotModeWorkingTree:
		if err := e.validateWorkingTreeRef(ref); err != nil {
			return nil, err
		}
		for _, f := range e.snapshot.Files {
			if f.Mode&os.ModeSymlink != 0 || f.Mode&os.ModeType != 0 {
				continue
			}
			norm, err := e.policy.CheckPath(f.Path)
			if err != nil {
				continue
			}
			rawPaths = append(rawPaths, norm)
		}
	default:
		return nil, fmt.Errorf("unbekannter snapshotMode %q", e.mode)
	}

	var out []string
	for _, p := range rawPaths {
		if prefix != "" && p != prefix && !strings.HasPrefix(p, prefix+"/") {
			continue
		}
		if strings.TrimSpace(glob) != "" && !MatchGlob(glob, p) {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b string) int {
		return cmp.Compare(a, b)
	})
	return out, nil
}

type grepArgs struct {
	Pattern         string `json:"pattern"`
	Ref             string `json:"ref"`
	Path            string `json:"path"`
	Glob            string `json:"glob"`
	CaseInsensitive bool   `json:"case_insensitive"`
	MaxMatches      int    `json:"max_matches"`
}

func (e *ReviewToolExecutor) execGrep(ctx context.Context, rawArgs string) (string, error) {
	var args grepArgs
	if strings.TrimSpace(rawArgs) != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return "", fmt.Errorf("review_grep Argumente ungültig: %w", err)
		}
	}
	if args.Pattern == "" {
		return "", errors.New("review_grep erfordert ein nicht-leeres pattern")
	}
	if strings.TrimSpace(args.Glob) != "" {
		if err := ValidateGlob(args.Glob); err != nil {
			return "", fmt.Errorf("ungültiges glob-Muster %q: %w", args.Glob, err)
		}
	}

	expr := args.Pattern
	if args.CaseInsensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", fmt.Errorf("ungültiges Suchmuster %q: %w", args.Pattern, err)
	}

	maxMatches := args.MaxMatches
	if maxMatches <= 0 {
		maxMatches = 200
	}

	var targetPaths []string
	if strings.TrimSpace(args.Path) != "" {
		normPath, err := e.policy.CheckPath(args.Path)
		if err != nil {
			return "", err
		}
		targetPaths = []string{normPath}
	} else {
		var err error
		targetPaths, err = e.listAllowedCandidatePaths(ctx, args.Ref, "", args.Glob)
		if err != nil {
			return "", err
		}
	}

	var targetCommitSHA string
	if e.mode == SnapshotModeCommit {
		targetCommitSHA, err = e.resolveCommitRefSHA(args.Ref)
		if err != nil {
			return "", err
		}
	} else {
		if err := e.validateWorkingTreeRef(args.Ref); err != nil {
			return "", err
		}
	}

	var matches []string
	budgetStopped := false
	for _, p := range targetPaths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := e.budget.ConsumeFileScan(); err != nil {
			budgetStopped = true
			break
		}
		var data []byte
		if e.mode == SnapshotModeCommit {
			data, err = e.readCommitBlob(ctx, targetCommitSHA, p)
		} else {
			data, err = e.readSnapshotBlob(ctx, p)
		}
		if err != nil {
			if errors.Is(err, ErrBudgetExceeded) {
				budgetStopped = true
				break
			}
			// Falls explizit ein einzelner Pfad angefragt wurde, Fehler propagieren.
			if strings.TrimSpace(args.Path) != "" {
				return "", err
			}
			continue
		}
		if isBinaryContent(data) {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for idx, line := range lines {
			if re.MatchString(line) {
				matches = append(matches, fmt.Sprintf("%s:%d:%s", p, idx+1, line))
				if len(matches) >= maxMatches {
					return strings.Join(matches, "\n"), nil
				}
			}
		}
	}

	if budgetStopped {
		matches = append(matches, "[truncated: budget exceeded]")
	}
	return strings.Join(matches, "\n"), nil
}

func sliceLines(text string, startLine, endLine int) string {
	lines := strings.Split(text, "\n")
	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > len(lines) || startLine > endLine {
		return ""
	}
	return strings.Join(lines[startLine-1:endLine], "\n")
}
