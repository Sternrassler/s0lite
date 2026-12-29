package review

import (
	"context"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/cascade"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"github.com/Sternrassler/s0lite/internal/plugins/review/shellguard"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/redact"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

const (
	reviewInvokeWrappedExtra  = "_review_invoke_wrapped"
	reviewDeliveryActiveExtra = "_review_delivery_active"
)

func (e *Extension) onToolsGroup(call *core.Call) error {
	if e == nil || call == nil || len(call.Args) != 1 || !e.isPluginActive() {
		return nil
	}
	n, ok := call.Args[0].(int)
	if !ok || n <= 1 {
		return nil
	}
	e.guard.beginParallelBatch(n)
	return nil
}

func (e *Extension) onAgentMore(_ *core.Call) error {
	if e == nil {
		return nil
	}
	e.guard.clearIdleParallelBatch()
	return nil
}

func (e *Extension) wrapToolsRun(call *core.Call, next func() error) error {
	if e == nil {
		return next()
	}
	defer e.guard.finishBatchItem()
	return next()
}

func (e *Extension) wrapToolsInvoke(call *core.Call, next func() error) error {
	if e == nil || call == nil {
		return next()
	}
	e.guard.enterToolInvoke(call)
	defer e.guard.leaveToolInvoke(call)

	return next()
}

func (e *Extension) checkRunningTerminalSessions(ctx context.Context, label string) string {
	if e.TerminalBusyFunc != nil {
		if e.TerminalBusyFunc() {
			return label + ": aktive oder im Hintergrund laufende Terminal-Sessions sind im Modus enforce wegen TOCTOU-Gefahr blockiert"
		}
		return ""
	}
	res, err := e.hooks().InvokeContext(ctx, core.HookTerminalRunning, nil)
	if err != nil {
		return fmt.Sprintf("%s: Zustand laufender Terminal-Sessions nicht ermittelbar: %v", label, err)
	}
	switch v := res.(type) {
	case int:
		if v > 0 {
			return fmt.Sprintf("%s: %d aktive oder im Hintergrund laufende Terminal-Session(s) blockieren Delivery im Modus enforce wegen TOCTOU-Gefahr", label, v)
		}
	case bool:
		if v {
			return label + ": aktive oder im Hintergrund laufende Terminal-Sessions sind im Modus enforce wegen TOCTOU-Gefahr blockiert"
		}
	case nil:
		return ""
	default:
		return fmt.Sprintf("%s: unerwarteter Rückgabetyp %T von terminal.running im Modus enforce", label, res)
	}
	return ""
}

// resolveDeliveryGuardMode ermittelt vorrangig den effektiven Review-Modus (Laufzeit,
// S0LITE_REVIEW_MODE, review.mode, Default assist), bevor die übrigen Konfigurationsfelder
// strikt validiert werden. So bleiben terminal-Aufrufe bei eindeutigem Modus assist/off
// nutzbar, während ein nicht bestimmbarer Modus oder eine ungültige Konfiguration im Modus
// enforce weiterhin fail-closed blockieren.
func (e *Extension) resolveDeliveryGuardMode() (string, error) {
	envNow := strings.TrimSpace(os.Getenv(cascade.EnvReviewMode))
	runtimeMode, hasRuntime := e.session.runtimeModeForEnv(envNow)
	if hasRuntime {
		if norm, valid := cascade.ParseReviewMode(runtimeMode); valid {
			return norm, nil
		}
		return "", fmt.Errorf("review.mode (Laufzeit): ungültiger Modus %q (erlaubt: assist, enforce, off)", runtimeMode)
	}

	if envModeRaw, ok := os.LookupEnv(cascade.EnvReviewMode); ok && strings.TrimSpace(envModeRaw) != "" {
		norm, valid := cascade.ParseReviewMode(envModeRaw)
		if !valid {
			return "", fmt.Errorf("%s: ungültiger Modus %q (erlaubt: assist, enforce, off)", cascade.EnvReviewMode, envModeRaw)
		}
		return norm, nil
	}

	coreCfg := e.config()
	if coreCfg == nil {
		return cascade.DefaultMode, nil
	}
	rawReview, exists := coreCfg.Get("review")
	if !exists || rawReview == nil {
		return cascade.DefaultMode, nil
	}
	reviewMap, ok := rawReview.(map[string]any)
	if !ok {
		return "", fmt.Errorf("review: Objekt erwartet (bekam %T)", rawReview)
	}
	rawMode, hasMode := reviewMap["mode"]
	if !hasMode || rawMode == nil {
		return cascade.DefaultMode, nil
	}
	s, ok := rawMode.(string)
	if !ok {
		return "", fmt.Errorf("review.mode: Zeichenkette erwartet (bekam %T)", rawMode)
	}
	norm, valid := cascade.ParseReviewMode(s)
	if !valid {
		return "", fmt.Errorf("review.mode: ungültiger Modus %q (erlaubt: assist, enforce, off)", s)
	}
	return norm, nil
}

func (e *Extension) onToolsInvoke(call *core.Call) error {
	if call == nil || call.HasResult() || call.Err != nil || !e.isPluginActive() {
		return nil
	}
	if len(call.Args) == 0 {
		return nil
	}
	tool, ok := call.Args[0].(tools.Tool)
	if !ok || tool.Name != "terminal" {
		return nil
	}

	mode, modeErr := e.resolveDeliveryGuardMode()
	if modeErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("Review-Konfiguration ungültig: %v", modeErr))
		return nil
	}
	if mode != cascade.ModeEnforce {
		return nil
	}

	rc, _, cfgErr := e.effectiveConfig()
	if cfgErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("Review-Konfiguration ungültig: %v", cfgErr))
		return nil
	}
	if rc.Mode != cascade.ModeEnforce {
		return nil
	}

	if e.guard.isDeliveryActive() {
		e.blockTerminalCall(call, "paralleler Terminal-Aufruf während einer laufenden Delivery-Prüfung/-Ausführung ist im Modus enforce blockiert")
		return nil
	}

	var args map[string]any
	if len(call.Args) > 1 && call.Args[1] != nil {
		var mapOK bool
		args, mapOK = call.Args[1].(map[string]any)
		if !mapOK {
			e.blockTerminalCall(call, fmt.Sprintf("ungültig typisierte Tool-Argumente (%T) im Modus enforce nicht erlaubt", call.Args[1]))
			return nil
		}
	}

	req, reqErr := terminal.ParseRequest(args)
	if reqErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("ungültige Terminal-Argumente: %v", reqErr))
		return nil
	}
	if req.Input != "" {
		e.blockTerminalCall(call, "Senden von \"input\" an einen laufenden Prozess ist im Modus enforce blockiert")
		return nil
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil
	}

	intent, blockReason := shellguard.AnalyzeTerminalCommand(req.Command)
	if blockReason != "" {
		e.blockTerminalCall(call, blockReason)
		return nil
	}
	if intent == nil {
		return nil
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Reset {
		e.blockTerminalCall(call, intent.CommandLabel+" mit reset=true ist im Modus enforce blockiert, da der Reset das Shell-Arbeitsverzeichnis zurücksetzt")
		return nil
	}
	if concurrencyErr := e.guard.tryBeginDelivery(call, intent.CommandLabel); concurrencyErr != "" {
		e.blockTerminalCall(call, concurrencyErr)
		return nil
	}
	if busyErr := e.checkRunningTerminalSessions(ctx, intent.CommandLabel); busyErr != "" {
		e.blockTerminalCall(call, busyErr)
		return nil
	}
	e.verifyDeliveryIntent(ctx, call, rc, req.Session, intent)
	return nil
}

func (e *Extension) blockTerminalCall(call *core.Call, reason string) {
	msg := "Fehler: Review-Delivery-Guard (Modus enforce) blockiert terminal: " + strings.TrimSpace(reason)
	call.SetResult(tools.Result{
		Text: redact.Scan(msg).Text,
		OK:   new(false),
	})
}

func (e *Extension) resolveSessionCwd(ctx context.Context, session int, label string) (string, string) {
	var cwdStr string
	if e.TerminalCwdFunc != nil {
		got, ok := e.TerminalCwdFunc(session)
		if !ok || strings.TrimSpace(got) == "" {
			return "", fmt.Sprintf("%s: aktuelles Shell-Arbeitsverzeichnis für Session %d fehlt", label, session)
		}
		cwdStr = got
	} else {
		cwdRes, cwdErr := e.hooks().InvokeContext(ctx, core.HookTerminalCwd, nil, session)
		if cwdErr != nil {
			return "", fmt.Sprintf("%s: Shell-Arbeitsverzeichnis für Session %d nicht ermittelbar: %v", label, session, cwdErr)
		}
		var ok bool
		cwdStr, ok = cwdRes.(string)
		if !ok || strings.TrimSpace(cwdStr) == "" {
			return "", fmt.Sprintf("%s: aktuelles Shell-Arbeitsverzeichnis für Session %d fehlt", label, session)
		}
	}
	effectiveCwd := filepath.Clean(strings.TrimSpace(cwdStr))
	if info, statErr := os.Stat(effectiveCwd); statErr != nil || !info.IsDir() {
		return "", fmt.Sprintf("%s: Shell-Arbeitsverzeichnis %q ist kein erreichbares Verzeichnis", label, effectiveCwd)
	}
	if resolvedCwd, evalErr := filepath.EvalSymlinks(effectiveCwd); evalErr == nil && strings.TrimSpace(resolvedCwd) != "" {
		effectiveCwd = filepath.Clean(resolvedCwd)
	}
	return effectiveCwd, ""
}

func (e *Extension) verifyDeliveryIntent(
	ctx context.Context,
	call *core.Call,
	rc cascade.Config,
	session int,
	intent *shellguard.DeliveryIntent,
) {
	effectiveCwd, cwdErr := e.resolveSessionCwd(ctx, session, intent.CommandLabel)
	if cwdErr != "" {
		e.blockTerminalCall(call, cwdErr)
		return
	}
	if envErr := shellguard.CheckInheritedProcessEnv(intent.IsGhDelivery, shellguard.HasRelativeCd(intent)); envErr != "" {
		e.blockTerminalCall(call, fmt.Sprintf("%s: %s", intent.CommandLabel, envErr))
		return
	}

	resolvedIntent, resolvedCwd, isDelivery, resolveErr := shellguard.ResolvePendingDeliveryIntent(ctx, effectiveCwd, intent)
	if resolveErr != "" {
		e.blockTerminalCall(call, resolveErr)
		return
	}
	if !isDelivery {
		return
	}
	intent = resolvedIntent
	effectiveCwd = resolvedCwd

	topRaw, topErr := gitscope.RunGit(ctx, effectiveCwd, "rev-parse", "--show-toplevel")
	if topErr != nil || strings.TrimSpace(string(topRaw)) == "" {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Verzeichnis %q ist kein Git-Repository", intent.CommandLabel, effectiveCwd))
		return
	}
	repoRoot := filepath.Clean(strings.TrimSpace(string(topRaw)))
	repoID := e.resolveRepoIDForTarget(repoRoot)

	taskID, taskErr := e.resolveTaskID(ctx, "")
	if taskErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Task-ID nicht auflösbar: %v", intent.CommandLabel, taskErr))
		return
	}

	runID, runErr := findLatestRunID(rc, repoRoot, repoID, taskID)
	if runErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Review-Runs für Repo %q nicht lesbar: %v", intent.CommandLabel, repoID, runErr))
		return
	}
	if runID == "" {
		if memRun, hasMem := e.session.lastRunForTask(taskID); hasMem && (memRun.RepoID == "" || memRun.RepoID == repoID) {
			runID = memRun.RunID
		}
	}
	if runID == "" {
		e.blockTerminalCall(call, fmt.Sprintf("%s: kein Review-Run für Repository %q und Task %q vorhanden", intent.CommandLabel, repoID, taskID))
		return
	}

	cleanRef, refErr := shellguard.ResolveTargetRef(ctx, repoRoot, intent)
	if refErr != "" {
		e.blockTerminalCall(call, refErr)
		return
	}

	vRes, vErr := Verify(ctx, VerifyRequest{
		Config:   rc,
		RepoRoot: repoRoot,
		RepoID:   repoID,
		TaskID:   taskID,
		RunID:    runID,
		HeadRef:  cleanRef,
	})
	stage := vRes.StageDecision.Stage
	verdict := ""
	if vRes.Record != nil {
		stage = vRes.Record.Stage
		verdict = vRes.Record.Verdict
	}
	violations := slices.Clone(vRes.Violations)
	if vErr != nil && len(violations) == 0 {
		violations = []string{vErr.Error()}
	}
	passed := vErr == nil && vRes.Passed
	e.session.recordVerify(VerifyReport{
		TaskID:           taskID,
		RunID:            runID,
		Passed:           passed,
		RunDir:           vRes.RunDir,
		CurrentHeadSHA:   vRes.CurrentHeadSHA,
		ArtifactFollowUp: vRes.ArtifactFollowUp,
		Stage:            stage,
		StageName:        stage.String(),
		Verdict:          verdict,
		Violations:       violations,
		Result:           vRes,
	})
	e.refresh()
	if !passed {
		detail := strings.Join(violations, "; ")
		if detail == "" {
			detail = "Verify-Gate nicht bestanden"
		}
		e.blockTerminalCall(call, fmt.Sprintf("%s im Repository %q (Ref %q, Run %q) abgelehnt: %s",
			intent.CommandLabel, repoRoot, cleanRef, runID, detail))
		return
	}
}
