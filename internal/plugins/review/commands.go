package review

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"os"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

func (e *Extension) reviewCommand() core.Command {
	return core.Command{
		Name:        "review",
		Description: "Steuert Code-Review-Governance, Kaskade, Review-Läufe, Freigaben und Evidenzprüfung",
		Options: map[string]string{
			"status":                           "Zeigt Modus, recordDir, Kaskadenstatus, Schwellen/Globs und letzten Review-Status",
			"on <provider>":                    "Aktiviert einen Reviewer-Provider (setzt review_disabled und review_suspended zurück)",
			"off <provider>":                   "Deaktiviert einen Reviewer-Provider (setzt review_disabled)",
			"suspend <provider>":               "Pausiert einen Reviewer-Provider (setzt review_suspended)",
			"resume <provider>":                "Setzt einen pausierten Reviewer-Provider fort",
			"cascade <p1> ...":                 "Speichert die Review-Kaskade in review.cascade",
			"mode assist|enforce|off":          "Setzt den Review-Modus (assist, enforce oder off)",
			"run [<trigger>] [<base>..<head>]": "Führt einen Review-Lauf über die Kaskade aus und publiziert ihn atomar",
			"approve <task-id> <runId>":        "Bindet eine Benutzerfreigabe an runId und recordSha256",
			"verify [<task-id>]":               "Prüft den letzten Review-Run gegen das Ziel-Repo/HEAD",
		},
		Run:    e.runReviewCommand,
		Extras: map[string]any{reviewCommandInstanceKey: e.commandInstanceToken()},
	}
}

func reviewCommandFields(ctx context.Context, args string) []string {
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		return raw
	}
	return strings.Fields(args)
}

func (e *Extension) runReviewCommand(ctx context.Context, args string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !e.isPluginActive() {
		return 1, errors.New("Plugin s0lite/review ist deaktiviert")
	}

	fields := reviewCommandFields(ctx, args)
	if len(fields) == 0 {
		return e.runReviewStatus(ctx)
	}

	sub := strings.ToLower(strings.TrimSpace(fields[0]))
	rest := fields[1:]

	switch sub {
	case "status":
		if len(rest) > 0 {
			return 1, errors.New("Verwendung: /review status")
		}
		return e.runReviewStatus(ctx)
	case "on", "off", "suspend", "resume":
		if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
			return 1, fmt.Errorf("Verwendung: /review %s <provider>", sub)
		}
		return e.runReviewProviderToggle(sub, rest[0])
	case "cascade":
		return e.runReviewCascade(rest)
	case "mode":
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /review mode assist|enforce|off")
		}
		return e.runReviewMode(rest[0])
	case "run":
		return e.runReviewRun(ctx, rest)
	case "approve":
		return e.runReviewApprove(ctx, rest)
	case "verify":
		return e.runReviewVerify(ctx, rest)
	default:
		return 1, errors.New("Verwendung: /review [status|on <provider>|off <provider>|suspend <provider>|resume <provider>|cascade <p1> ...|mode assist|enforce|off|run [<trigger>] [<base>..<head>]|approve <task-id> <runId>|verify [<task-id>]]")
	}
}

func formatStatusList(items []string) string {
	if len(items) == 0 {
		return "(keine)"
	}
	cleaned := make([]string, len(items))
	for i, item := range items {
		cleaned[i] = termtext.SanitizeTerminalText(item)
	}
	return strings.Join(cleaned, ", ")
}

func (e *Extension) runReviewStatus(ctx context.Context) (int, error) {
	rc, modeSource, err := e.effectiveConfig()
	if err != nil {
		return 1, fmt.Errorf("Review-Konfiguration ungültig: %w", err)
	}

	coreCfg := e.config()
	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)
	taskID, _ := e.resolveTaskID(ctx, "")
	writerSnap := e.tracker().Snapshot(taskID)

	candidates := e.resolveCandidatesWithFallback(rc, coreCfg, "")
	sel := &cascade.CascadeSelector{
		Config:     rc,
		CoreConfig: coreCfg,
		Client:     e.client(),
		Hooks:      e.Hooks,
		Now:        e.Now,
	}
	preflight, preErr := sel.PreflightCandidates(ctx, cascade.CascadeRequest{
		WriterVendors: writerSnap.WriterVendors,
		WriterModels:  writerSnap.WriterModels,
		Candidates:    candidates,
	})

	snap := e.session.snapshot()
	hasScope, scopeRep := snap.hasScope, snap.lastScope.report
	hasRun, runRep := snap.hasRun, snap.lastRun.report
	hasVerify, verifyRep := snap.hasVerify, snap.lastVerify.report

	u := core.ResolveUI(e.UI)
	u.Write(fmt.Sprintf("Review mode: %s (Herkunft: %s)\n", termtext.SanitizeTerminalText(rc.Mode), termtext.SanitizeTerminalText(modeSource)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Record dir: %s (repoId: %s, taskId: %s)\n",
		termtext.SanitizeTerminalText(rc.RecordDir),
		termtext.SanitizeTerminalText(repoID),
		termtext.SanitizeTerminalText(taskID),
	), core.WriteOptions{})
	u.Write(fmt.Sprintf("Thresholds: stage1MaxFiles=%d, stage1MaxBundles=%d, candidateTimeout=%ds, totalTimeout=%ds, maxDiffBytes=%d, maxSteps=%d, maxToolCalls=%d, maxReadBytes=%d, maxFilesScanned=%d, maxToolOutputBytes=%d, rateLimitMaxAge=%ds\n",
		rc.Stage1MaxFiles,
		rc.Stage1MaxBundles,
		rc.CandidateTimeoutSeconds,
		rc.TotalTimeoutSeconds,
		rc.MaxDiffBytes,
		rc.MaxStepsPerReview,
		rc.MaxToolCallsTotal,
		rc.MaxReadBytesTotal,
		rc.MaxFilesScanned,
		rc.MaxToolOutputBytes,
		rc.RateLimitMaxAgeSeconds,
	), core.WriteOptions{})
	u.Write(fmt.Sprintf("Globs: plan=%s | critical=%s | stage3=%s | exclude=%s | allowedRead=%s\n",
		formatStatusList(rc.PlanGlobs),
		formatStatusList(rc.CriticalGlobs),
		formatStatusList(rc.Stage3Globs),
		formatStatusList(rc.ExcludeGlobs),
		formatStatusList(rc.AllowedReadGlobs),
	), core.WriteOptions{})

	switch {
	case len(rc.Cascade) == 0:
		u.Write("Cascade: (nicht konfiguriert)\n", core.WriteOptions{})
	case preErr != nil:
		u.Write(fmt.Sprintf("Cascade error: %s\n", termtext.SanitizeTerminalText(preErr.Error())), core.WriteOptions{Color: "warning"})
	default:
		u.Write(fmt.Sprintf("Cascade (%s):\n", formatStatusList(rc.Cascade)), core.WriteOptions{})
		for _, att := range preflight {
			modelDisp := att.Model
			if modelDisp == "" {
				modelDisp = "-"
			}
			u.Write(fmt.Sprintf("  - %s -> %s/%s [vendor=%s, active=%t, outcome=%s, auth=%s, rateLimit=%s]: %s\n",
				termtext.SanitizeTerminalText(att.Candidate),
				termtext.SanitizeTerminalText(att.Provider),
				termtext.SanitizeTerminalText(modelDisp),
				termtext.SanitizeTerminalText(att.Vendor),
				att.Active,
				termtext.SanitizeTerminalText(string(att.Outcome)),
				termtext.SanitizeTerminalText(att.AuthStatus),
				termtext.SanitizeTerminalText(string(att.RateLimitStatus)),
				termtext.SanitizeTerminalText(att.Reason),
			), core.WriteOptions{})
		}
	}

	writeReviewLastReports(u, scopeRep, hasScope, runRep, hasRun, verifyRep, hasVerify)
	return 0, nil
}

func writeReviewLastReports(u *core.UI, scopeRep scopeReport, hasScope bool, runRep RunReport, hasRun bool, verifyRep VerifyReport, hasVerify bool) {
	if hasScope {
		u.Write(fmt.Sprintf("Last scope: stage=%s (%s), files=%d, bundles=%d, missing=%s\n",
			termtext.SanitizeTerminalText(scopeRep.StageName),
			termtext.SanitizeTerminalText(scopeRep.SnapshotMode),
			scopeRep.FileCount,
			scopeRep.BundleCount,
			formatStatusList(scopeRep.MissingEvidence),
		), core.WriteOptions{})
	} else {
		u.Write("Last scope: (keiner)\n", core.WriteOptions{})
	}

	if hasRun {
		u.Write(fmt.Sprintf("Last run: runId=%s, taskId=%s, stage=%s, verdict=%s, coverageDeficit=%t, dir=%s\n",
			termtext.SanitizeTerminalText(runRep.RunID),
			termtext.SanitizeTerminalText(runRep.TaskID),
			termtext.SanitizeTerminalText(runRep.StageName),
			termtext.SanitizeTerminalText(runRep.Verdict),
			runRep.CoverageDeficit,
			termtext.SanitizeTerminalText(runRep.RunDir),
		), core.WriteOptions{})
	} else {
		u.Write("Last run: (keiner)\n", core.WriteOptions{})
	}

	if hasVerify {
		u.Write(fmt.Sprintf("Last verify: runId=%s, taskId=%s, passed=%t, violations=%d\n",
			termtext.SanitizeTerminalText(verifyRep.RunID),
			termtext.SanitizeTerminalText(verifyRep.TaskID),
			verifyRep.Passed,
			len(verifyRep.Violations),
		), core.WriteOptions{})
		for _, v := range verifyRep.Violations {
			u.Write(fmt.Sprintf("  - violation: %s\n", termtext.SanitizeTerminalText(v)), core.WriteOptions{Color: "warning"})
		}
	} else {
		u.Write("Last verify: (keiner)\n", core.WriteOptions{})
	}
}

func resolveProviderTarget(cfg *core.Config, input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", false
	}
	if cfg != nil {
		if canonical, ok := core.ResolveProviderKey(cfg, trimmed); ok {
			return canonical, true
		}
	}
	return "", false
}

func (e *Extension) runReviewProviderToggle(action, rawProvider string) (int, error) {
	cfg := e.persistentConfig()
	lookupCfg := cfg
	if lookupCfg == nil {
		lookupCfg = e.config()
	}

	canonical, ok := resolveProviderTarget(lookupCfg, rawProvider)
	if !ok {
		return 1, fmt.Errorf("unbekannter Provider %q", rawProvider)
	}

	extrasPatch := make(map[string]any, 2)
	fallbackFlags := make(map[string]bool, 2)
	switch action {
	case "on":
		extrasPatch["review_disabled"] = false
		extrasPatch["review_suspended"] = false
		fallbackFlags["review_disabled"] = false
		fallbackFlags["review_suspended"] = false
	case "off":
		extrasPatch["review_disabled"] = true
		fallbackFlags["review_disabled"] = true
	case "suspend":
		extrasPatch["review_suspended"] = true
		fallbackFlags["review_suspended"] = true
	case "resume":
		extrasPatch["review_suspended"] = false
		fallbackFlags["review_suspended"] = false
	default:
		return 1, fmt.Errorf("unbekannte Aktion %q", action)
	}

	patch := map[string]any{
		"providers": map[string]any{
			canonical: map[string]any{
				"extras": extrasPatch,
			},
		},
	}

	persisted := false
	savedInMemory := false
	var saveErr error
	if cfg != nil {
		if err := cfg.Save(patch, true); err != nil {
			saveErr = err
			if memErr := cfg.Save(patch, false); memErr == nil {
				savedInMemory = true
			}
		} else {
			persisted = true
		}
	}

	normProv := cascade.NormalizeProviderName(canonical)
	e.session.updateProviderFallback(normProv, persisted || savedInMemory, fallbackFlags)

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.refresh()

	storageNote := ""
	if !persisted {
		if saveErr != nil {
			storageNote = fmt.Sprintf(" (In-Memory-Fallback, nicht persistent nach Neustart: %s)", termtext.SanitizeTerminalText(saveErr.Error()))
		} else {
			storageNote = " (In-Memory-Fallback, nicht persistent nach Neustart: keine persistente Konfiguration geladen)"
		}
	}
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Review provider %s: %s%s\n", termtext.SanitizeTerminalText(canonical), action, storageNote), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewCascade(args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("Verwendung: /review cascade <p1> [<p2> ...]")
	}
	cascadeList := make([]string, 0, len(args))
	for _, raw := range args {
		item := strings.TrimSpace(raw)
		if item == "" {
			return 1, errors.New("review.cascade darf keine leeren Einträge enthalten")
		}
		cascadeList = append(cascadeList, item)
	}

	cfg := e.persistentConfig()
	if cfg == nil {
		return 1, errors.New("keine persistente Konfiguration verfügbar (review.cascade kann nicht gespeichert werden)")
	}

	if err := cfg.Save(map[string]any{
		"review": map[string]any{
			"cascade": cascadeList,
		},
	}, true); err != nil {
		return 1, fmt.Errorf("review.cascade konnte nicht gespeichert werden (keine In-Memory-Änderung übernommen): %w", err)
	}

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.refresh()
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Review cascade: %s\n", formatStatusList(cascadeList)), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewMode(rawMode string) (int, error) {
	mode, ok := cascade.ParseReviewMode(rawMode)
	if !ok {
		return 1, fmt.Errorf("ungültiger Review-Modus %q (erlaubt: assist, enforce, off)", rawMode)
	}

	cfg := e.persistentConfig()
	if cfg != nil {
		if err := cfg.Save(map[string]any{
			"review": map[string]any{
				"mode": mode,
			},
		}, true); err != nil {
			return 1, fmt.Errorf("review.mode konnte nicht gespeichert werden (keine In-Memory-Änderung übernommen): %w", err)
		}
	}

	envModeRaw := strings.TrimSpace(os.Getenv(cascade.EnvReviewMode))
	e.session.setRuntimeMode(mode, envModeRaw, cfg == nil || envModeRaw != "")

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.syncTools()
	e.refresh()
	modeNote := ""
	if envModeRaw != "" {
		modeNote = fmt.Sprintf(" (Laufzeit-Override für diese Sitzung; %s hat nach Neustart wieder Vorrang)", cascade.EnvReviewMode)
	} else if cfg == nil {
		modeNote = " (Laufzeit-Override für diese Sitzung; keine persistente Konfiguration geladen)"
	}
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Review mode: %s%s\n", mode, modeNote), core.WriteOptions{})
	return 0, nil
}

func parseCommitRangeArg(raw string) (baseRef, headRef string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("Commit-Bereich darf nicht leer sein")
	}
	if strings.Contains(trimmed, "...") {
		return "", "", fmt.Errorf("ungültiger Commit-Bereich %q (erwartet <base>..<head>)", raw)
	}
	basePart, headPart, ok := strings.Cut(trimmed, "..")
	if !ok || strings.Contains(headPart, "..") {
		return "", "", fmt.Errorf("ungültiger Commit-Bereich %q (erwartet <base>..<head>)", raw)
	}
	cleanBase, err := gitscope.ValidateGitRef("BASE", basePart)
	if err != nil {
		return "", "", err
	}
	cleanHead, err := gitscope.ValidateGitRef("HEAD", headPart)
	if err != nil {
		return "", "", err
	}
	return cleanBase, cleanHead, nil
}

func (e *Extension) runReviewRun(ctx context.Context, args []string) (int, error) {
	if len(args) > 2 {
		return 1, errors.New("Verwendung: /review run [<trigger>] [<base>..<head>]")
	}

	var trigger, baseRef, headRef string
	switch len(args) {
	case 1:
		arg := strings.TrimSpace(args[0])
		if arg == "" {
			return 1, errors.New("Verwendung: /review run [<trigger>] [<base>..<head>]")
		}
		if strings.Contains(arg, "..") {
			var err error
			baseRef, headRef, err = parseCommitRangeArg(arg)
			if err != nil {
				return 1, err
			}
		} else {
			trigger = arg
		}
	case 2:
		trigger = strings.TrimSpace(args[0])
		if trigger == "" || strings.Contains(trigger, "..") {
			return 1, errors.New("Verwendung: /review run [<trigger>] [<base>..<head>]")
		}
		var err error
		baseRef, headRef, err = parseCommitRangeArg(args[1])
		if err != nil {
			return 1, err
		}
	}

	rep, err := e.executeRun(ctx, runInput{
		Trigger: trigger,
		BaseRef: baseRef,
		HeadRef: headRef,
	})
	if err != nil {
		return 1, err
	}

	core.ResolveUI(e.UI).Write(fmt.Sprintf("Review run %s: stage=%s verdict=%s coverageDeficit=%t dir=%s\n",
		termtext.SanitizeTerminalText(rep.RunID),
		termtext.SanitizeTerminalText(rep.StageName),
		termtext.SanitizeTerminalText(rep.Verdict),
		rep.CoverageDeficit,
		termtext.SanitizeTerminalText(rep.RunDir),
	), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewApprove(ctx context.Context, args []string) (int, error) {
	if len(args) != 2 {
		return 1, errors.New("Verwendung: /review approve <task-id> <runId>")
	}
	taskID := args[0]
	runID := args[1]

	if err := cascade.ValidatePathSegment("task-id", taskID); err != nil {
		return 1, err
	}
	if err := cascade.ValidatePathSegment("runId", runID); err != nil {
		return 1, err
	}

	rc, _, err := e.effectiveConfig()
	if err != nil {
		return 1, err
	}
	repoRoot := e.resolveRepoRoot(ctx)
	repoID := e.resolveRepoID(repoRoot)

	prevRec, err := LoadPreviousRecord(rc, repoRoot, repoID, taskID, runID)
	if err != nil {
		return 1, err
	}

	approvedBy := strings.TrimSpace(os.Getenv("USER"))
	if approvedBy == "" {
		approvedBy = "user"
	}

	updated, err := AttachUserApproval(rc, repoRoot, repoID, taskID, runID, cascade.UserApproval{
		Approved:     true,
		ApprovedBy:   approvedBy,
		ApprovedAt:   core.Now(e.Now).UTC().UTC(),
		RunID:        prevRec.RunID,
		RecordSHA256: prevRec.RecordSHA256,
	})
	if err != nil {
		return 1, err
	}

	e.refresh()
	core.ResolveUI(e.UI).Write(fmt.Sprintf("Review approved: task=%s runId=%s stage=%s verdict=%s gaps=%d recordSha256=%s\n",
		termtext.SanitizeTerminalText(updated.TaskID),
		termtext.SanitizeTerminalText(updated.RunID),
		termtext.SanitizeTerminalText(updated.Stage.String()),
		termtext.SanitizeTerminalText(updated.Verdict),
		len(updated.Gaps),
		termtext.SanitizeTerminalText(updated.RecordSHA256),
	), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewVerify(ctx context.Context, args []string) (int, error) {
	if len(args) > 1 {
		return 1, errors.New("Verwendung: /review verify [<task-id>]")
	}
	explicitTaskID := ""
	if len(args) == 1 {
		if err := cascade.ValidatePathSegment("task-id", args[0]); err != nil {
			return 1, err
		}
		explicitTaskID = args[0]
	}

	rep, err := e.executeVerify(ctx, explicitTaskID, "", "HEAD")
	if err != nil {
		return 1, err
	}
	if !rep.Passed {
		return 1, fmt.Errorf("Verify-Gate fehlgeschlagen: %s", termtext.SanitizeTerminalText(strings.Join(rep.Violations, "; ")))
	}

	core.ResolveUI(e.UI).Write(fmt.Sprintf("Review verify PASSED: task=%s runId=%s stage=%s head=%s\n",
		termtext.SanitizeTerminalText(rep.TaskID),
		termtext.SanitizeTerminalText(rep.RunID),
		termtext.SanitizeTerminalText(rep.StageName),
		termtext.SanitizeTerminalText(rep.CurrentHeadSHA),
	), core.WriteOptions{Color: "success"})
	return 0, nil
}
