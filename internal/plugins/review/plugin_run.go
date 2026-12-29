package review

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

type runSnapshotData struct {
	snapshotMode string
	cov          *gitscope.CommitCoverage
	wtSnap       *gitscope.WorkingTreeSnapshot
	wtPatch      string
	baseRef      string
	headRef      string
	baseSHA      string
	headSHA      string
	reviewedHead string
	snapSHA      string
	manifest     []gitscope.ManifestEntry
	bundles      []gitscope.Bundle
	rawPatch     string
}

type runStageOutcome struct {
	reviewers              []ReviewerResult
	candidatesTried        []cascade.CandidateAttempt
	verdict                string
	signals                *cascade.ReviewSignals
	gaps                   []string
	coverageDeficit        bool
	coverageDeficitReasons []string
	budgetUsage            BudgetUsage
	diffSHA256             string
	publishPatch           string
}

func collectRunSnapshot(ctx context.Context, rc cascade.Config, repoRoot string, input runInput) (runSnapshotData, error) {
	if strings.TrimSpace(input.BaseRef) != "" {
		baseRef := strings.TrimSpace(input.BaseRef)
		headRef := strings.TrimSpace(input.HeadRef)
		if headRef == "" {
			headRef = "HEAD"
		}
		cov, err := gitscope.CollectCommitCoverage(ctx, repoRoot, baseRef, headRef)
		if err != nil {
			return runSnapshotData{}, err
		}
		return runSnapshotData{
			snapshotMode: gitscope.SnapshotModeCommit,
			cov:          cov,
			baseRef:      cov.BaseRef,
			headRef:      cov.HeadRef,
			baseSHA:      cov.BaseSHA,
			headSHA:      cov.HeadSHA,
			reviewedHead: cov.HeadSHA,
			manifest:     cov.Manifest,
			bundles:      cov.Bundles,
			rawPatch:     cov.Patch,
		}, nil
	}
	wtSnap, err := gitscope.CreateWorkingTreeSnapshotWithOptions(ctx, repoRoot, rc.SnapshotOptions())
	if err != nil {
		return runSnapshotData{}, err
	}
	wtPatch, err := buildWorkingTreePatch(ctx, repoRoot, wtSnap)
	if err != nil {
		return runSnapshotData{}, err
	}
	return runSnapshotData{
		snapshotMode: gitscope.SnapshotModeWorkingTree,
		wtSnap:       wtSnap,
		wtPatch:      wtPatch,
		headSHA:      wtSnap.HeadSHA,
		snapSHA:      wtSnap.SnapshotSHA256,
		manifest:     wtSnap.Manifest,
		bundles:      wtSnap.Bundles,
		rawPatch:     wtPatch,
	}, nil
}

func (e *Extension) buildReviewerInvoker(
	transport *NativeTransport,
	rc cascade.Config,
	stageDec cascade.StageDecision,
	round int,
	taskID, repoID, repoRoot, prevRunID string,
	input runInput,
	snap runSnapshotData,
	excludeReviewerID string,
) func(context.Context, cascade.CascadeCandidate) (cascade.CascadeInvokeResult, error) {
	return func(candCtx context.Context, cand cascade.CascadeCandidate) (cascade.CascadeInvokeResult, error) {
		if excludeReviewerID != "" && strings.EqualFold(cand.Name, excludeReviewerID) {
			return cascade.CascadeInvokeResult{}, errors.New("Zweitreviewer darf nicht mit Erstreviewer identisch sein")
		}
		if err := e.rateLimitCooldownError(cand.Name); err != nil {
			return cascade.CascadeInvokeResult{}, err
		}
		e.setActiveReviewer(cand.Name, cand.Model, stageDec.Stage)
		defer e.setActiveReviewer("", "", 0)
		revRes, runErr := transport.RunReview(candCtx, ReviewerRequest{
			Config:              rc,
			ReviewerID:          cand.Name,
			Candidate:           cand,
			Stage:               stageDec.Stage,
			Trigger:             stageDec.EffectiveTrigger,
			Round:               round,
			TaskID:              taskID,
			RepoID:              repoID,
			RepoRoot:            repoRoot,
			Objective:           input.Objective,
			SuccessCriteria:     input.SuccessCriteria,
			PreviousRunID:       prevRunID,
			SelfCheck:           input.SelfCheck,
			SnapshotMode:        snap.snapshotMode,
			CommitCoverage:      snap.cov,
			WorkingTreeSnapshot: snap.wtSnap,
			WorkingTreePatch:    snap.wtPatch,
		})
		if runErr != nil {
			e.recordRateLimitCooldown(cand.Name, runErr, core.Now(e.Now).UTC())
			return cascade.CascadeInvokeResult{}, runErr
		}
		return cascade.CascadeInvokeResult{
			RateLimits: revRes.RateLimits,
			Verdict:    revRes.Verdict,
			Payload:    revRes,
		}, nil
	}
}

func (e *Extension) executeLLMReviewStage(
	ctx context.Context,
	rc cascade.Config,
	stageDec cascade.StageDecision,
	writerSnap cascade.WriterSnapshot,
	round int,
	taskID, repoID, repoRoot, prevRunID string,
	input runInput,
	snap runSnapshotData,
) (runStageOutcome, error) {
	coreCfg := e.config()
	candidates := e.resolveCandidatesWithFallback(rc, coreCfg, stageDec.EffectiveTrigger)
	cascade.ApplyTieredReasoning(candidates, round, int(stageDec.Stage), len(stageDec.MatchedCriticalPaths) > 0)
	sel := &cascade.CascadeSelector{
		Config:     rc,
		CoreConfig: coreCfg,
		Hooks:      e.Hooks,
		Now:        e.Now,
	}
	transport := NewNativeTransport(e.client())
	cascadeRes, selErr := sel.SelectAndRun(ctx, cascade.CascadeRequest{
		Stage:                         stageDec.Stage,
		Trigger:                       stageDec.EffectiveTrigger,
		WriterVendors:                 writerSnap.WriterVendors,
		WriterModels:                  writerSnap.WriterModels,
		AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
		Candidates:                    candidates,
		Invoke:                        e.buildReviewerInvoker(transport, rc, stageDec, round, taskID, repoID, repoRoot, prevRunID, input, snap, ""),
	})
	if selErr != nil {
		return runStageOutcome{}, selErr
	}
	if cascadeRes.Selected == nil || cascadeRes.Response == nil {
		return runStageOutcome{}, formatCascadeFailure(candidates, cascadeRes)
	}
	revRes, ok := cascadeRes.Response.Payload.(ReviewerResult)
	if !ok {
		return runStageOutcome{}, errors.New("unerwarteter CascadeInvokeResult-Payload-Typ")
	}

	out := runStageOutcome{
		reviewers:              []ReviewerResult{revRes},
		candidatesTried:        cascadeRes.CandidatesTried,
		signals:                revRes.Signals,
		gaps:                   slices.Clone(revRes.Gaps),
		coverageDeficit:        revRes.CoverageDeficit,
		coverageDeficitReasons: slices.Clone(revRes.CoverageDeficitReasons),
		budgetUsage:            revRes.BudgetUsage,
		diffSHA256:             revRes.DiffSHA256,
		publishPatch:           revRes.PreparedPatch,
	}
	verdictList := []string{revRes.Verdict}

	if needsSecondStage3Reviewer(stageDec, input, revRes.Signals) {
		verdictList = e.runSecondStage3Reviewer(ctx, sel, transport, rc, stageDec, writerSnap, candidates, round, taskID, repoID, repoRoot, prevRunID, input, snap, revRes, &out, verdictList)
	}

	aggVerdict, aggErr := cascade.AggregateVerdicts(verdictList...)
	if aggErr != nil {
		out.verdict = cascade.VerdictGestoppt
		out.gaps = appendUniqueString(out.gaps, aggErr.Error())
	} else {
		out.verdict = aggVerdict
	}
	if out.coverageDeficit && out.verdict == cascade.VerdictErfuellt {
		out.verdict = cascade.VerdictOffen
		out.gaps = appendUniqueString(out.gaps, "coverageDeficit: true verbietet Urteil erfuellt")
	}
	return out, nil
}

func formatCascadeFailure(candidates []cascade.CascadeCandidate, cascadeRes cascade.CascadeResult) error {
	if len(candidates) == 0 {
		return errors.New("kein Reviewer in review.cascade konfiguriert")
	}
	var reasons []string
	for _, att := range cascadeRes.CandidatesTried {
		reasons = append(reasons, fmt.Sprintf("%s=%s(%s)", att.Candidate, att.Outcome, att.Reason))
	}
	msg := "kein Reviewer in der Kaskade erfolgreich: " + termtext.SanitizeTerminalText(strings.Join(reasons, "; "))
	if cascadeRes.LimitSelfReview.Allowed {
		msg = fmt.Sprintf("%s [limitSelfReview=zulässig: %s]", msg, termtext.SanitizeTerminalText(cascadeRes.LimitSelfReview.Reason))
	}
	return errors.New(msg)
}

func needsSecondStage3Reviewer(stageDec cascade.StageDecision, input runInput, signals *cascade.ReviewSignals) bool {
	if stageDec.Stage != cascade.Stage3 {
		return false
	}
	postNorm := cascade.NormalizeSignals(signals)
	effIndep := postNorm.ProviderIndependent || (input.AllowSameVendorDifferentModel && stageDec.OverrideReasonPresent)
	return !postNorm.ContradictionResolved || !effIndep || !postNorm.CoreAssumptionsVerified
}

func (e *Extension) runSecondStage3Reviewer(
	ctx context.Context,
	sel *cascade.CascadeSelector,
	transport *NativeTransport,
	rc cascade.Config,
	stageDec cascade.StageDecision,
	writerSnap cascade.WriterSnapshot,
	candidates []cascade.CascadeCandidate,
	round int,
	taskID, repoID, repoRoot, prevRunID string,
	input runInput,
	snap runSnapshotData,
	revRes ReviewerResult,
	out *runStageOutcome,
	verdictList []string,
) []string {
	firstVendor := cascade.NormalizeVendor(revRes.Vendor)
	if firstVendor == "" || firstVendor == "unknown" {
		firstVendor = cascade.ResolveVendorName(rc, revRes.Provider, revRes.Model)
	}
	excludedVendors := slices.Clone(writerSnap.WriterVendors)
	if firstVendor != "" && firstVendor != "unknown" {
		excludedVendors = append(excludedVendors, firstVendor)
	}
	excludedModels := slices.Clone(writerSnap.WriterModels)
	if strings.TrimSpace(revRes.Model) != "" {
		excludedModels = append(excludedModels, revRes.Model)
	}
	secondRes, secondErr := sel.SelectAndRun(ctx, cascade.CascadeRequest{
		Stage:                         stageDec.Stage,
		Trigger:                       stageDec.EffectiveTrigger,
		WriterVendors:                 excludedVendors,
		WriterModels:                  excludedModels,
		AllowSameVendorDifferentModel: false,
		Candidates:                    candidates,
		Invoke:                        e.buildReviewerInvoker(transport, rc, stageDec, round, taskID, repoID, repoRoot, prevRunID, input, snap, revRes.ReviewerID),
	})
	if len(secondRes.CandidatesTried) > 0 {
		out.candidatesTried = append(out.candidatesTried, secondRes.CandidatesTried...)
	}
	if secondErr == nil && secondRes.Selected != nil && secondRes.Response != nil {
		if rev2, ok2 := secondRes.Response.Payload.(ReviewerResult); ok2 {
			out.reviewers = append(out.reviewers, rev2)
			verdictList = append(verdictList, rev2.Verdict)
			out.gaps = appendUniqueStrings(out.gaps, rev2.Gaps)
			if rev2.CoverageDeficit {
				out.coverageDeficit = true
				out.coverageDeficitReasons = appendUniqueStrings(out.coverageDeficitReasons, rev2.CoverageDeficitReasons)
			}
			if out.signals == nil {
				out.signals = rev2.Signals
			}
		}
		return verdictList
	}
	out.coverageDeficit = true
	reason := "Stufe 3: kein zweiter vendor-unabhängiger Reviewer verfügbar"
	if secondErr != nil {
		reason = fmt.Sprintf("%s: %v", reason, secondErr)
	}
	out.coverageDeficitReasons = appendUniqueString(out.coverageDeficitReasons, reason)
	out.gaps = appendUniqueString(out.gaps, reason)
	return verdictList
}

func executeLocalReviewStage(ctx context.Context, rc cascade.Config, repoRoot string, snap runSnapshotData, stageDec cascade.StageDecision) (runStageOutcome, error) {
	policy, polErr := NewReadPolicy(rc, snap.manifest, nil)
	if polErr != nil {
		return runStageOutcome{}, polErr
	}
	budget := newBudgetTracker(rc)
	prep, prepErr := PrepareDiffForReview(ctx, DiffPrepareInput{
		Config:       rc,
		Policy:       policy,
		SnapshotMode: snap.snapshotMode,
		RepoDir:      repoRoot,
		BaseSHA:      snap.baseSHA,
		HeadSHA:      snap.headSHA,
		Snapshot:     snap.wtSnap,
		Manifest:     snap.manifest,
		Patch:        snap.rawPatch,
		Budget:       budget,
	})
	if prepErr != nil {
		return runStageOutcome{}, prepErr
	}
	out := runStageOutcome{
		publishPatch:           prep.Patch,
		diffSHA256:             prep.DiffSHA256,
		coverageDeficit:        prep.CoverageDeficit,
		coverageDeficitReasons: slices.Clone(prep.CoverageDeficitReasons),
		budgetUsage:            budget.Usage(),
		verdict:                cascade.VerdictErfuellt,
	}
	if len(stageDec.Violations) > 0 || out.coverageDeficit {
		out.verdict = cascade.VerdictOffen
		out.gaps = appendUniqueStrings(out.gaps, stageDec.Violations)
		out.gaps = appendUniqueStrings(out.gaps, out.coverageDeficitReasons)
	}
	return out, nil
}

func (e *Extension) executeRun(ctx context.Context, input runInput) (RunReport, error) {
	if !e.isPluginActive() {
		return RunReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, modeSource, err := e.effectiveConfig()
	if err != nil {
		return RunReport{}, err
	}
	if rc.Mode == cascade.ModeOff {
		return RunReport{}, errors.New("Review ist deaktiviert (mode=off)")
	}

	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, err := e.resolveTaskID(ctx, input.TaskID)
	if err != nil {
		return RunReport{}, err
	}
	prevRunID := strings.TrimSpace(input.PreviousRunID)
	if prevRunID != "" {
		if err := cascade.ValidatePathSegment("runId", prevRunID); err != nil {
			return RunReport{}, err
		}
	}

	snap, err := collectRunSnapshot(ctx, rc, repoRoot, input)
	if err != nil {
		return RunReport{}, err
	}
	stageDec, err := cascade.EvaluateStage(rc, cascade.StageInput{
		Trigger:                       input.Trigger,
		Manifest:                      snap.manifest,
		Bundles:                       snap.bundles,
		MultipleOptions:               input.MultipleOptions,
		OptionsCount:                  input.OptionsCount,
		SelfCheck:                     input.SelfCheck,
		AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
	})
	if err != nil {
		return RunReport{}, err
	}

	writerSnap := e.tracker().Snapshot(taskID)
	round := findNextRound(rc, repoRoot, repoID, taskID)

	files := make([]string, 0, len(snap.manifest))
	for _, m := range snap.manifest {
		files = append(files, m.Path)
	}

	var outcome runStageOutcome
	if stageDec.RequiresLLMReview {
		outcome, err = e.executeLLMReviewStage(ctx, rc, stageDec, writerSnap, round, taskID, repoID, repoRoot, prevRunID, input, snap)
	} else {
		outcome, err = executeLocalReviewStage(ctx, rc, repoRoot, snap, stageDec)
	}
	if err != nil {
		return RunReport{}, err
	}

	snapshotMode := snap.snapshotMode
	baseRef := snap.baseRef
	headRef := snap.headRef
	baseSHA := snap.baseSHA
	headSHA := snap.headSHA
	reviewedHead := snap.reviewedHead
	snapSHA := snap.snapSHA
	manifest := snap.manifest
	bundles := snap.bundles
	reviewers := outcome.reviewers
	candidatesTried := outcome.candidatesTried
	verdict := outcome.verdict
	signals := outcome.signals
	gaps := outcome.gaps
	coverageDeficit := outcome.coverageDeficit
	coverageDeficitReasons := outcome.coverageDeficitReasons
	budgetUsage := outcome.budgetUsage
	diffSHA256 := outcome.diffSHA256
	publishPatch := outcome.publishPatch

	rec := ReviewRecord{
		RepoID:                        repoID,
		TaskID:                        taskID,
		Round:                         round,
		SnapshotMode:                  snapshotMode,
		BaseRef:                       baseRef,
		HeadRef:                       headRef,
		BaseSHA:                       baseSHA,
		HeadSHA:                       headSHA,
		ReviewedHead:                  reviewedHead,
		SnapshotSHA256:                snapSHA,
		Stage:                         stageDec.Stage,
		Trigger:                       strings.TrimSpace(input.Trigger),
		EffectiveTrigger:              stageDec.EffectiveTrigger,
		Files:                         files,
		Manifest:                      manifest,
		Bundles:                       bundles,
		Objective:                     input.Objective,
		SuccessCriteria:               input.SuccessCriteria,
		PreviousRunID:                 prevRunID,
		WriterVendors:                 writerSnap.WriterVendors,
		WriterModels:                  writerSnap.WriterModels,
		SelfCheck:                     input.SelfCheck,
		AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
		Reviewers:                     reviewers,
		CandidatesTried:               candidatesTried,
		Verdict:                       verdict,
		Signals:                       signals,
		Gaps:                          gaps,
		CoverageDeficit:               coverageDeficit,
		CoverageDeficitReasons:        coverageDeficitReasons,
		DiffSHA256:                    diffSHA256,
		BudgetUsage:                   budgetUsage,
	}

	if hooks := e.Hooks; hooks != nil {
		for _, rev := range reviewers {
			if rev.Usage.PromptTokens > 0 || rev.Usage.CompletionTokens > 0 || rev.Usage.TotalTokens > 0 || rev.Usage.CachedTokens > 0 || rev.Usage.CacheWriteTokens > 0 || rev.Usage.CacheWriteLongTokens > 0 || rev.Usage.ReportedCostUSD != nil {
				_, _ = hooks.InvokeContext(ctx, core.HookReviewUsage, nil, rev.Provider, rev.Model, rev.Usage)
			}
		}
	}

	pubRes, err := PublishRun(PublishRunInput{
		Config:    rc,
		RepoRoot:  repoRoot,
		Record:    rec,
		DiffPatch: publishPatch,
		Now:       core.Now(e.Now).UTC().UTC(),
	})
	if err != nil {
		return RunReport{}, err
	}

	var missing []string
	if stageDec.Stage == cascade.Stage1 && !stageDec.SelfCheckValid {
		missing = append(missing, "selfCheck")
	}
	if stageDec.Stage == cascade.Stage3 {
		missing = append(missing, "userApproval")
		normSig := cascade.NormalizeSignals(pubRes.Record.Signals)
		if !normSig.ContradictionResolved {
			missing = append(missing, "contradictionResolved")
		}
		if !normSig.ProviderIndependent {
			missing = append(missing, "providerIndependent")
		}
		if !normSig.CoreAssumptionsVerified {
			missing = append(missing, "coreAssumptionsVerified")
		}
	}
	if snapshotMode == gitscope.SnapshotModeWorkingTree && stageDec.Stage != cascade.Stage0 {
		missing = append(missing, "commitSnapshot")
	}

	e.session.recordScope(scopeReport{
		Mode:             rc.Mode,
		ModeSource:       modeSource,
		SnapshotMode:     snapshotMode,
		TaskID:           taskID,
		RepoID:           repoID,
		BaseRef:          baseRef,
		HeadRef:          headRef,
		BaseSHA:          baseSHA,
		HeadSHA:          headSHA,
		SnapshotSHA256:   snapSHA,
		Stage:            stageDec.Stage,
		StageName:        stageDec.Stage.String(),
		EffectiveTrigger: stageDec.EffectiveTrigger,
		FileCount:        stageDec.FileCount,
		BundleCount:      stageDec.BundleCount,
		Files:            files,
		Manifest:         manifest,
		Bundles:          bundles,
		RequiredSignals:  requiredSignalsForDecision(stageDec),
		MissingEvidence:  missing,
		Reasons:          stageDec.Reasons,
		Violations:       stageDec.Violations,
	})

	rep := RunReport{
		RunID:                  pubRes.Record.RunID,
		TaskID:                 pubRes.Record.TaskID,
		RepoID:                 pubRes.Record.RepoID,
		RunDir:                 pubRes.RunDir,
		RecordPath:             pubRes.RecordPath,
		DiffPatchPath:          pubRes.DiffPatchPath,
		ReportPath:             pubRes.ReportPath,
		SnapshotMode:           pubRes.Record.SnapshotMode,
		Stage:                  pubRes.Record.Stage,
		StageName:              pubRes.Record.Stage.String(),
		EffectiveTrigger:       pubRes.Record.EffectiveTrigger,
		Verdict:                pubRes.Record.Verdict,
		CoverageDeficit:        pubRes.Record.CoverageDeficit,
		CoverageDeficitReasons: pubRes.Record.CoverageDeficitReasons,
		Gaps:                   pubRes.Record.Gaps,
		RecordSHA256:           pubRes.Record.RecordSHA256,
		Reviewers:              pubRes.Record.Reviewers,
		CandidatesTried:        pubRes.Record.CandidatesTried,
		Record:                 pubRes.Record,
	}
	e.session.recordRun(rep)
	e.refresh()
	return rep, nil
}

func (e *Extension) executeVerify(ctx context.Context, explicitTaskID, explicitRunID, headRef string) (VerifyReport, error) {
	if !e.isPluginActive() {
		return VerifyReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, _, err := e.effectiveConfig()
	if err != nil {
		return VerifyReport{}, err
	}
	if rc.Mode == cascade.ModeOff {
		return VerifyReport{}, errors.New("Review ist deaktiviert (mode=off)")
	}

	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, err := e.resolveTaskID(ctx, explicitTaskID)
	if err != nil {
		return VerifyReport{}, err
	}

	runID := strings.TrimSpace(explicitRunID)
	if runID != "" {
		if err := cascade.ValidatePathSegment("runId", runID); err != nil {
			return VerifyReport{}, err
		}
	} else {
		if diskID, diskErr := findLatestRunID(rc, repoRoot, repoID, taskID); diskErr == nil && diskID != "" {
			runID = diskID
		}
		if memRun, ok := e.session.lastRunForTask(taskID); ok {
			if runID == "" {
				runID = memRun.RunID
			}
		}
	}

	if runID == "" {
		rep := VerifyReport{
			TaskID:     taskID,
			Passed:     false,
			Violations: []string{fmt.Sprintf("kein Review-Run für Task %q gefunden", taskID)},
		}
		e.session.recordVerify(rep)
		e.refresh()
		return rep, fmt.Errorf("kein Review-Run für Task %q gefunden", taskID)
	}

	if strings.TrimSpace(headRef) == "" {
		headRef = "HEAD"
	}
	vRes, vErr := Verify(ctx, VerifyRequest{
		Config:   rc,
		RepoRoot: repoRoot,
		RepoID:   repoID,
		TaskID:   taskID,
		RunID:    runID,
		HeadRef:  headRef,
	})

	stage := vRes.StageDecision.Stage
	verdict := ""
	if vRes.Record != nil {
		stage = vRes.Record.Stage
		verdict = vRes.Record.Verdict
	}

	rep := VerifyReport{
		TaskID:           taskID,
		RunID:            runID,
		Passed:           vRes.Passed,
		RunDir:           vRes.RunDir,
		CurrentHeadSHA:   vRes.CurrentHeadSHA,
		ArtifactFollowUp: vRes.ArtifactFollowUp,
		Stage:            stage,
		StageName:        stage.String(),
		Verdict:          verdict,
		Violations:       slices.Clone(vRes.Violations),
		Result:           vRes,
	}
	e.session.recordVerify(rep)
	e.refresh()
	return rep, vErr
}

func (e *Extension) rateLimitCooldownError(name string) error {
	until, ok := e.checkRateLimitCooldown(name, core.Now(e.Now).UTC())
	if !ok {
		return nil
	}
	return &llm.HTTPError{
		StatusCode: http.StatusTooManyRequests,
		Body:       "lokaler Rate-Limit-Cooldown bis " + until.UTC().Format(time.RFC3339),
	}
}
