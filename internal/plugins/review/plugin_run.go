package review

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (e *Extension) executeRun(ctx context.Context, input RunInput) (RunReport, error) {
	if !e.isPluginActive() {
		return RunReport{}, errors.New("Plugin s0lite/review ist deaktiviert")
	}
	rc, modeSource, err := e.effectiveConfig()
	if err != nil {
		return RunReport{}, err
	}
	if rc.Mode == ModeOff {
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
		if err := ValidatePathSegment("runId", prevRunID); err != nil {
			return RunReport{}, err
		}
	}

	var (
		snapshotMode string
		cov          *CommitCoverage
		wtSnap       *WorkingTreeSnapshot
		wtPatch      string
		baseRef      string
		headRef      string
		baseSHA      string
		headSHA      string
		reviewedHead string
		snapSHA      string
		manifest     []ManifestEntry
		bundles      []Bundle
		rawPatch     string
	)

	if strings.TrimSpace(input.BaseRef) != "" {
		baseRef = strings.TrimSpace(input.BaseRef)
		headRef = strings.TrimSpace(input.HeadRef)
		if headRef == "" {
			headRef = "HEAD"
		}
		cov, err = CollectCommitCoverage(ctx, repoRoot, baseRef, headRef)
		if err != nil {
			return RunReport{}, err
		}
		snapshotMode = SnapshotModeCommit
		baseRef = cov.BaseRef
		headRef = cov.HeadRef
		baseSHA = cov.BaseSHA
		headSHA = cov.HeadSHA
		reviewedHead = cov.HeadSHA
		manifest = cov.Manifest
		bundles = cov.Bundles
		rawPatch = cov.Patch
	} else {
		wtSnap, err = CreateWorkingTreeSnapshotWithOptions(ctx, repoRoot, rc.SnapshotOptions())
		if err != nil {
			return RunReport{}, err
		}
		wtPatch, err = buildWorkingTreePatch(ctx, repoRoot, wtSnap)
		if err != nil {
			return RunReport{}, err
		}
		snapshotMode = SnapshotModeWorkingTree
		headSHA = wtSnap.HeadSHA
		snapSHA = wtSnap.SnapshotSHA256
		manifest = wtSnap.Manifest
		bundles = wtSnap.Bundles
		rawPatch = wtPatch
	}

	stageDec, err := EvaluateStage(rc, StageInput{
		Manifest:                      manifest,
		Bundles:                       bundles,
		Trigger:                       input.Trigger,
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

	files := make([]string, 0, len(manifest))
	for _, m := range manifest {
		files = append(files, m.Path)
	}

	var (
		reviewers              []ReviewerResult
		candidatesTried        []CandidateAttempt
		verdict                string
		signals                *ReviewSignals
		gaps                   []string
		coverageDeficit        bool
		coverageDeficitReasons []string
		budgetUsage            BudgetUsage
		diffSHA256             string
		publishPatch           = rawPatch
	)

	if stageDec.RequiresLLMReview {
		coreCfg := e.config()
		candidates := e.resolveCandidatesWithFallback(rc, coreCfg, stageDec.EffectiveTrigger)
		ApplyTieredReasoning(candidates, round, int(stageDec.Stage), len(stageDec.MatchedCriticalPaths) > 0)
		sel := &CascadeSelector{
			Config:     rc,
			CoreConfig: coreCfg,
			Client:     e.client(),
			Hooks:      e.hooks(),
			Now:        e.now,
		}
		transport := NewNativeTransport(e.client())
		cascadeRes, selErr := sel.SelectAndRun(ctx, CascadeRequest{
			Stage:                         stageDec.Stage,
			Trigger:                       stageDec.EffectiveTrigger,
			WriterVendors:                 writerSnap.WriterVendors,
			WriterModels:                  writerSnap.WriterModels,
			AllowSameVendorDifferentModel: input.AllowSameVendorDifferentModel,
			Candidates:                    candidates,
			Invoke: func(candCtx context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
				if until, ok := e.checkRateLimitCooldown(cand.Name, e.now()); ok {
					return CascadeInvokeResult{}, &llm.HTTPError{
						StatusCode: http.StatusTooManyRequests,
						Body:       fmt.Sprintf("lokaler Rate-Limit-Cooldown bis %s", until.UTC().Format(time.RFC3339)),
					}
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
					SnapshotMode:        snapshotMode,
					CommitCoverage:      cov,
					WorkingTreeSnapshot: wtSnap,
					WorkingTreePatch:    wtPatch,
				})
				if runErr != nil {
					e.recordRateLimitCooldown(cand.Name, runErr, e.now())
					return CascadeInvokeResult{}, runErr
				}
				return CascadeInvokeResult{
					RateLimits: revRes.RateLimits,
					Verdict:    revRes.Verdict,
					Payload:    revRes,
				}, nil
			},
		})
		if selErr != nil {
			return RunReport{}, selErr
		}
		candidatesTried = cascadeRes.CandidatesTried
		if cascadeRes.Selected == nil || cascadeRes.Response == nil {
			if len(candidates) == 0 {
				return RunReport{}, errors.New("kein Reviewer in review.cascade konfiguriert")
			}
			var reasons []string
			for _, att := range cascadeRes.CandidatesTried {
				reasons = append(reasons, fmt.Sprintf("%s=%s(%s)", att.Candidate, att.Outcome, att.Reason))
			}
			msg := fmt.Sprintf("kein Reviewer in der Kaskade erfolgreich: %s", core.SanitizeTerminalText(strings.Join(reasons, "; ")))
			if cascadeRes.LimitSelfReview.Allowed {
				msg = fmt.Sprintf("%s [limitSelfReview=zulässig: %s]", msg, core.SanitizeTerminalText(cascadeRes.LimitSelfReview.Reason))
			}
			return RunReport{}, errors.New(msg)
		}
		revRes, ok := cascadeRes.Response.Payload.(ReviewerResult)
		if !ok {
			return RunReport{}, errors.New("unerwarteter CascadeInvokeResult-Payload-Typ")
		}
		reviewers = []ReviewerResult{revRes}
		signals = revRes.Signals
		gaps = slices.Clone(revRes.Gaps)
		coverageDeficit = revRes.CoverageDeficit
		coverageDeficitReasons = slices.Clone(revRes.CoverageDeficitReasons)
		budgetUsage = revRes.BudgetUsage
		diffSHA256 = revRes.DiffSHA256
		publishPatch = revRes.PreparedPatch
		verdictList := []string{revRes.Verdict}

		secondRequired := false
		if stageDec.Stage == Stage3 {
			postNorm := NormalizeSignals(revRes.Signals)
			effIndep := postNorm.ProviderIndependent || (input.AllowSameVendorDifferentModel && stageDec.OverrideReasonPresent)
			secondRequired = !postNorm.ContradictionResolved || !effIndep || !postNorm.CoreAssumptionsVerified
		}
		if secondRequired {
			firstVendor := NormalizeVendor(revRes.Vendor)
			if firstVendor == "" || firstVendor == "unknown" {
				firstVendor = ResolveVendorName(rc, revRes.Provider, revRes.Model)
			}
			excludedVendors := slices.Clone(writerSnap.WriterVendors)
			if firstVendor != "" && firstVendor != "unknown" {
				excludedVendors = append(excludedVendors, firstVendor)
			}
			excludedModels := slices.Clone(writerSnap.WriterModels)
			if strings.TrimSpace(revRes.Model) != "" {
				excludedModels = append(excludedModels, revRes.Model)
			}
			secondRes, secondErr := sel.SelectAndRun(ctx, CascadeRequest{
				Stage:                         stageDec.Stage,
				Trigger:                       stageDec.EffectiveTrigger,
				WriterVendors:                 excludedVendors,
				WriterModels:                  excludedModels,
				AllowSameVendorDifferentModel: false,
				Candidates:                    candidates,
				Invoke: func(candCtx context.Context, cand CascadeCandidate) (CascadeInvokeResult, error) {
					if strings.EqualFold(cand.Name, revRes.ReviewerID) {
						return CascadeInvokeResult{}, errors.New("Zweitreviewer darf nicht mit Erstreviewer identisch sein")
					}
					if until, ok := e.checkRateLimitCooldown(cand.Name, e.now()); ok {
						return CascadeInvokeResult{}, &llm.HTTPError{
							StatusCode: http.StatusTooManyRequests,
							Body:       fmt.Sprintf("lokaler Rate-Limit-Cooldown bis %s", until.UTC().Format(time.RFC3339)),
						}
					}
					e.setActiveReviewer(cand.Name, cand.Model, stageDec.Stage)
					defer e.setActiveReviewer("", "", 0)
					r2, r2Err := transport.RunReview(candCtx, ReviewerRequest{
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
						SnapshotMode:        snapshotMode,
						CommitCoverage:      cov,
						WorkingTreeSnapshot: wtSnap,
						WorkingTreePatch:    wtPatch,
					})
					if r2Err != nil {
						e.recordRateLimitCooldown(cand.Name, r2Err, e.now())
						return CascadeInvokeResult{}, r2Err
					}
					return CascadeInvokeResult{
						RateLimits: r2.RateLimits,
						Verdict:    r2.Verdict,
						Payload:    r2,
					}, nil
				},
			})
			if len(secondRes.CandidatesTried) > 0 {
				candidatesTried = append(candidatesTried, secondRes.CandidatesTried...)
			}
			if secondErr == nil && secondRes.Selected != nil && secondRes.Response != nil {
				if rev2, ok2 := secondRes.Response.Payload.(ReviewerResult); ok2 {
					reviewers = append(reviewers, rev2)
					verdictList = append(verdictList, rev2.Verdict)
					gaps = appendUniqueStrings(gaps, rev2.Gaps)
					if rev2.CoverageDeficit {
						coverageDeficit = true
						coverageDeficitReasons = appendUniqueStrings(coverageDeficitReasons, rev2.CoverageDeficitReasons)
					}
					if signals == nil {
						signals = rev2.Signals
					}
				}
			} else {
				coverageDeficit = true
				reason := "Stufe 3: kein zweiter vendor-unabhängiger Reviewer verfügbar"
				if secondErr != nil {
					reason = fmt.Sprintf("%s: %v", reason, secondErr)
				}
				coverageDeficitReasons = appendUniqueString(coverageDeficitReasons, reason)
				gaps = appendUniqueString(gaps, reason)
			}
		}

		aggVerdict, aggErr := AggregateVerdicts(verdictList...)
		if aggErr != nil {
			verdict = VerdictGestoppt
			gaps = appendUniqueString(gaps, aggErr.Error())
		} else {
			verdict = aggVerdict
		}
		if coverageDeficit && verdict == VerdictErfuellt {
			verdict = VerdictOffen
			gaps = appendUniqueString(gaps, "coverageDeficit: true verbietet Urteil erfuellt")
		}
	} else {
		policy, polErr := NewReadPolicy(rc, manifest, nil)
		if polErr != nil {
			return RunReport{}, polErr
		}
		budget := NewBudgetTracker(rc)
		prep, prepErr := PrepareDiffForReview(ctx, DiffPrepareInput{
			Config:       rc,
			Policy:       policy,
			SnapshotMode: snapshotMode,
			RepoDir:      repoRoot,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Snapshot:     wtSnap,
			Manifest:     manifest,
			Patch:        rawPatch,
			Budget:       budget,
		})
		if prepErr != nil {
			return RunReport{}, prepErr
		}
		publishPatch = prep.Patch
		diffSHA256 = prep.DiffSHA256
		coverageDeficit = prep.CoverageDeficit
		coverageDeficitReasons = slices.Clone(prep.CoverageDeficitReasons)
		budgetUsage = budget.Usage()

		verdict = VerdictErfuellt
		if len(stageDec.Violations) > 0 || coverageDeficit {
			verdict = VerdictOffen
			gaps = appendUniqueStrings(gaps, stageDec.Violations)
			gaps = appendUniqueStrings(gaps, coverageDeficitReasons)
		}
	}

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

	if hooks := e.hooks(); hooks != nil {
		for _, rev := range reviewers {
			if rev.Usage.PromptTokens > 0 || rev.Usage.CompletionTokens > 0 || rev.Usage.TotalTokens > 0 || rev.Usage.CachedTokens > 0 || rev.Usage.CacheWriteTokens > 0 || rev.Usage.CacheWriteLongTokens > 0 || rev.Usage.ReportedCostUSD != nil {
				_, _ = hooks.InvokeContext(ctx, "review.usage", nil, rev.Provider, rev.Model, rev.Usage)
			}
		}
	}

	pubRes, err := PublishRun(PublishRunInput{
		Config:    rc,
		RepoRoot:  repoRoot,
		Record:    rec,
		DiffPatch: publishPatch,
		Now:       e.now().UTC(),
	})
	if err != nil {
		return RunReport{}, err
	}

	var missing []string
	if stageDec.Stage == Stage1 && !stageDec.SelfCheckValid {
		missing = append(missing, "selfCheck")
	}
	if stageDec.Stage == Stage3 {
		missing = append(missing, "userApproval")
		normSig := NormalizeSignals(pubRes.Record.Signals)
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
	if snapshotMode == SnapshotModeWorkingTree && stageDec.Stage != Stage0 {
		missing = append(missing, "commitSnapshot")
	}

	e.recordScope(ScopeReport{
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
	e.recordRun(rep)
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
	if rc.Mode == ModeOff {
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
		if err := ValidatePathSegment("runId", runID); err != nil {
			return VerifyReport{}, err
		}
	} else {
		if diskID, diskErr := findLatestRunID(rc, repoRoot, repoID, taskID); diskErr == nil && diskID != "" {
			runID = diskID
		}
		if memRun, ok := e.lastRunForTask(taskID); ok {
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
		e.recordVerify(rep)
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
	e.recordVerify(rep)
	e.refresh()
	return rep, vErr
}
