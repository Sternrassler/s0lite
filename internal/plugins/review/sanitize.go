package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
)

const (
	// RedactedPlaceholder ersetzt erkannte Secrets und Zugangsdaten bei der Sanitisierung.
	RedactedPlaceholder = redact.Placeholder

	// MaxPreviousRecordBytes begrenzt die zulässige Dateigröße für ein geladenes previousRecord (64 KiB).
	MaxPreviousRecordBytes = 64 * 1024
)

// SanitizeFinding dokumentiert eine ausgelöste Secret-Redaktionsregel ohne Klartext-Leak.
type SanitizeFinding = redact.Finding

// SanitizeResult beschreibt das Ergebnis von SanitizeAndScan.
type SanitizeResult = redact.Result

// SanitizeAndScan erkennt und redigiert bekannte Secret-, Token-, Key- und Zugangsdatenmuster
// idempotent und gibt den bereinigten Text samt geheimnisfreiem Befundbericht zurück.
func SanitizeAndScan(input string) SanitizeResult {
	return redact.Scan(input)
}

// SanitizeStrings bereinigt alle Zeichenketten in items mittels SanitizeAndScan.
func SanitizeStrings(items []string) ([]string, bool) {
	return redact.Strings(items)
}

// SanitizeHTTPError bildet beliebige Transport-/HTTP-Fehler auf einen geheimnisfreien,
// strukturierten Fehlercode ab (für *llm.HTTPError ausschließlich via SanitizedCode()).
func SanitizeHTTPError(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *llm.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		code := strings.TrimSpace(httpErr.SanitizedCode())
		if code != "" {
			return code
		}
		return llm.SanitizedHTTPErrorCode(httpErr.StatusCode)
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "timeout"
		}
		return "network_error"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, llm.ErrUnavailable) {
		return "network_error"
	}
	if errors.Is(err, ErrDisallowedTool) {
		return "disallowed_tool"
	}
	return "error"
}

// sanitizeRecordCopy erstellt eine bereinigte Kopie von rec ohne Klartext-Secrets.
func sanitizeRecordCopy(rec *ReviewRecord) (*ReviewRecord, bool) {
	if rec == nil {
		return nil, false
	}
	cp := rec.Clone()
	redacted := false

	apply := func(s *string) {
		if s == nil || *s == "" {
			return
		}
		res := SanitizeAndScan(*s)
		*s = res.Text
		if res.Redacted {
			redacted = true
		}
	}

	apply(&cp.Objective)
	if len(cp.SuccessCriteria) > 0 {
		san, r := SanitizeStrings(cp.SuccessCriteria)
		cp.SuccessCriteria = san
		redacted = redacted || r
	}
	if len(cp.Gaps) > 0 {
		san, r := SanitizeStrings(cp.Gaps)
		cp.Gaps = san
		redacted = redacted || r
	}
	if len(cp.CoverageDeficitReasons) > 0 {
		san, r := SanitizeStrings(cp.CoverageDeficitReasons)
		cp.CoverageDeficitReasons = san
		redacted = redacted || r
	}
	if cp.SelfCheck != nil {
		apply(&cp.SelfCheck.Command)
	}
	if cp.UserApproval != nil {
		apply(&cp.UserApproval.ApprovedBy)
		apply(&cp.UserApproval.OverrideReason)
	}
	for i := range cp.Reviewers {
		apply(&cp.Reviewers[i].Summary)
		apply(&cp.Reviewers[i].ReportMarkdown)
		apply(&cp.Reviewers[i].RawResponse)
		if len(cp.Reviewers[i].Gaps) > 0 {
			san, r := SanitizeStrings(cp.Reviewers[i].Gaps)
			cp.Reviewers[i].Gaps = san
			redacted = redacted || r
		}
		if len(cp.Reviewers[i].CoverageDeficitReasons) > 0 {
			san, r := SanitizeStrings(cp.Reviewers[i].CoverageDeficitReasons)
			cp.Reviewers[i].CoverageDeficitReasons = san
			redacted = redacted || r
		}
		for j := range cp.Reviewers[i].Findings {
			apply(&cp.Reviewers[i].Findings[j].Title)
			apply(&cp.Reviewers[i].Findings[j].Detail)
		}
	}
	for i := range cp.CandidatesTried {
		apply(&cp.CandidatesTried[i].Reason)
	}
	return &cp, redacted
}

// resolveRecordBaseDir liefert das zulässige Basisverzeichnis für Review-Nachweise.
func resolveRecordBaseDir(cfg Config, repoRoot string) (string, error) {
	dirKind, ok := parseRecordDir(cfg.RecordDir)
	if !ok {
		return "", fmt.Errorf("review.recordDir: ungültiger Wert %q (erlaubt: home, repo)", cfg.RecordDir)
	}
	switch dirKind {
	case RecordDirHome:
		return filepath.Clean(filepath.Join(core.Home(), "reviews")), nil
	case RecordDirRepo:
		if strings.TrimSpace(repoRoot) == "" {
			return "", errors.New("repoRoot darf bei recordDir=repo nicht leer sein")
		}
		return filepath.Clean(filepath.Join(filepath.Clean(repoRoot), "docs", "reviews")), nil
	default:
		return "", fmt.Errorf("review.recordDir: ungültiger Wert %q", cfg.RecordDir)
	}
}

// ensureNoSymlinkWithinBase prüft, dass target innerhalb von baseDir liegt und weder baseDir
// noch irgendein Pfadbestandteil darunter ein Symlink ist.
func ensureNoSymlinkWithinBase(baseDir, target string) error {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil {
		return fmt.Errorf("Pfadprüfung fehlgeschlagen: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("Pfad %q verlässt Basisverzeichnis %q", target, baseDir)
	}

	if info, err := os.Lstat(cleanBase); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Basisverzeichnis %q darf kein Symlink sein", cleanBase)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if rel == "." {
		return nil
	}

	cur := cleanBase
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return fmt.Errorf("Pfad-Traversal in %q unzulässig", target)
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("Symlink im Pfad %q unzulässig", cur)
		}
	}
	return nil
}

// readRegularFileBounded liest eine reguläre Datei ohne Symlink-Verfolgung und mit striktem Größenlimit.
func readRegularFileBounded(fullPath string, maxBytes int64) ([]byte, error) {
	linfo, err := os.Lstat(fullPath)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("Symlink %q ist unzulässig", fullPath)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("Datei %q ist keine reguläre Datei", fullPath)
	}
	if maxBytes > 0 && linfo.Size() > maxBytes {
		return nil, fmt.Errorf("Datei %q überschreitet Größenlimit von %d Bytes (%d Bytes)", fullPath, maxBytes, linfo.Size())
	}

	f, err := os.OpenFile(fullPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("Symlink %q ist unzulässig", fullPath)
		}
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return nil, fmt.Errorf("Datei %q ist keine reguläre Datei oder wurde ersetzt", fullPath)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("Datei %q überschreitet Größenlimit von %d Bytes (%d Bytes)", fullPath, maxBytes, info.Size())
	}

	var r io.Reader = f
	if maxBytes > 0 {
		r = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("Datei %q überschreitet Größenlimit von %d Bytes", fullPath, maxBytes)
	}
	return data, nil
}

// LoadPreviousRecord lädt ein vorheriges Review-Record ausschließlich dann, wenn
// previousRunId, repoId und taskId zum aufgelösten Nachweispfad (Config.ResolveRunDir) passen,
// alle Pfadbestandteile frei von Symlinks/Traversal sind, record.json regulär und <= 64 KiB ist
// und der kanonische recordSha256-Digest verifiziert wurde. Der zurückgegebene Record ist
// per SanitizeAndScan bereinigt.
func LoadPreviousRecord(cfg Config, repoRoot, repoID, taskID, previousRunID string) (*ReviewRecord, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := ValidatePathSegment("repo-id", repoID); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	if err := ValidatePathSegment("task-id", taskID); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	if err := ValidatePathSegment("runId", previousRunID); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}

	baseDir, err := resolveRecordBaseDir(cfg, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	runDir, err := cfg.ResolveRunDir(repoRoot, repoID, taskID, previousRunID)
	if err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	if err := ensureNoSymlinkWithinBase(baseDir, runDir); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}
	runInfo, err := os.Lstat(runDir)
	if err != nil {
		return nil, fmt.Errorf("previousRecord-Verzeichnis %q nicht lesbar: %w", runDir, err)
	}
	if runInfo.Mode()&os.ModeSymlink != 0 || !runInfo.IsDir() {
		return nil, fmt.Errorf("previousRecord-Verzeichnis %q ist kein reguläres Verzeichnis", runDir)
	}

	recordPath := filepath.Join(runDir, RecordFileName)
	if err := ensureNoSymlinkWithinBase(baseDir, recordPath); err != nil {
		return nil, fmt.Errorf("previousRecord: %w", err)
	}

	raw, err := readRegularFileBounded(recordPath, MaxPreviousRecordBytes)
	if err != nil {
		return nil, fmt.Errorf("previousRecord lesen fehlgeschlagen: %w", err)
	}

	var rec ReviewRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("previousRecord JSON ungültig: %w", err)
	}

	if rec.RunID != previousRunID {
		return nil, fmt.Errorf("previousRecord: runId %q passt nicht zu erwarteter previousRunId %q", rec.RunID, previousRunID)
	}
	if rec.RepoID != repoID {
		return nil, fmt.Errorf("previousRecord: repoId %q passt nicht zu erwartetem Repo %q", rec.RepoID, repoID)
	}
	if rec.TaskID != taskID {
		return nil, fmt.Errorf("previousRecord: taskId %q passt nicht zu erwarteter taskId %q", rec.TaskID, taskID)
	}
	if err := VerifyRecordDigest(&rec); err != nil {
		return nil, fmt.Errorf("previousRecord: Integritätsprüfung fehlgeschlagen: %w", err)
	}

	sanitized, _ := sanitizeRecordCopy(&rec)
	return sanitized, nil
}

// FormatPreviousRecordForPrompt serialisiert ein geladenes previousRecord kompakt und
// garantiert secret-bereinigt für den externen Reviewer-Handoff.
func FormatPreviousRecordForPrompt(rec *ReviewRecord) (string, SanitizeResult, error) {
	if rec == nil {
		return "", SanitizeResult{}, nil
	}
	sanitized, _ := sanitizeRecordCopy(rec)
	type compactFinding struct {
		Severity string `json:"severity"`
		File     string `json:"file,omitempty"`
		Line     int    `json:"line,omitempty"`
		Title    string `json:"title"`
		Detail   string `json:"detail,omitempty"`
	}
	type compactReviewer struct {
		ReviewerID string           `json:"reviewerId,omitempty"`
		Verdict    string           `json:"verdict"`
		Findings   []compactFinding `json:"findings,omitempty"`
		Gaps       []string         `json:"gaps,omitempty"`
	}
	compactReviewers := make([]compactReviewer, 0, len(sanitized.Reviewers))
	for _, r := range sanitized.Reviewers {
		if len(r.Findings) == 0 && len(r.Gaps) == 0 && r.Verdict == VerdictErfuellt {
			continue
		}
		cf := make([]compactFinding, 0, len(r.Findings))
		for _, f := range r.Findings {
			cf = append(cf, compactFinding{
				Severity: f.Severity,
				File:     f.File,
				Line:     f.Line,
				Title:    f.Title,
				Detail:   f.Detail,
			})
		}
		compactReviewers = append(compactReviewers, compactReviewer{
			ReviewerID: r.ReviewerID,
			Verdict:    r.Verdict,
			Findings:   cf,
			Gaps:       slices.Clone(r.Gaps),
		})
	}
	summary := struct {
		RunID           string            `json:"runId"`
		Round           int               `json:"round"`
		Verdict         string            `json:"verdict"`
		ReviewedHead    string            `json:"reviewedHead,omitempty"`
		Gaps            []string          `json:"gaps,omitempty"`
		CoverageDeficit bool              `json:"coverageDeficit,omitempty"`
		Reviewers       []compactReviewer `json:"reviewers,omitempty"`
	}{
		RunID:           sanitized.RunID,
		Round:           sanitized.Round,
		Verdict:         sanitized.Verdict,
		ReviewedHead:    sanitized.ReviewedHead,
		Gaps:            slices.Clone(sanitized.Gaps),
		CoverageDeficit: sanitized.CoverageDeficit,
		Reviewers:       compactReviewers,
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return "", SanitizeResult{}, err
	}
	res := SanitizeAndScan(string(raw))
	return res.Text, res, nil
}
