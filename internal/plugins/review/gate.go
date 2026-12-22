package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxVerifyArtifactBytes = 32 * 1024 * 1024

// VerifyRequest bündelt alle Eingaben für die fail-closed Abschlussprüfung im Verify-Gate.
type VerifyRequest struct {
	Config   Config
	RepoRoot string
	RepoID   string
	TaskID   string
	RunID    string
	HeadRef  string
}

// VerifyResult dokumentiert das Ergebnis des Verify-Gates inklusive aller festgestellten Verstöße.
type VerifyResult struct {
	Passed           bool          `json:"passed"`
	Record           *ReviewRecord `json:"record,omitempty"`
	StageDecision    StageDecision `json:"stageDecision"`
	RunDir           string        `json:"runDir,omitempty"`
	CurrentHeadSHA   string        `json:"currentHeadSha,omitempty"`
	ArtifactFollowUp bool          `json:"artifactFollowUp,omitempty"`
	Violations       []string      `json:"violations,omitempty"`
}

// Verify prüft einen veröffentlichten Review-Run strikt fail-closed auf:
//   - reguläre Artefakte ohne Symlinks/Traversal, recordSha256 und Datei-Digests,
//   - Ablehnung von working-tree im finalen Verify,
//   - striktes Verbot von erfuellt bei coverageDeficit: true,
//   - Urteilskonsistenz via AggregateVerdicts,
//   - userApproval-Bindung an runId + recordSha256,
//   - Stufenpflichten via EvaluateStage,
//   - Commit-Bindung reviewedHead == HEAD (Ausnahme ausschließlich für reguläre,
//     integritätsgeprüfte Artefakt-Folgecommits unter recordDir: "repo").
func Verify(ctx context.Context, req VerifyRequest) (VerifyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var res VerifyResult

	if err := req.Config.Validate(); err != nil {
		return failVerify(res, err.Error())
	}
	if err := ValidatePathSegment("task-id", req.TaskID); err != nil {
		return failVerify(res, err.Error())
	}
	if err := ValidatePathSegment("runId", req.RunID); err != nil {
		return failVerify(res, err.Error())
	}
	if req.Config.RecordDir == RecordDirHome || req.RepoID != "" {
		if err := ValidatePathSegment("repo-id", req.RepoID); err != nil {
			return failVerify(res, err.Error())
		}
	}

	baseDir, err := resolveRecordBaseDir(req.Config, req.RepoRoot)
	if err != nil {
		return failVerify(res, err.Error())
	}
	runDir, err := req.Config.ResolveRunDir(req.RepoRoot, req.RepoID, req.TaskID, req.RunID)
	if err != nil {
		return failVerify(res, err.Error())
	}
	res.RunDir = runDir

	if err := ensureNoSymlinkWithinBase(baseDir, runDir); err != nil {
		return failVerify(res, err.Error())
	}
	runInfo, err := os.Lstat(runDir)
	if err != nil {
		return failVerify(res, fmt.Sprintf("Run-Verzeichnis %q nicht lesbar: %v", runDir, err))
	}
	if runInfo.Mode()&os.ModeSymlink != 0 || !runInfo.IsDir() {
		return failVerify(res, fmt.Sprintf("Run-Verzeichnis %q ist kein reguläres Verzeichnis", runDir))
	}

	// Keine Symlinks im Run-Verzeichnis tolerieren.
	dirEntries, err := os.ReadDir(runDir)
	if err != nil {
		return failVerify(res, fmt.Sprintf("Run-Verzeichnis %q lesen fehlgeschlagen: %v", runDir, err))
	}
	for _, de := range dirEntries {
		entryPath := filepath.Join(runDir, de.Name())
		info, statErr := os.Lstat(entryPath)
		if statErr != nil {
			return failVerify(res, fmt.Sprintf("Artefakt %q prüfen fehlgeschlagen: %v", de.Name(), statErr))
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return failVerify(res, fmt.Sprintf("Symlink-Artefakt %q im Run-Verzeichnis unzulässig", de.Name()))
		}
	}

	recordPath := filepath.Join(runDir, RecordFileName)
	if err := ensureNoSymlinkWithinBase(baseDir, recordPath); err != nil {
		return failVerify(res, err.Error())
	}
	recordRaw, err := readRegularFileBounded(recordPath, maxVerifyArtifactBytes)
	if err != nil {
		return failVerify(res, fmt.Sprintf("record.json nicht regulär lesbar: %v", err))
	}
	recordDiskSHA := sha256HexBytes(recordRaw)

	var rec ReviewRecord
	if err := json.Unmarshal(recordRaw, &rec); err != nil {
		return failVerify(res, fmt.Sprintf("record.json ungültig: %v", err))
	}
	res.Record = &rec

	// Identitäts- und Digest-Prüfung.
	if rec.RunID != req.RunID {
		res.Violations = append(res.Violations, fmt.Sprintf("record.runId %q passt nicht zu %q", rec.RunID, req.RunID))
	}
	if rec.TaskID != req.TaskID {
		res.Violations = append(res.Violations, fmt.Sprintf("record.taskId %q passt nicht zu %q", rec.TaskID, req.TaskID))
	}
	if req.RepoID != "" && rec.RepoID != req.RepoID {
		res.Violations = append(res.Violations, fmt.Sprintf("record.repoId %q passt nicht zu %q", rec.RepoID, req.RepoID))
	}
	if rec.RecordDir != req.Config.RecordDir {
		res.Violations = append(res.Violations, fmt.Sprintf("record.recordDir %q passt nicht zu konfiguriertem recordDir %q", rec.RecordDir, req.Config.RecordDir))
	}
	if rec.Round < 1 {
		res.Violations = append(res.Violations, fmt.Sprintf("record.round %d muss >= 1 sein", rec.Round))
	}
	if err := VerifyRecordDigest(&rec); err != nil {
		res.Violations = append(res.Violations, err.Error())
	}

	// Alle Artefaktdateien regulär und integritätsgeprüft verifizieren.
	verifiedArtifactSHAs := map[string]string{
		RecordFileName: recordDiskSHA,
	}
	seenArtifacts := make(map[string]struct{}, len(rec.Artifacts))
	hasDiffPatch := false
	hasRoundReport := false
	expectedReportName := ReviewReportFileName(rec.Round)

	for _, art := range rec.Artifacts {
		if art.Name == RecordFileName || !IsAllowedArtifactFileName(art.Name) {
			res.Violations = append(res.Violations, fmt.Sprintf("unzulässiger Artefaktname %q in record.artifacts", art.Name))
			continue
		}
		if _, dup := seenArtifacts[art.Name]; dup {
			res.Violations = append(res.Violations, fmt.Sprintf("doppelter Artefakteintrag %q in record.artifacts", art.Name))
			continue
		}
		seenArtifacts[art.Name] = struct{}{}

		if !IsValidSHA256Hex(art.SHA256) {
			res.Violations = append(res.Violations, fmt.Sprintf("ungültiger SHA-256-Digest für Artefakt %q", art.Name))
			continue
		}
		artPath := filepath.Join(runDir, art.Name)
		if err := ensureNoSymlinkWithinBase(baseDir, artPath); err != nil {
			res.Violations = append(res.Violations, err.Error())
			continue
		}
		artRaw, readErr := readRegularFileBounded(artPath, maxVerifyArtifactBytes)
		if readErr != nil {
			res.Violations = append(res.Violations, fmt.Sprintf("Artefakt %q nicht regulär lesbar: %v", art.Name, readErr))
			continue
		}
		actualSHA := sha256HexBytes(artRaw)
		if !strings.EqualFold(actualSHA, art.SHA256) {
			res.Violations = append(res.Violations, fmt.Sprintf("Digest-Abweichung bei Artefakt %q (erwartet %s, tatsächlich %s)", art.Name, art.SHA256, actualSHA))
			continue
		}
		if art.Size >= 0 && int64(len(artRaw)) != art.Size {
			res.Violations = append(res.Violations, fmt.Sprintf("Größenabweichung bei Artefakt %q (erwartet %d, tatsächlich %d)", art.Name, art.Size, len(artRaw)))
			continue
		}
		verifiedArtifactSHAs[art.Name] = actualSHA

		if art.Name == DiffPatchFileName {
			hasDiffPatch = true
			if !strings.EqualFold(actualSHA, strings.TrimSpace(rec.DiffPatchSHA256)) {
				res.Violations = append(res.Violations, "diff.patch-Digest stimmt nicht mit record.diffPatchSha256 überein")
			}
		}
		if art.Name == expectedReportName {
			hasRoundReport = true
		}
	}

	if !hasDiffPatch {
		res.Violations = append(res.Violations, "Pflichtartefakt diff.patch fehlt oder ist nicht integritätsgeprüft")
	}
	if !hasRoundReport {
		res.Violations = append(res.Violations, fmt.Sprintf("Pflichtartefakt %s fehlt oder ist nicht integritätsgeprüft", expectedReportName))
	}

	// Reviewer-spezifische Report-Digests prüfen.
	for _, rev := range rec.Reviewers {
		if rev.ReportFile == "" && rev.ReportSHA256 == "" {
			continue
		}
		if !IsAllowedReviewReportFileName(rev.ReportFile) {
			res.Violations = append(res.Violations, fmt.Sprintf("unzulässiger Report-Dateiname %q bei Reviewer %q", rev.ReportFile, rev.ReviewerID))
			continue
		}
		verifiedSHA, ok := verifiedArtifactSHAs[rev.ReportFile]
		if !ok {
			res.Violations = append(res.Violations, fmt.Sprintf("Report-Datei %q von Reviewer %q fehlt in verifizierten Artefakten", rev.ReportFile, rev.ReviewerID))
			continue
		}
		if rev.ReportSHA256 != "" && !strings.EqualFold(verifiedSHA, strings.TrimSpace(rev.ReportSHA256)) {
			res.Violations = append(res.Violations, fmt.Sprintf("Report-Digest von Reviewer %q weicht von %q ab", rev.ReviewerID, rev.ReportFile))
		}
	}

	// Finales Verify erfordert Commit-Modus (working-tree wird strikt abgelehnt).
	if rec.SnapshotMode != SnapshotModeCommit {
		res.Violations = append(res.Violations, fmt.Sprintf("finales Verify erfordert snapshotMode=%q (bekam %q)", SnapshotModeCommit, rec.SnapshotMode))
	}

	// Coverage-Defizit-Sperre: bei coverageDeficit: true ist erfuellt strikt verboten.
	hasCoverageDeficit := rec.CoverageDeficit
	for _, rev := range rec.Reviewers {
		if rev.CoverageDeficit {
			hasCoverageDeficit = true
			break
		}
	}
	if hasCoverageDeficit {
		if strings.EqualFold(strings.TrimSpace(rec.Verdict), VerdictErfuellt) {
			res.Violations = append(res.Violations, "coverageDeficit: true verbietet Urteil erfuellt")
		} else {
			res.Violations = append(res.Violations, "coverageDeficit: true blockiert Freigabe im Verify-Gate")
		}
	}

	// Urteilskonsistenz über AggregateVerdicts prüfen.
	recRank, normRecVerdict, recVerdictValid := verdictSeverityRank(rec.Verdict)
	if !recVerdictValid {
		res.Violations = append(res.Violations, fmt.Sprintf("ungültiges Gesamturteil %q in record.json", rec.Verdict))
	}
	if len(rec.Reviewers) > 0 {
		verdicts := make([]string, len(rec.Reviewers))
		for i, rev := range rec.Reviewers {
			verdicts[i] = rev.Verdict
		}
		aggVerdict, aggErr := AggregateVerdicts(verdicts...)
		if aggErr != nil {
			res.Violations = append(res.Violations, fmt.Sprintf("Urteilsaggregation fehlgeschlagen: %v", aggErr))
		} else if recVerdictValid {
			aggRank, _, _ := verdictSeverityRank(aggVerdict)
			if recRank < aggRank {
				res.Violations = append(res.Violations, fmt.Sprintf("inkonsistentes Gesamturteil %q ist milder als aggregiertes Reviewer-Urteil %q", normRecVerdict, aggVerdict))
			} else if !hasCoverageDeficit && normRecVerdict != aggVerdict {
				res.Violations = append(res.Violations, fmt.Sprintf("inkonsistentes Gesamturteil %q weicht vom aggregierten Reviewer-Urteil %q ab", normRecVerdict, aggVerdict))
			}
		}
	}
	if recVerdictValid && normRecVerdict != VerdictErfuellt {
		res.Violations = append(res.Violations, fmt.Sprintf("Gesamturteil ist %q (Verify-Gate erfordert %q)", normRecVerdict, VerdictErfuellt))
	}

	// userApproval-Bindung an runId + recordSha256 prüfen.
	var effectiveApproval *UserApproval
	if rec.UserApproval != nil {
		if rec.UserApproval.Approved {
			if err := ValidateUserApprovalBinding(rec.UserApproval, rec.RunID, rec.RecordSHA256); err != nil {
				res.Violations = append(res.Violations, err.Error())
			} else {
				uaCopy := *rec.UserApproval
				effectiveApproval = &uaCopy
			}
		}
	}

	// Stufenpflichten via EvaluateStage prüfen.
	stageInput := StageInput{
		Files:                         rec.Files,
		Manifest:                      rec.Manifest,
		Bundles:                       rec.Bundles,
		Trigger:                       rec.Trigger,
		SelfCheck:                     rec.SelfCheck,
		UserApproval:                  effectiveApproval,
		Signals:                       rec.Signals,
		AllowSameVendorDifferentModel: rec.AllowSameVendorDifferentModel,
		SecondReviewerVerified:        rec.SecondReviewerVerified,
	}
	stageDec, stageErr := EvaluateStage(req.Config, stageInput)
	if stageErr != nil {
		res.Violations = append(res.Violations, fmt.Sprintf("Stufenbewertung fehlgeschlagen: %v", stageErr))
	} else {
		res.StageDecision = stageDec
		if !rec.Stage.Valid() {
			res.Violations = append(res.Violations, fmt.Sprintf("ungültige Review-Stufe %d im Record", int(rec.Stage)))
		} else if rec.Stage < stageDec.Stage {
			res.Violations = append(res.Violations, fmt.Sprintf("Record-Stufe %s unterschreitet erforderliche Stufe %s", rec.Stage.String(), stageDec.Stage.String()))
		}
		if err := stageDec.Validate(); err != nil {
			res.Violations = append(res.Violations, err.Error())
		}
		if stageDec.RequiresLLMReview && len(rec.Reviewers) == 0 {
			res.Violations = append(res.Violations, fmt.Sprintf("Stufe %s erfordert mindestens einen ausgeführten Reviewer", stageDec.Stage.String()))
		}
		if stageDec.SecondReviewerRequired {
			if distinctReviewerCount(rec.Reviewers) < 2 {
				res.Violations = append(res.Violations, "Stufe 3 erfordert mindestens zwei unabhängige Reviewer-Ergebnisse")
			}
		}
	}

	// Commit-Bindung reviewedHead == HEAD bzw. strenge Artefakt-Folgecommit-Ausnahme.
	if rec.SnapshotMode == SnapshotModeCommit {
		headRef := strings.TrimSpace(req.HeadRef)
		if headRef == "" {
			headRef = "HEAD"
		}
		if strings.TrimSpace(req.RepoRoot) == "" {
			res.Violations = append(res.Violations, "RepoRoot für HEAD-Prüfung im Commit-Modus erforderlich")
		} else {
			reviewedHead := rec.EffectiveReviewedHead()
			if !IsValidSHA40(reviewedHead) {
				res.Violations = append(res.Violations, fmt.Sprintf("ungültige reviewedHead-SHA %q im Record", reviewedHead))
			} else if rec.HeadSHA != "" && rec.ReviewedHead != "" && !strings.EqualFold(strings.TrimSpace(rec.HeadSHA), strings.TrimSpace(rec.ReviewedHead)) {
				res.Violations = append(res.Violations, fmt.Sprintf("record.headSha %q stimmt nicht mit record.reviewedHead %q überein", rec.HeadSHA, rec.ReviewedHead))
			} else {
				currentHead, headErr := ResolveCommitSHA(ctx, req.RepoRoot, headRef)
				if headErr != nil {
					res.Violations = append(res.Violations, fmt.Sprintf("aktueller HEAD nicht auflösbar: %v", headErr))
				} else {
					res.CurrentHeadSHA = currentHead
					if reviewedHead != currentHead {
						followUpErr := verifyArtifactFollowUpCommit(
							ctx,
							req.Config,
							req.RepoRoot,
							req.TaskID,
							req.RunID,
							reviewedHead,
							currentHead,
							verifiedArtifactSHAs,
						)
						if followUpErr != nil {
							res.Violations = append(res.Violations, followUpErr.Error())
						} else {
							res.ArtifactFollowUp = true
						}
					}
				}
			}
		}
	}

	if len(res.Violations) > 0 {
		res.Passed = false
		return res, fmt.Errorf("Verify-Gate fehlgeschlagen: %s", strings.Join(res.Violations, "; "))
	}

	res.Passed = true
	return res, nil
}

func failVerify(res VerifyResult, msg string) (VerifyResult, error) {
	res.Passed = false
	res.Violations = append(res.Violations, msg)
	return res, errors.New("Verify-Gate fehlgeschlagen: " + msg)
}

func distinctReviewerCount(reviewers []ReviewerResult) int {
	seen := make(map[string]struct{}, len(reviewers))
	for _, rev := range reviewers {
		key := NormalizeVendor(rev.Vendor)
		if key == "" || key == "unknown" {
			key = strings.ToLower(strings.TrimSpace(rev.Provider))
		}
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(rev.ReviewerID))
		}
		if key != "" {
			seen[key] = struct{}{}
		}
	}
	return len(seen)
}

type rawGitDiffEntry struct {
	oldMode string
	newMode string
	oldSHA  string
	newSHA  string
	status  string
	path    string
}

func parseGitDiffRawZ(raw []byte) ([]rawGitDiffEntry, error) {
	tokens := splitNulTokens(raw)
	if len(tokens) == 0 {
		return nil, nil
	}
	if len(tokens)%2 != 0 {
		return nil, fmt.Errorf("unerwartete Token-Anzahl (%d) in git diff --raw -z", len(tokens))
	}
	out := make([]rawGitDiffEntry, 0, len(tokens)/2)
	for i := 0; i < len(tokens); i += 2 {
		meta := tokens[i]
		p := tokens[i+1]
		if !strings.HasPrefix(meta, ":") {
			return nil, fmt.Errorf("ungültiger git diff --raw Header %q", meta)
		}
		fields := strings.Fields(meta[1:])
		if len(fields) != 5 {
			return nil, fmt.Errorf("unvollständiger git diff --raw Header %q", meta)
		}
		out = append(out, rawGitDiffEntry{
			oldMode: fields[0],
			newMode: fields[1],
			oldSHA:  fields[2],
			newSHA:  fields[3],
			status:  fields[4],
			path:    p,
		})
	}
	return out, nil
}

// verifyArtifactFollowUpCommit prüft die enge Ausnahme für Nachfolge-Commits:
//   - ausschließlich unter recordDir: "repo",
//   - reviewedHead ist Vorgänger von currentHead (EnsureAncestor),
//   - alle geänderten Pfade zwischen reviewedHead und currentHead liegen zu 100 % innerhalb der
//     konkreten, regulären (kein Symlink 120000, kein Traversal) und integritätsgeprüften
//     Artefaktdateien (record.json, diff.patch, review-r<N>.md) unter docs/reviews/<task-id>/runs/<runId>/,
//   - die im HEAD-Tree gespeicherten Blobs dieser Artefakte sind regulär und stimmen bytegenau
//     (SHA-256) mit den verifizierten Artefakten überein.
func verifyArtifactFollowUpCommit(
	ctx context.Context,
	cfg Config,
	repoRoot string,
	taskID string,
	runID string,
	reviewedHead string,
	currentHead string,
	verifiedArtifactSHAs map[string]string,
) error {
	if cfg.RecordDir != RecordDirRepo {
		return fmt.Errorf("reviewedHead (%s) weicht von HEAD (%s) ab; Folgecommit-Ausnahme gilt nur bei recordDir=repo", reviewedHead, currentHead)
	}
	if err := EnsureAncestor(ctx, repoRoot, reviewedHead, currentHead); err != nil {
		return fmt.Errorf("reviewedHead (%s) ist kein Vorgänger von HEAD (%s): %w", reviewedHead, currentHead, err)
	}

	extraCfgArgs, err := collectLocalConfigNeutralizationArgs(ctx, repoRoot)
	if err != nil {
		return err
	}

	rawDiff, err := runGitRaw(
		ctx,
		repoRoot,
		extraCfgArgs,
		"--literal-pathspecs",
		"diff",
		"--raw",
		"-z",
		"--no-renames",
		reviewedHead,
		currentHead,
		"--",
	)
	if err != nil {
		return fmt.Errorf("Folgecommit-Diff zwischen %s und %s fehlgeschlagen: %w", reviewedHead, currentHead, err)
	}
	entries, err := parseGitDiffRawZ(rawDiff)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("reviewedHead (%s) weicht von HEAD (%s) ab, aber es wurden keine Artefaktänderungen im Folgecommit gefunden", reviewedHead, currentHead)
	}

	allowedPrefix := fmt.Sprintf("docs/reviews/%s/runs/%s/", taskID, runID)
	allowedPaths := make(map[string]string, len(verifiedArtifactSHAs))
	for name, digest := range verifiedArtifactSHAs {
		if !IsAllowedArtifactFileName(name) {
			continue
		}
		allowedPaths[allowedPrefix+name] = digest
	}

	headTree, err := loadHeadTree(ctx, repoRoot, extraCfgArgs, currentHead)
	if err != nil {
		return fmt.Errorf("HEAD-Tree für Folgecommit-Prüfung nicht lesbar: %w", err)
	}

	var disallowed []string
	for _, entry := range entries {
		if entry.oldMode == "120000" || entry.newMode == "120000" {
			return fmt.Errorf("Symlink (120000) im Folgecommit bei %q blockiert", entry.path)
		}
		if entry.newMode != "100644" && entry.newMode != "100755" {
			return fmt.Errorf("unzulässiger Dateimodus %q im Folgecommit bei %q blockiert", entry.newMode, entry.path)
		}
		normPath, pathErr := ValidateSafeRepoPath(entry.path)
		if pathErr != nil || normPath != entry.path {
			return fmt.Errorf("unzulässiger Pfad %q im Folgecommit blockiert", entry.path)
		}
		expectedSHA, ok := allowedPaths[normPath]
		if !ok {
			disallowed = append(disallowed, normPath)
			continue
		}

		// Zusätzliche Integritätsprüfung des HEAD-Blobs gegen das verifizierte Artefakt.
		treeEntry, exists := headTree[normPath]
		if !exists {
			return fmt.Errorf("Artefakt %q fehlt im HEAD-Tree %s", normPath, currentHead)
		}
		if treeEntry.Mode == "120000" || treeEntry.Type != "blob" || (treeEntry.Mode != "100644" && treeEntry.Mode != "100755") {
			return fmt.Errorf("Artefakt %q ist im HEAD-Tree kein regulärer Blob (%s/%s)", normPath, treeEntry.Type, treeEntry.Mode)
		}
		blobData, blobErr := runGitRaw(ctx, repoRoot, extraCfgArgs, "cat-file", "blob", treeEntry.SHA)
		if blobErr != nil {
			return fmt.Errorf("HEAD-Blob für Artefakt %q nicht lesbar: %w", normPath, blobErr)
		}
		if !strings.EqualFold(sha256HexBytes(blobData), expectedSHA) {
			return fmt.Errorf("HEAD-Blob für Artefakt %q stimmt nicht mit dem integritätsgeprüften Artefakt überein", normPath)
		}
	}

	if len(disallowed) > 0 {
		slices.Sort(disallowed)
		return fmt.Errorf("Folgecommit zwischen %s und %s ändert nicht-artefaktbezogene Pfade: %s", reviewedHead, currentHead, strings.Join(disallowed, ", "))
	}

	return nil
}
