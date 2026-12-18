package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/llm"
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
		cleaned[i] = core.SanitizeTerminalText(item)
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
	sel := &CascadeSelector{
		Config:     rc,
		CoreConfig: coreCfg,
		Client:     e.client(),
		Hooks:      e.hooks(),
		Now:        e.now,
	}
	preflight, preErr := sel.PreflightCandidates(ctx, CascadeRequest{
		WriterVendors: writerSnap.WriterVendors,
		WriterModels:  writerSnap.WriterModels,
		Candidates:    candidates,
	})

	e.mu.Lock()
	hasScope := e.hasScope
	scopeRep := e.lastScope.report
	hasRun := e.hasRun
	runRep := e.lastRun.report
	hasVerify := e.hasVerify
	verifyRep := e.lastVerify.report
	e.mu.Unlock()

	u := e.ui()
	u.Write(fmt.Sprintf("Review mode: %s (Herkunft: %s)\n", core.SanitizeTerminalText(rc.Mode), core.SanitizeTerminalText(modeSource)), core.WriteOptions{})
	u.Write(fmt.Sprintf("Record dir: %s (repoId: %s, taskId: %s)\n",
		core.SanitizeTerminalText(rc.RecordDir),
		core.SanitizeTerminalText(repoID),
		core.SanitizeTerminalText(taskID),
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

	if len(rc.Cascade) == 0 {
		u.Write("Cascade: (nicht konfiguriert)\n", core.WriteOptions{})
	} else if preErr != nil {
		u.Write(fmt.Sprintf("Cascade error: %s\n", core.SanitizeTerminalText(preErr.Error())), core.WriteOptions{Color: "warning"})
	} else {
		u.Write(fmt.Sprintf("Cascade (%s):\n", formatStatusList(rc.Cascade)), core.WriteOptions{})
		for _, att := range preflight {
			modelDisp := att.Model
			if modelDisp == "" {
				modelDisp = "-"
			}
			u.Write(fmt.Sprintf("  - %s -> %s/%s [vendor=%s, active=%t, outcome=%s, auth=%s, rateLimit=%s]: %s\n",
				core.SanitizeTerminalText(att.Candidate),
				core.SanitizeTerminalText(att.Provider),
				core.SanitizeTerminalText(modelDisp),
				core.SanitizeTerminalText(att.Vendor),
				att.Active,
				core.SanitizeTerminalText(string(att.Outcome)),
				core.SanitizeTerminalText(att.AuthStatus),
				core.SanitizeTerminalText(string(att.RateLimitStatus)),
				core.SanitizeTerminalText(att.Reason),
			), core.WriteOptions{})
		}
	}

	if hasScope {
		u.Write(fmt.Sprintf("Last scope: stage=%s (%s), files=%d, bundles=%d, missing=%s\n",
			core.SanitizeTerminalText(scopeRep.StageName),
			core.SanitizeTerminalText(scopeRep.SnapshotMode),
			scopeRep.FileCount,
			scopeRep.BundleCount,
			formatStatusList(scopeRep.MissingEvidence),
		), core.WriteOptions{})
	} else {
		u.Write("Last scope: (keiner)\n", core.WriteOptions{})
	}

	if hasRun {
		u.Write(fmt.Sprintf("Last run: runId=%s, taskId=%s, stage=%s, verdict=%s, coverageDeficit=%t, dir=%s\n",
			core.SanitizeTerminalText(runRep.RunID),
			core.SanitizeTerminalText(runRep.TaskID),
			core.SanitizeTerminalText(runRep.StageName),
			core.SanitizeTerminalText(runRep.Verdict),
			runRep.CoverageDeficit,
			core.SanitizeTerminalText(runRep.RunDir),
		), core.WriteOptions{})
	} else {
		u.Write("Last run: (keiner)\n", core.WriteOptions{})
	}

	if hasVerify {
		u.Write(fmt.Sprintf("Last verify: runId=%s, taskId=%s, passed=%t, violations=%d\n",
			core.SanitizeTerminalText(verifyRep.RunID),
			core.SanitizeTerminalText(verifyRep.TaskID),
			verifyRep.Passed,
			len(verifyRep.Violations),
		), core.WriteOptions{})
		for _, v := range verifyRep.Violations {
			u.Write(fmt.Sprintf("  - violation: %s\n", core.SanitizeTerminalText(v)), core.WriteOptions{Color: "warning"})
		}
	} else {
		u.Write("Last verify: (keiner)\n", core.WriteOptions{})
	}

	return 0, nil
}

func resolveProviderTarget(cfg *core.Config, input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", false
	}
	if cfg != nil {
		if canonical, _, ok := extensions.ResolveProviderKey(cfg, trimmed); ok {
			return canonical, true
		}
	}
	if p, ok := llm.Presets.Get(trimmed); ok {
		if strings.TrimSpace(p.Name) != "" {
			return p.Name, true
		}
		return trimmed, true
	}
	allPresets := llm.Presets.All()
	keys := make([]string, 0, len(allPresets))
	for k := range allPresets {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if strings.EqualFold(k, trimmed) {
			return k, true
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

	normProv := NormalizeProviderName(canonical)
	e.mu.Lock()
	if persisted || savedInMemory {
		delete(e.providerExtrasFallback, normProv)
	} else {
		if e.providerExtrasFallback == nil {
			e.providerExtrasFallback = make(map[string]map[string]bool)
		}
		existing := e.providerExtrasFallback[normProv]
		if existing == nil {
			existing = make(map[string]bool)
			e.providerExtrasFallback[normProv] = existing
		}
		for k, v := range fallbackFlags {
			existing[k] = v
		}
	}
	e.mu.Unlock()

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.refresh()

	storageNote := ""
	if !persisted {
		if saveErr != nil {
			storageNote = fmt.Sprintf(" (In-Memory-Fallback, nicht persistent nach Neustart: %s)", core.SanitizeTerminalText(saveErr.Error()))
		} else {
			storageNote = " (In-Memory-Fallback, nicht persistent nach Neustart: keine persistente Konfiguration geladen)"
		}
	}
	e.ui().Write(fmt.Sprintf("Review provider %s: %s%s\n", core.SanitizeTerminalText(canonical), action, storageNote), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewCascade(args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("Verwendung: /review cascade <p1> [<p2> ...]")
	}
	cascade := make([]string, 0, len(args))
	for _, raw := range args {
		item := strings.TrimSpace(raw)
		if item == "" {
			return 1, errors.New("review.cascade darf keine leeren Einträge enthalten")
		}
		cascade = append(cascade, item)
	}

	cfg := e.persistentConfig()
	if cfg == nil {
		return 1, errors.New("keine persistente Konfiguration verfügbar (review.cascade kann nicht gespeichert werden)")
	}

	if err := cfg.Save(map[string]any{
		"review": map[string]any{
			"cascade": cascade,
		},
	}, true); err != nil {
		return 1, fmt.Errorf("review.cascade konnte nicht gespeichert werden (keine In-Memory-Änderung übernommen): %w", err)
	}

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.refresh()
	e.ui().Write(fmt.Sprintf("Review cascade: %s\n", formatStatusList(cascade)), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewMode(rawMode string) (int, error) {
	mode, ok := parseReviewMode(rawMode)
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

	envModeRaw := strings.TrimSpace(os.Getenv(EnvReviewMode))
	e.setRuntimeMode(mode, envModeRaw, cfg == nil || envModeRaw != "")

	if e.Tracker != nil {
		e.Tracker.Config = e.config()
		_ = e.Tracker.ReloadConfig()
	}
	e.syncTools()
	e.refresh()
	modeNote := ""
	if envModeRaw != "" {
		modeNote = fmt.Sprintf(" (Laufzeit-Override für diese Sitzung; %s hat nach Neustart wieder Vorrang)", EnvReviewMode)
	} else if cfg == nil {
		modeNote = " (Laufzeit-Override für diese Sitzung; keine persistente Konfiguration geladen)"
	}
	e.ui().Write(fmt.Sprintf("Review mode: %s%s\n", mode, modeNote), core.WriteOptions{})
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
	cleanBase, err := validateGitRef("BASE", basePart)
	if err != nil {
		return "", "", err
	}
	cleanHead, err := validateGitRef("HEAD", headPart)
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

	rep, err := e.executeRun(ctx, RunInput{
		Trigger: trigger,
		BaseRef: baseRef,
		HeadRef: headRef,
	})
	if err != nil {
		return 1, err
	}

	e.ui().Write(fmt.Sprintf("Review run %s: stage=%s verdict=%s coverageDeficit=%t dir=%s\n",
		core.SanitizeTerminalText(rep.RunID),
		core.SanitizeTerminalText(rep.StageName),
		core.SanitizeTerminalText(rep.Verdict),
		rep.CoverageDeficit,
		core.SanitizeTerminalText(rep.RunDir),
	), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewApprove(ctx context.Context, args []string) (int, error) {
	if len(args) != 2 {
		return 1, errors.New("Verwendung: /review approve <task-id> <runId>")
	}
	taskID := args[0]
	runID := args[1]

	if err := ValidatePathSegment("task-id", taskID); err != nil {
		return 1, err
	}
	if err := ValidatePathSegment("runId", runID); err != nil {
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

	updated, err := AttachUserApproval(rc, repoRoot, repoID, taskID, runID, UserApproval{
		Approved:     true,
		ApprovedBy:   approvedBy,
		ApprovedAt:   e.now().UTC(),
		RunID:        prevRec.RunID,
		RecordSHA256: prevRec.RecordSHA256,
	})
	if err != nil {
		return 1, err
	}

	e.refresh()
	e.ui().Write(fmt.Sprintf("Review approved: task=%s runId=%s stage=%s verdict=%s gaps=%d recordSha256=%s\n",
		core.SanitizeTerminalText(updated.TaskID),
		core.SanitizeTerminalText(updated.RunID),
		core.SanitizeTerminalText(updated.Stage.String()),
		core.SanitizeTerminalText(updated.Verdict),
		len(updated.Gaps),
		core.SanitizeTerminalText(updated.RecordSHA256),
	), core.WriteOptions{})
	return 0, nil
}

func (e *Extension) runReviewVerify(ctx context.Context, args []string) (int, error) {
	if len(args) > 1 {
		return 1, errors.New("Verwendung: /review verify [<task-id>]")
	}
	explicitTaskID := ""
	if len(args) == 1 {
		if err := ValidatePathSegment("task-id", args[0]); err != nil {
			return 1, err
		}
		explicitTaskID = args[0]
	}

	rep, err := e.executeVerify(ctx, explicitTaskID, "", "HEAD")
	if err != nil {
		return 1, err
	}
	if !rep.Passed {
		return 1, fmt.Errorf("Verify-Gate fehlgeschlagen: %s", core.SanitizeTerminalText(strings.Join(rep.Violations, "; ")))
	}

	e.ui().Write(fmt.Sprintf("Review verify PASSED: task=%s runId=%s stage=%s head=%s\n",
		core.SanitizeTerminalText(rep.TaskID),
		core.SanitizeTerminalText(rep.RunID),
		core.SanitizeTerminalText(rep.StageName),
		core.SanitizeTerminalText(rep.CurrentHeadSHA),
	), core.WriteOptions{Color: "success"})
	return 0, nil
}
