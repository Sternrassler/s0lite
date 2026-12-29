package review

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/redact"
)

const (
	// RecordSchemaVersion bezeichnet das kanonische Schema von record.json.
	RecordSchemaVersion = "1"
	// RecordFileName ist der feste Dateiname des kanonischen Entscheidungsrecords.
	RecordFileName = "record.json"
	// DiffPatchFileName ist der feste Dateiname des persistierten Diff-Artefakts.
	DiffPatchFileName = "diff.patch"
)

// ErrRunAlreadyExists signalisiert eine Kollision mit einem bereits veröffentlichten Run-Verzeichnis.
var ErrRunAlreadyExists = errors.New("Review-Run-Verzeichnis existiert bereits")

// ArtifactDigest dokumentiert Dateiname, Größe und SHA-256-Digest eines Run-Artefakts.
type ArtifactDigest struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ReviewRecord bildet den kanonischen, integritätsgesicherten Entscheidungsrecord (record.json) ab.
// RecordSHA256 wird über alle Entscheidungsfelder ohne RecordSHA256 und ohne UserApproval berechnet,
// sodass UserApproval nachträglich an RunID + RecordSHA256 gebunden werden kann, ohne den Digest
// zu brechen.
type ReviewRecord struct {
	SchemaVersion                 string                     `json:"schemaVersion"`
	RunID                         string                     `json:"runId"`
	RepoID                        string                     `json:"repoId"`
	TaskID                        string                     `json:"taskId"`
	Round                         int                        `json:"round"`
	RecordDir                     string                     `json:"recordDir"`
	CreatedAt                     time.Time                  `json:"createdAt"`
	SnapshotMode                  string                     `json:"snapshotMode"`
	BaseRef                       string                     `json:"baseRef,omitempty"`
	HeadRef                       string                     `json:"headRef,omitempty"`
	BaseSHA                       string                     `json:"baseSha,omitempty"`
	HeadSHA                       string                     `json:"headSha,omitempty"`
	ReviewedHead                  string                     `json:"reviewedHead,omitempty"`
	SnapshotSHA256                string                     `json:"snapshotSha256,omitempty"`
	Stage                         cascade.Stage              `json:"stage"`
	Trigger                       string                     `json:"trigger,omitempty"`
	EffectiveTrigger              string                     `json:"effectiveTrigger,omitempty"`
	Files                         []string                   `json:"files,omitempty"`
	Manifest                      []gitscope.ManifestEntry   `json:"manifest,omitempty"`
	Bundles                       []gitscope.Bundle          `json:"bundles,omitempty"`
	Objective                     string                     `json:"objective,omitempty"`
	SuccessCriteria               []string                   `json:"successCriteria,omitempty"`
	PreviousRunID                 string                     `json:"previousRunId,omitempty"`
	WriterVendors                 []string                   `json:"writerVendors,omitempty"`
	WriterModels                  []string                   `json:"writerModels,omitempty"`
	SelfCheck                     *cascade.SelfCheck         `json:"selfCheck,omitempty"`
	AllowSameVendorDifferentModel bool                       `json:"allowSameVendorDifferentModel,omitempty"`
	SecondReviewerVerified        bool                       `json:"secondReviewerVerified,omitempty"`
	Reviewers                     []ReviewerResult           `json:"reviewers,omitempty"`
	CandidatesTried               []cascade.CandidateAttempt `json:"candidatesTried,omitempty"`
	Verdict                       string                     `json:"verdict"`
	Signals                       *cascade.ReviewSignals     `json:"signals,omitempty"`
	Gaps                          []string                   `json:"gaps,omitempty"`
	CoverageDeficit               bool                       `json:"coverageDeficit"`
	CoverageDeficitReasons        []string                   `json:"coverageDeficitReasons,omitempty"`
	DiffSHA256                    string                     `json:"diffSha256"`
	DiffPatchSHA256               string                     `json:"diffPatchSha256"`
	Artifacts                     []ArtifactDigest           `json:"artifacts,omitempty"`
	BudgetUsage                   BudgetUsage                `json:"budgetUsage"`
	RecordSHA256                  string                     `json:"recordSha256"`
	UserApproval                  *cascade.UserApproval      `json:"userApproval,omitempty"`
}

// EffectiveReviewedHead liefert die zu prüfende Commit-SHA des Reviews.
func (r ReviewRecord) EffectiveReviewedHead() string {
	if s := strings.ToLower(strings.TrimSpace(r.ReviewedHead)); s != "" {
		return s
	}
	return strings.ToLower(strings.TrimSpace(r.HeadSHA))
}

// Clone erstellt eine tiefe Kopie des ReviewRecord.
func (r ReviewRecord) Clone() ReviewRecord {
	cp := r
	cp.Files = slices.Clone(r.Files)
	cp.Manifest = slices.Clone(r.Manifest)
	if len(r.Bundles) > 0 {
		cp.Bundles = make([]gitscope.Bundle, len(r.Bundles))
		for i, b := range r.Bundles {
			cp.Bundles[i] = gitscope.Bundle{
				Name:  b.Name,
				Files: slices.Clone(b.Files),
			}
		}
	} else {
		cp.Bundles = nil
	}
	cp.SuccessCriteria = slices.Clone(r.SuccessCriteria)
	cp.WriterVendors = slices.Clone(r.WriterVendors)
	cp.WriterModels = slices.Clone(r.WriterModels)
	if r.SelfCheck != nil {
		sc := *r.SelfCheck
		cp.SelfCheck = &sc
	}
	if len(r.Reviewers) > 0 {
		cp.Reviewers = make([]ReviewerResult, len(r.Reviewers))
		for i, rev := range r.Reviewers {
			cp.Reviewers[i] = rev.Clone()
		}
	} else {
		cp.Reviewers = nil
	}
	if len(r.CandidatesTried) > 0 {
		cp.CandidatesTried = make([]cascade.CandidateAttempt, len(r.CandidatesTried))
		for i, att := range r.CandidatesTried {
			attCopy := att
			if att.RateLimits != nil {
				attCopy.RateLimits = att.RateLimits.Clone()
			}
			cp.CandidatesTried[i] = attCopy
		}
	} else {
		cp.CandidatesTried = nil
	}
	cp.Signals = cloneReviewSignals(r.Signals)
	cp.Gaps = slices.Clone(r.Gaps)
	cp.CoverageDeficitReasons = slices.Clone(r.CoverageDeficitReasons)
	cp.Artifacts = slices.Clone(r.Artifacts)
	if r.UserApproval != nil {
		ua := *r.UserApproval
		cp.UserApproval = &ua
	}
	return cp
}

func cloneReviewSignals(s *cascade.ReviewSignals) *cascade.ReviewSignals {
	if s == nil {
		return nil
	}
	cp := &cascade.ReviewSignals{}
	if s.ContradictionResolved != nil {
		v := *s.ContradictionResolved
		cp.ContradictionResolved = &v
	}
	if s.ProviderIndependent != nil {
		v := *s.ProviderIndependent
		cp.ProviderIndependent = &v
	}
	if s.CoreAssumptionsVerified != nil {
		v := *s.CoreAssumptionsVerified
		cp.CoreAssumptionsVerified = &v
	}
	return cp
}

// reviewReportFileName liefert den kanonischen Dateinamen review-r<N>.md für Runde round.
func reviewReportFileName(round int) string {
	if round < 1 {
		round = 1
	}
	return fmt.Sprintf("review-r%d.md", round)
}

// isAllowedReviewReportFileName prüft, ob name exakt dem Schema review-r<N>.md (N >= 1) entspricht.
func isAllowedReviewReportFileName(name string) bool {
	if !strings.HasPrefix(name, "review-r") || !strings.HasSuffix(name, ".md") {
		return false
	}
	if strings.ContainsAny(name, `/\:`+"\x00") || filepath.Base(name) != name {
		return false
	}
	numStr := strings.TrimSuffix(strings.TrimPrefix(name, "review-r"), ".md")
	if numStr == "" || strings.HasPrefix(numStr, "0") {
		return false
	}
	n, err := strconv.Atoi(numStr)
	return err == nil && n >= 1
}

// isAllowedArtifactFileName prüft, ob name eine zulässige Run-Artefaktdatei ist.
func isAllowedArtifactFileName(name string) bool {
	if name == RecordFileName || name == DiffPatchFileName {
		return true
	}
	return isAllowedReviewReportFileName(name)
}

// isValidSHA256Hex prüft, ob s ein 64-stelliger hexadezimaler SHA-256-Digest ist.
func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// generateRunID erzeugt eine unveränderliche, kollisionssichere runId im Format
// <timestamp>-<rand> (UTC-Zeitstempel + 8 Bytes crypto/rand als Hex), gültig gemäß ValidatePathSegment.
func generateRunID(now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", fmt.Errorf("Zufallsbytes für runId erzeugen: %w", err)
	}
	id := fmt.Sprintf("%s-%s", now.UTC().Format("20060102T150405Z"), hex.EncodeToString(rnd[:]))
	if err := cascade.ValidatePathSegment("runId", id); err != nil {
		return "", err
	}
	return id, nil
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func canonicalizeRecordForDigest(rec ReviewRecord) ReviewRecord {
	cp := rec.Clone()
	cp.RecordSHA256 = ""
	cp.UserApproval = nil
	if !cp.CreatedAt.IsZero() {
		cp.CreatedAt = cp.CreatedAt.UTC()
	}
	if cp.SelfCheck != nil && !cp.SelfCheck.Timestamp.IsZero() {
		cp.SelfCheck.Timestamp = cp.SelfCheck.Timestamp.UTC()
	}
	if len(cp.Files) == 0 {
		cp.Files = nil
	}
	if len(cp.Manifest) == 0 {
		cp.Manifest = nil
	}
	if len(cp.Bundles) == 0 {
		cp.Bundles = nil
	} else {
		for i := range cp.Bundles {
			if len(cp.Bundles[i].Files) == 0 {
				cp.Bundles[i].Files = nil
			}
		}
	}
	if len(cp.SuccessCriteria) == 0 {
		cp.SuccessCriteria = nil
	}
	if len(cp.WriterVendors) == 0 {
		cp.WriterVendors = nil
	}
	if len(cp.WriterModels) == 0 {
		cp.WriterModels = nil
	}
	if len(cp.Reviewers) == 0 {
		cp.Reviewers = nil
	} else {
		for i := range cp.Reviewers {
			if len(cp.Reviewers[i].Findings) == 0 {
				cp.Reviewers[i].Findings = nil
			}
			if len(cp.Reviewers[i].Gaps) == 0 {
				cp.Reviewers[i].Gaps = nil
			}
			if len(cp.Reviewers[i].CoverageDeficitReasons) == 0 {
				cp.Reviewers[i].CoverageDeficitReasons = nil
			}
		}
	}
	if len(cp.CandidatesTried) == 0 {
		cp.CandidatesTried = nil
	}
	if len(cp.Gaps) == 0 {
		cp.Gaps = nil
	}
	if len(cp.CoverageDeficitReasons) == 0 {
		cp.CoverageDeficitReasons = nil
	}
	if len(cp.Artifacts) == 0 {
		cp.Artifacts = nil
	} else {
		slices.SortFunc(cp.Artifacts, func(a, b ArtifactDigest) int {
			return cmp.Compare(a.Name, b.Name)
		})
	}
	return cp
}

// computeRecordSHA256 berechnet den deterministischen SHA-256-Digest über den vollständigen
// kanonischen Entscheidungsrecord (ohne RecordSHA256 und UserApproval).
func computeRecordSHA256(rec *ReviewRecord) (string, error) {
	if rec == nil {
		return "", errors.New("ReviewRecord darf nicht nil sein")
	}
	canonical := canonicalizeRecordForDigest(*rec)
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("ReviewRecord kanonisch serialisieren: %w", err)
	}
	return sha256HexBytes(raw), nil
}

// verifyRecordDigest prüft fail-closed, ob rec.RecordSHA256 mit dem kanonischen Entscheidungs-Digest übereinstimmt.
func verifyRecordDigest(rec *ReviewRecord) error {
	if rec == nil {
		return errors.New("ReviewRecord darf nicht nil sein")
	}
	expected := strings.ToLower(strings.TrimSpace(rec.RecordSHA256))
	if !isValidSHA256Hex(expected) {
		return fmt.Errorf("ungültiger recordSha256-Digest %q", rec.RecordSHA256)
	}
	actual, err := computeRecordSHA256(rec)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("recordSha256 stimmt nicht überein (erwartet %s, berechnet %s)", expected, actual)
	}
	return nil
}

// validateUserApprovalBinding prüft, ob approval strikt an runID und recordSHA256 gebunden ist.
func validateUserApprovalBinding(approval *cascade.UserApproval, runID, recordSHA256 string) error {
	if approval == nil {
		return errors.New("userApproval fehlt")
	}
	if !approval.Approved {
		return errors.New("userApproval.approved ist false")
	}
	if strings.TrimSpace(approval.RunID) == "" || approval.RunID != runID {
		return fmt.Errorf("userApproval.runId %q passt nicht zu runId %q", approval.RunID, runID)
	}
	gotHash := strings.ToLower(strings.TrimSpace(approval.RecordSHA256))
	wantHash := strings.ToLower(strings.TrimSpace(recordSHA256))
	if !isValidSHA256Hex(gotHash) || gotHash != wantHash {
		return fmt.Errorf("userApproval.recordSha256 %q passt nicht zu recordSha256 %q", approval.RecordSHA256, recordSHA256)
	}
	return nil
}

// PublishRunInput bündelt alle Eingaben für die atomare Ablage eines Review-Laufs.
type PublishRunInput struct {
	Config         cascade.Config
	RepoRoot       string
	Record         ReviewRecord
	DiffPatch      string
	ReviewMarkdown string
	Now            time.Time
}

// PublishRunResult beschreibt die atomar veröffentlichten Artefakte eines Review-Laufs.
type PublishRunResult struct {
	RunDir        string
	RecordPath    string
	DiffPatchPath string
	ReportPath    string
	Record        ReviewRecord
}

// renderReviewMarkdown erzeugt einen kompakten, bereinigten Markdown-Bericht für review-r<N>.md.
func renderReviewMarkdown(rec *ReviewRecord) string {
	if rec == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Review-Bericht (Runde %d)\n\n", max(rec.Round, 1))
	fmt.Fprintf(&b, "- **Run-ID:** `%s`\n", rec.RunID)
	fmt.Fprintf(&b, "- **Task-ID:** `%s`\n", rec.TaskID)
	fmt.Fprintf(&b, "- **Stufe:** `%s`\n", rec.Stage.String())
	fmt.Fprintf(&b, "- **Urteil:** `%s`\n", rec.Verdict)
	fmt.Fprintf(&b, "- **Coverage-Defizit:** `%t`\n", rec.CoverageDeficit)
	if len(rec.CoverageDeficitReasons) > 0 {
		b.WriteString("\n## Coverage-Defizit-Gründe\n\n")
		for _, reason := range rec.CoverageDeficitReasons {
			fmt.Fprintf(&b, "- %s\n", reason)
		}
	}
	if len(rec.Gaps) > 0 {
		b.WriteString("\n## Offene Lücken\n\n")
		for _, gap := range rec.Gaps {
			fmt.Fprintf(&b, "- %s\n", gap)
		}
	}
	for _, rev := range rec.Reviewers {
		fmt.Fprintf(&b, "\n## Reviewer: %s (%s/%s)\n\n", rev.ReviewerID, rev.Provider, rev.Model)
		fmt.Fprintf(&b, "- **Urteil:** `%s`\n", rev.Verdict)
		if rev.ErrorCode != "" {
			fmt.Fprintf(&b, "- **Fehlercode:** `%s`\n", rev.ErrorCode)
		}
		if rev.Summary != "" {
			fmt.Fprintf(&b, "\n%s\n", rev.Summary)
		}
		writeMarkdownFindings(&b, "### Befunde", rev.Findings)
	}
	return redact.Scan(b.String()).Text
}

// PublishRun schreibt record.json, diff.patch und review-r<N>.md nach Sanitisierung in ein
// Staging-Temp-Verzeichnis (Sync+Close) und veröffentlicht es atomar per os.Rename nach
// <recordDir>/<task-id>/runs/<runId>/. Existiert der Zielordner bereits, bricht PublishRun
// fail-loud mit ErrRunAlreadyExists ab und räumt das Temp-Verzeichnis rückstandsfrei auf.
func PublishRun(input PublishRunInput) (PublishRunResult, error) {
	if err := input.Config.Validate(); err != nil {
		return PublishRunResult{}, err
	}
	rec := input.Record.Clone()

	now := input.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	if rec.SchemaVersion == "" {
		rec.SchemaVersion = RecordSchemaVersion
	}
	if rec.Round < 0 {
		return PublishRunResult{}, fmt.Errorf("review.round darf nicht negativ sein (bekam %d)", rec.Round)
	}
	if rec.Round == 0 {
		rec.Round = 1
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	} else {
		rec.CreatedAt = rec.CreatedAt.UTC()
	}
	rec.RecordDir = input.Config.RecordDir

	if strings.TrimSpace(rec.RunID) == "" {
		genID, err := generateRunID(now)
		if err != nil {
			return PublishRunResult{}, err
		}
		rec.RunID = genID
	} else if err := cascade.ValidatePathSegment("runId", rec.RunID); err != nil {
		return PublishRunResult{}, err
	}

	if err := cascade.ValidatePathSegment("task-id", rec.TaskID); err != nil {
		return PublishRunResult{}, err
	}
	if input.Config.RecordDir == cascade.RecordDirHome || rec.RepoID != "" {
		if err := cascade.ValidatePathSegment("repo-id", rec.RepoID); err != nil {
			return PublishRunResult{}, err
		}
	}

	baseDir, err := resolveRecordBaseDir(input.Config, input.RepoRoot)
	if err != nil {
		return PublishRunResult{}, err
	}
	targetDir, err := input.Config.ResolveRunDir(input.RepoRoot, rec.RepoID, rec.TaskID, rec.RunID)
	if err != nil {
		return PublishRunResult{}, err
	}
	if err := ensureNoSymlinkWithinBase(baseDir, targetDir); err != nil {
		return PublishRunResult{}, err
	}

	// Alle Inhalte vor Persistierung strikt durch SanitizeAndScan bereinigen.
	sanRec := sanitizeRecordCopy(&rec)
	rec = *sanRec

	sanDiff := redact.Scan(input.DiffPatch).Text
	diffBytes := []byte(sanDiff)
	diffPatchSHA := sha256HexBytes(diffBytes)
	rec.DiffPatchSHA256 = diffPatchSHA
	if strings.TrimSpace(rec.DiffSHA256) == "" {
		rec.DiffSHA256 = diffPatchSHA
	}

	reportName := reviewReportFileName(rec.Round)
	rawReport := input.ReviewMarkdown
	if strings.TrimSpace(rawReport) == "" {
		rawReport = renderReviewMarkdown(&rec)
	}
	sanReport := redact.Scan(rawReport).Text
	reportBytes := []byte(sanReport)
	reportSHA := sha256HexBytes(reportBytes)

	for i := range rec.Reviewers {
		if rec.Reviewers[i].ReportFile == "" {
			rec.Reviewers[i].ReportFile = reportName
		}
		if rec.Reviewers[i].ReportFile == reportName {
			rec.Reviewers[i].ReportSHA256 = reportSHA
		}
	}

	rec.Artifacts = []ArtifactDigest{
		{
			Name:   DiffPatchFileName,
			SHA256: diffPatchSHA,
			Size:   int64(len(diffBytes)),
		},
		{
			Name:   reportName,
			SHA256: reportSHA,
			Size:   int64(len(reportBytes)),
		},
	}
	slices.SortFunc(rec.Artifacts, func(a, b ArtifactDigest) int {
		return cmp.Compare(a.Name, b.Name)
	})

	digest, err := computeRecordSHA256(&rec)
	if err != nil {
		return PublishRunResult{}, err
	}
	rec.RecordSHA256 = digest

	if rec.UserApproval != nil && rec.UserApproval.Approved {
		if err := validateUserApprovalBinding(rec.UserApproval, rec.RunID, rec.RecordSHA256); err != nil {
			return PublishRunResult{}, err
		}
	}

	recordBytes, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return PublishRunResult{}, fmt.Errorf("record.json serialisieren: %w", err)
	}
	recordBytes = append(recordBytes, '\n')

	runsDir := filepath.Dir(targetDir)
	dirPerm := os.FileMode(0o755)
	filePerm := os.FileMode(0o644)
	if input.Config.RecordDir == cascade.RecordDirHome {
		dirPerm = 0o700
		filePerm = 0o600
	}

	if err := os.MkdirAll(runsDir, dirPerm); err != nil {
		return PublishRunResult{}, fmt.Errorf("Runs-Verzeichnis %q anlegen: %w", runsDir, err)
	}
	if err := ensureNoSymlinkWithinBase(baseDir, runsDir); err != nil {
		return PublishRunResult{}, err
	}

	// Schnelle Vorab-Kollisionsprüfung vor dem Staging.
	if _, statErr := os.Lstat(targetDir); statErr == nil {
		return PublishRunResult{}, fmt.Errorf("%w: %s", ErrRunAlreadyExists, targetDir)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return PublishRunResult{}, statErr
	}

	tmpDir, err := os.MkdirTemp(runsDir, ".tmp-run-*")
	if err != nil {
		return PublishRunResult{}, fmt.Errorf("Staging-Verzeichnis anlegen: %w", err)
	}
	if err := os.Chmod(tmpDir, dirPerm); err != nil {
		_ = os.RemoveAll(tmpDir)
		return PublishRunResult{}, err
	}

	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := writeRegularFileSync(filepath.Join(tmpDir, DiffPatchFileName), diffBytes, filePerm); err != nil {
		return PublishRunResult{}, err
	}
	if err := writeRegularFileSync(filepath.Join(tmpDir, reportName), reportBytes, filePerm); err != nil {
		return PublishRunResult{}, err
	}
	if err := writeRegularFileSync(filepath.Join(tmpDir, RecordFileName), recordBytes, filePerm); err != nil {
		return PublishRunResult{}, err
	}
	_ = syncDirBestEffort(tmpDir)

	// Atomare Veröffentlichung unter Verzeichnis-Lock verhindert Race-Conditions und
	// stilles Überschreiben eines bereits existierenden (auch leeren) Zielordners.
	publishErr := core.Locked(runsDir, func() error {
		if _, err := os.Lstat(targetDir); err == nil {
			return fmt.Errorf("%w: %s", ErrRunAlreadyExists, targetDir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(tmpDir, targetDir); err != nil {
			return fmt.Errorf("atomarer Rename nach %q fehlgeschlagen: %w", targetDir, err)
		}
		published = true
		_ = syncDirBestEffort(runsDir)
		return nil
	})
	if publishErr != nil {
		return PublishRunResult{}, publishErr
	}

	return PublishRunResult{
		RunDir:        targetDir,
		RecordPath:    filepath.Join(targetDir, RecordFileName),
		DiffPatchPath: filepath.Join(targetDir, DiffPatchFileName),
		ReportPath:    filepath.Join(targetDir, reportName),
		Record:        rec,
	}, nil
}

// AttachUserApproval bindet eine Benutzerfreigabe strikt an runId + recordSha256 eines bereits
// veröffentlichten Runs und aktualisiert record.json atomar, ohne den kanonischen Entscheidungs-Digest
// zu verändern.
func AttachUserApproval(cfg cascade.Config, repoRoot, repoID, taskID, runID string, approval cascade.UserApproval) (*ReviewRecord, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	baseDir, err := resolveRecordBaseDir(cfg, repoRoot)
	if err != nil {
		return nil, err
	}
	runDir, err := cfg.ResolveRunDir(repoRoot, repoID, taskID, runID)
	if err != nil {
		return nil, err
	}
	if err := ensureNoSymlinkWithinBase(baseDir, runDir); err != nil {
		return nil, err
	}
	info, err := os.Lstat(runDir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("Run-Verzeichnis %q ist kein reguläres Verzeichnis", runDir)
	}

	var updated ReviewRecord
	err = core.Locked(runDir, func() error {
		recordPath := filepath.Join(runDir, RecordFileName)
		if err := ensureNoSymlinkWithinBase(baseDir, recordPath); err != nil {
			return err
		}
		raw, err := readRegularFileBounded(recordPath, 4*1024*1024)
		if err != nil {
			return err
		}
		var rec ReviewRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return fmt.Errorf("record.json parsen: %w", err)
		}
		if rec.RunID != runID {
			return fmt.Errorf("record.json runId %q passt nicht zu %q", rec.RunID, runID)
		}
		if err := verifyRecordDigest(&rec); err != nil {
			return err
		}

		ua := approval
		ua.ApprovedBy = redact.Scan(ua.ApprovedBy).Text
		ua.OverrideReason = redact.Scan(ua.OverrideReason).Text
		if !ua.ApprovedAt.IsZero() {
			ua.ApprovedAt = ua.ApprovedAt.UTC()
		}
		if err := validateUserApprovalBinding(&ua, rec.RunID, rec.RecordSHA256); err != nil {
			return err
		}

		rec.UserApproval = &ua
		if err := verifyRecordDigest(&rec); err != nil {
			return fmt.Errorf("interner Fehler: userApproval hat Entscheidungs-Digest verändert: %w", err)
		}

		outBytes, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return err
		}
		outBytes = append(outBytes, '\n')

		filePerm := os.FileMode(0o644)
		if cfg.RecordDir == cascade.RecordDirHome {
			filePerm = 0o600
		}
		tmpFile, err := os.CreateTemp(runDir, ".tmp-record-*.json")
		if err != nil {
			return err
		}
		tmpName := tmpFile.Name()
		renamed := false
		defer func() {
			if !renamed {
				_ = os.Remove(tmpName)
			}
		}()
		if err := tmpFile.Chmod(filePerm); err != nil {
			_ = tmpFile.Close()
			return err
		}
		if _, err := tmpFile.Write(outBytes); err != nil {
			_ = tmpFile.Close()
			return err
		}
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			return err
		}
		if err := tmpFile.Close(); err != nil {
			return err
		}
		if err := os.Rename(tmpName, recordPath); err != nil {
			return err
		}
		renamed = true
		_ = syncDirBestEffort(runDir)
		updated = rec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

func writeRegularFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return fmt.Errorf("Artefakt %q öffnen: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("Artefakt %q schreiben: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("Artefakt %q synchronisieren: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("Artefakt %q schließen: %w", path, err)
	}
	return nil
}

func syncDirBestEffort(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func writeMarkdownFindings(b *strings.Builder, heading string, findings []ReviewFinding) {
	if len(findings) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s\n\n", heading)
	for _, f := range findings {
		loc := f.File
		if f.Line > 0 && loc != "" {
			loc = fmt.Sprintf("%s:%d", loc, f.Line)
		}
		if loc != "" {
			fmt.Fprintf(b, "- **[%s]** `%s`: %s\n", f.Severity, loc, f.Detail)
		} else {
			fmt.Fprintf(b, "- **[%s]** %s\n", f.Severity, f.Detail)
		}
	}
}
