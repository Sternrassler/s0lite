package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type discoveredRun struct {
	runID     string
	round     int
	createdAt time.Time
	modTime   time.Time
}

func listRunsForTask(cfg cascade.Config, repoRoot, repoID, taskID string) ([]discoveredRun, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cascade.ValidatePathSegment("task-id", taskID); err != nil {
		return nil, err
	}
	if cfg.RecordDir == cascade.RecordDirHome || repoID != "" {
		if err := cascade.ValidatePathSegment("repo-id", repoID); err != nil {
			return nil, err
		}
	}
	baseDir, err := resolveRecordBaseDir(cfg, repoRoot)
	if err != nil {
		return nil, err
	}
	dummyDir, err := cfg.ResolveRunDir(repoRoot, repoID, taskID, "placeholder")
	if err != nil {
		return nil, err
	}
	runsDir := filepath.Dir(dummyDir)
	if err := ensureNoSymlinkWithinBase(baseDir, runsDir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var out []discoveredRun
	for _, de := range entries {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if cascade.ValidatePathSegment("runId", name) != nil {
			continue
		}
		runDir := filepath.Join(runsDir, name)
		info, lerr := os.Lstat(runDir)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		recPath := filepath.Join(runDir, RecordFileName)
		recInfo, rerr := os.Lstat(recPath)
		if rerr != nil || recInfo.Mode()&os.ModeSymlink != 0 || !recInfo.Mode().IsRegular() {
			continue
		}
		item := discoveredRun{
			runID:   name,
			modTime: recInfo.ModTime(),
		}
		if rec, loadErr := LoadPreviousRecord(cfg, repoRoot, repoID, taskID, name); loadErr == nil && rec != nil {
			item.round = rec.Round
			item.createdAt = rec.CreatedAt
		}
		out = append(out, item)
	}

	slices.SortFunc(out, func(a, b discoveredRun) int {
		if !a.createdAt.IsZero() && !b.createdAt.IsZero() {
			if c := a.createdAt.Compare(b.createdAt); c != 0 {
				return c
			}
		} else if !a.createdAt.IsZero() != !b.createdAt.IsZero() {
			if a.createdAt.IsZero() {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.round, b.round); c != 0 {
			return c
		}
		if c := cmp.Compare(a.runID, b.runID); c != 0 {
			return c
		}
		return a.modTime.Compare(b.modTime)
	})
	return out, nil
}

func findLatestRunID(cfg cascade.Config, repoRoot, repoID, taskID string) (string, error) {
	runs, err := listRunsForTask(cfg, repoRoot, repoID, taskID)
	if err != nil {
		return "", err
	}
	if len(runs) == 0 {
		return "", nil
	}
	return runs[len(runs)-1].runID, nil
}

func findNextRound(cfg cascade.Config, repoRoot, repoID, taskID string) int {
	runs, err := listRunsForTask(cfg, repoRoot, repoID, taskID)
	if err != nil || len(runs) == 0 {
		return 1
	}
	maxRound := 0
	for _, r := range runs {
		if r.round > maxRound {
			maxRound = r.round
		}
	}
	if maxRound < len(runs) {
		maxRound = len(runs)
	}
	return maxRound + 1
}

func buildWorkingTreePatch(ctx context.Context, repoRoot string, snap *gitscope.WorkingTreeSnapshot) (string, error) {
	if snap == nil || len(snap.Manifest) == 0 {
		return "", nil
	}
	var buf strings.Builder
	if snap.HeadSHA != "" {
		trackedPaths := collectTrackedManifestPaths(snap.Manifest)
		if len(trackedPaths) > 0 {
			extraCfgArgs, err := gitscope.CollectLocalConfigNeutralizationArgs(ctx, repoRoot)
			if err != nil {
				return "", err
			}
			diffArgs := append([]string{"--literal-pathspecs"}, gitscope.BuildDiffArgs(append([]string{snap.HeadSHA, "--"}, trackedPaths...)...)...)
			raw, err := gitscope.RunGitRaw(ctx, repoRoot, extraCfgArgs, diffArgs...)
			if err != nil {
				return "", err
			}
			buf.Write(raw)
		}
	}
	for _, entry := range snap.Manifest {
		if entry.Status != "?" && !(snap.HeadSHA == "" && entry.Status == "A") {
			continue
		}
		sf, ok := snap.File(entry.Path)
		if !ok {
			continue
		}
		if buf.Len() > 0 && !strings.HasSuffix(buf.String(), "\n") {
			buf.WriteByte('\n')
		}
		writeNewFileDiff(&buf, sf)
	}
	return buf.String(), nil
}

func writeNewFileDiff(buf *strings.Builder, sf gitscope.SnapshotFile) {
	modeStr := "100644"
	if sf.Mode&0o111 != 0 {
		modeStr = "100755"
	}
	fmt.Fprintf(buf, "diff --git a/%s b/%s\n", sf.Path, sf.Path)
	fmt.Fprintf(buf, "new file mode %s\n", modeStr)
	if sf.Binary {
		fmt.Fprintf(buf, "Binary files /dev/null and b/%s differ\n", sf.Path)
		return
	}
	fmt.Fprintf(buf, "--- /dev/null\n")
	fmt.Fprintf(buf, "+++ b/%s\n", sf.Path)
	if len(sf.Content) == 0 {
		return
	}
	content := strings.ReplaceAll(string(sf.Content), "\r\n", "\n")
	hasTrailingNL := strings.HasSuffix(content, "\n")
	if hasTrailingNL {
		content = strings.TrimSuffix(content, "\n")
	}
	lines := strings.Split(content, "\n")
	fmt.Fprintf(buf, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, line := range lines {
		buf.WriteByte('+')
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	if !hasTrailingNL {
		buf.WriteString("\\ No newline at end of file\n")
	}
}

func requiredSignalsForDecision(dec cascade.StageDecision) []string {
	switch dec.Stage {
	case cascade.Stage0:
		return nil
	case cascade.Stage1:
		return []string{"selfCheck"}
	case cascade.Stage2:
		return []string{"llmReview"}
	case cascade.Stage3:
		req := []string{
			"llmReview",
			"userApproval",
			"contradictionResolved",
			"providerIndependent",
			"coreAssumptionsVerified",
		}
		if dec.SecondReviewerRequired {
			req = append(req, "secondReviewer")
		}
		return req
	default:
		return nil
	}
}

func (e *Extension) evaluateScope(ctx context.Context, input scopeInput) (scopeReport, error) {
	if !e.isPluginActive() {
		return scopeReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, modeSource, err := e.effectiveConfig()
	if err != nil {
		return scopeReport{}, err
	}
	if rc.Mode == cascade.ModeOff {
		return scopeReport{}, errors.New("Review ist deaktiviert (mode=off)")
	}

	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, err := e.resolveTaskID(ctx, input.TaskID)
	if err != nil {
		return scopeReport{}, err
	}

	covState, err := collectScopeCoverageState(ctx, repoRoot, rc, input)
	if err != nil {
		return scopeReport{}, err
	}
	snapshotMode := covState.snapshotMode
	baseRef := covState.baseRef
	headRef := covState.headRef
	baseSHA := covState.baseSHA
	headSHA := covState.headSHA
	snapSHA := covState.snapSHA
	manifest := covState.manifest
	bundles := covState.bundles
	diffBytes := covState.diffBytes
	diffSizeErr := covState.diffSizeErr

	existingSelfChk, existingApproval, existingSignals, secondVerified, hasValidRun := loadExistingScopeRunState(rc, repoRoot, repoID, taskID, snapshotMode, headSHA, snapSHA, input.SelfCheck)

	stageDec, err := cascade.EvaluateStage(rc, cascade.StageInput{
		Manifest:               manifest,
		Bundles:                bundles,
		Trigger:                input.Trigger,
		MultipleOptions:        input.MultipleOptions,
		OptionsCount:           input.OptionsCount,
		SelfCheck:              existingSelfChk,
		UserApproval:           existingApproval,
		Signals:                existingSignals,
		SecondReviewerVerified: secondVerified,
	})
	if err != nil {
		return scopeReport{}, err
	}

	files := make([]string, 0, len(manifest))
	for _, m := range manifest {
		files = append(files, m.Path)
	}

	missing := collectScopeMissing(stageDec, hasValidRun, snapshotMode)

	var suggestedRange string
	verifiedHead := e.session.lastVerifiedHead(taskID)
	if gitscope.IsValidSHA40(verifiedHead) && verifiedHead != headSHA {
		suggestedRange = verifiedHead[:7] + "..HEAD"
	}
	var scopeWarnings []string
	if diffSizeErr != nil {
		scopeWarnings = append(scopeWarnings, fmt.Sprintf("Working-Tree-Diff-Größe konnte nicht ermittelt werden: %v", diffSizeErr))
	}
	if diffBytes > 48*1024 {
		scopeWarnings = append(scopeWarnings, fmt.Sprintf("Diff ist größer als 48 KiB (%d Bytes) – Review in kleinere Commit-Schritte aufteilen, um Token/Quota zu sparen.", diffBytes))
	}
	if len(manifest) > 8 {
		scopeWarnings = append(scopeWarnings, fmt.Sprintf("Scope umfasst mehr als 8 Dateien (%d) – Review in kleinere Commit-Schritte aufteilen.", len(manifest)))
	}

	rep := scopeReport{
		SuggestedRange:         suggestedRange,
		DiffBytes:              diffBytes,
		ScopeWarnings:          scopeWarnings,
		Mode:                   rc.Mode,
		ModeSource:             modeSource,
		SnapshotMode:           snapshotMode,
		TaskID:                 taskID,
		RepoID:                 repoID,
		BaseRef:                baseRef,
		HeadRef:                headRef,
		BaseSHA:                baseSHA,
		HeadSHA:                headSHA,
		SnapshotSHA256:         snapSHA,
		Stage:                  stageDec.Stage,
		StageName:              stageDec.Stage.String(),
		EffectiveTrigger:       stageDec.EffectiveTrigger,
		FileCount:              stageDec.FileCount,
		BundleCount:            stageDec.BundleCount,
		Files:                  files,
		Manifest:               manifest,
		Bundles:                bundles,
		MatchedPlanPaths:       stageDec.MatchedPlanPaths,
		MatchedCriticalPaths:   stageDec.MatchedCriticalPaths,
		MatchedStage3Paths:     stageDec.MatchedStage3Paths,
		RequiresLLMReview:      stageDec.RequiresLLMReview,
		RequiresSelfCheck:      stageDec.RequiresSelfCheck,
		SelfCheckValid:         stageDec.SelfCheckValid,
		RequiresUserApproval:   stageDec.RequiresUserApproval,
		UserApprovalValid:      stageDec.UserApprovalValid,
		SecondReviewerRequired: stageDec.SecondReviewerRequired,
		RequiredSignals:        requiredSignalsForDecision(stageDec),
		MissingEvidence:        missing,
		Reasons:                stageDec.Reasons,
		Violations:             stageDec.Violations,
	}

	e.session.recordScope(rep)
	e.refresh()
	return rep, nil
}

func loadExistingScopeRunState(rc cascade.Config, repoRoot, repoID, taskID, snapshotMode, headSHA, snapSHA string, inputSelfCheck *cascade.SelfCheck) (*cascade.SelfCheck, *cascade.UserApproval, *cascade.ReviewSignals, bool, bool) {
	var (
		existingApproval *cascade.UserApproval
		existingSignals  *cascade.ReviewSignals
		existingSelfChk  = inputSelfCheck
		hasValidRun      bool
		secondVerified   bool
	)
	latestID, runErr := findLatestRunID(rc, repoRoot, repoID, taskID)
	if runErr != nil || latestID == "" {
		return existingSelfChk, existingApproval, existingSignals, secondVerified, hasValidRun
	}
	prevRec, recErr := LoadPreviousRecord(rc, repoRoot, repoID, taskID, latestID)
	if recErr != nil || prevRec == nil {
		return existingSelfChk, existingApproval, existingSignals, secondVerified, hasValidRun
	}
	sameScope := (snapshotMode == gitscope.SnapshotModeCommit && prevRec.SnapshotMode == gitscope.SnapshotModeCommit && prevRec.EffectiveReviewedHead() == headSHA) ||
		(snapshotMode == gitscope.SnapshotModeWorkingTree && prevRec.SnapshotMode == gitscope.SnapshotModeWorkingTree && prevRec.SnapshotSHA256 == snapSHA)
	if !sameScope {
		return existingSelfChk, existingApproval, existingSignals, secondVerified, hasValidRun
	}
	if existingSelfChk == nil {
		existingSelfChk = prevRec.SelfCheck
	}
	existingSignals = prevRec.Signals
	secondVerified = prevRec.SecondReviewerVerified
	if prevRec.UserApproval != nil && prevRec.UserApproval.Approved &&
		validateUserApprovalBinding(prevRec.UserApproval, prevRec.RunID, prevRec.RecordSHA256) == nil {
		existingApproval = prevRec.UserApproval
	}
	if prevRec.Verdict == cascade.VerdictErfuellt && !prevRec.CoverageDeficit && len(prevRec.Reviewers) > 0 {
		hasValidRun = true
	}
	return existingSelfChk, existingApproval, existingSignals, secondVerified, hasValidRun
}

func collectScopeMissing(stageDec cascade.StageDecision, hasValidRun bool, snapshotMode string) []string {
	var missing []string
	addMissing := func(item string) {
		if item != "" && !slices.Contains(missing, item) {
			missing = append(missing, item)
		}
	}
	switch stageDec.Stage {
	case cascade.Stage1:
		if !stageDec.SelfCheckValid {
			addMissing("selfCheck")
		}
	case cascade.Stage2:
		if !hasValidRun {
			addMissing("llmReview")
		}
		if snapshotMode == gitscope.SnapshotModeWorkingTree {
			addMissing("commitSnapshot")
		}
	case cascade.Stage3:
		if !hasValidRun {
			addMissing("llmReview")
		}
		if !stageDec.UserApprovalValid {
			addMissing("userApproval")
		}
		if !stageDec.Signals.ContradictionResolved {
			addMissing("contradictionResolved")
		}
		if !stageDec.EffectiveProviderIndependent {
			addMissing("providerIndependent")
		}
		if !stageDec.Signals.CoreAssumptionsVerified {
			addMissing("coreAssumptionsVerified")
		}
		if stageDec.SecondReviewerRequired && !stageDec.SecondReviewerVerified {
			addMissing("secondReviewer")
		}
		if snapshotMode == gitscope.SnapshotModeWorkingTree {
			addMissing("commitSnapshot")
		}
	}

	return missing
}

type scopeCoverageState struct {
	snapshotMode string
	baseRef      string
	headRef      string
	baseSHA      string
	headSHA      string
	snapSHA      string
	manifest     []gitscope.ManifestEntry
	bundles      []gitscope.Bundle
	diffBytes    int
	diffSizeErr  error
}

func collectScopeCoverageState(ctx context.Context, repoRoot string, rc cascade.Config, input scopeInput) (scopeCoverageState, error) {
	if strings.TrimSpace(input.BaseRef) != "" {
		baseRef := strings.TrimSpace(input.BaseRef)
		headRef := strings.TrimSpace(input.HeadRef)
		if headRef == "" {
			headRef = "HEAD"
		}
		cov, err := gitscope.CollectCommitCoverage(ctx, repoRoot, baseRef, headRef)
		if err != nil {
			return scopeCoverageState{}, err
		}
		return scopeCoverageState{
			snapshotMode: gitscope.SnapshotModeCommit,
			baseRef:      cov.BaseRef,
			headRef:      cov.HeadRef,
			baseSHA:      cov.BaseSHA,
			headSHA:      cov.HeadSHA,
			manifest:     cov.Manifest,
			bundles:      cov.Bundles,
			diffBytes:    len(cov.Patch),
		}, nil
	}

	snap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(ctx, repoRoot, rc.SnapshotOptions())
	if err != nil {
		return scopeCoverageState{}, err
	}
	state := scopeCoverageState{
		snapshotMode: gitscope.SnapshotModeWorkingTree,
		headSHA:      snap.HeadSHA,
		snapSHA:      snap.SnapshotSHA256,
		manifest:     snap.Manifest,
		bundles:      snap.Bundles,
	}
	if snap.HeadSHA != "" {
		if rawDiff, dErr := gitscope.RunGit(ctx, repoRoot, gitscope.BuildDiffArgs(snap.HeadSHA)...); dErr == nil {
			state.diffBytes = len(rawDiff)
		} else {
			state.diffSizeErr = dErr
		}
		return state, nil
	}
	for _, sf := range snap.Files {
		state.diffBytes += len(sf.Content)
	}
	return state, nil
}

func collectTrackedManifestPaths(manifest []gitscope.ManifestEntry) []string {
	var trackedPaths []string
	seen := make(map[string]struct{}, len(manifest))
	addPath := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		trackedPaths = append(trackedPaths, p)
	}
	for _, entry := range manifest {
		if entry.Status == "?" {
			continue
		}
		addPath(entry.OldPath)
		addPath(entry.Path)
	}
	return trackedPaths
}
