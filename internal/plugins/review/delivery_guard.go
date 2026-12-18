package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/tools"
)

// Delivery-Guard-Grenzen: Der Guard prüft terminal-Aufrufe im Modus enforce strikt
// fail-closed (inkl. gängiger Kommando-Wrapper, Git-Aliase, effektiver Push-Konfiguration
// und Blockade zustandsverändernder Shell-/Alias-/Config-Mutationen). Beliebige opake
// Skriptdateien oder Binaries (z. B. ./deploy.sh), die intern Delivery-Befehle ausführen,
// sind konstruktionsbedingt nicht vollständig statisch analysierbar.
//
// Umgebungs- und Konfigurationsgrenze: checkInheritedProcessEnv und gitConfigQueryEnv
// lesen ausschließlich die Prozessumgebung von s0lite, nicht den Laufzeit-Zustand einer
// bereits gestarteten PTY-Terminal-Shell. Mutationen an HOME, XDG_CONFIG_HOME, PATH oder
// GIT_*, die vor dem Wechsel in den Modus enforce (etwa unter assist/off oder bei
// deaktiviertem Plugin) oder über nicht statisch erfasste Shell-Pfade erfolgten, bleiben
// daher außerhalb dieser Prüfung; beim Wechsel auf enforce empfiehlt sich ein Shell-Reset
// (/terminals kill all bzw. reset=true).

type dirChange struct {
	Path     string
	IsCd     bool
	Physical bool
}

type pendingGitAliasRef struct {
	StmtIdx       int
	Subcommand    string
	Args          []shellWord
	Assigns       []envAssign
	ForbiddenOpt  string
	InlineAliases map[string]string
	AliasVisited  map[string]bool
	AliasDepth    int
	DirChanges    []dirChange
	DirErr        string
	PreCmdErr     string
	ChainErr      string
}

type deliveryIntent struct {
	CommandLabel        string
	DirChanges          []dirChange
	TargetRef           string
	IsGitPush           bool
	IsGhDelivery        bool
	ImplicitPushRefspec bool
	PushRemote          string
	GhReleaseTag        string
	PushSafeRecurse     bool
	PushNoFollowTags    bool
	PushNoVerify        bool
	PendingGitAlias     bool
	GitSubcommand       string
	GitSubArgs          []shellWord
	GitAssigns          []envAssign
	GitForbiddenOpt     string
	GitInlineAliases    map[string]string
	GitAliasVisited     map[string]bool
	GitAliasDepth       int
	PendingAliases      []pendingGitAliasRef
}

type shellArithExpr struct {
	expr  string
	label string
}

type shellWord struct {
	value               string
	anyQuoted           bool
	hasVar              bool
	hasCmdSub           bool
	hasANSI             bool
	hasWildcard         bool
	isEnvAssign         bool
	envName             string
	envSubscript        string
	envHasSubscript     bool
	envSubscriptDynamic bool
	envRHS              string
	envValDynamic       bool
	cmdSubs             []string
	arithExprs          []shellArithExpr
	blockReasons        []string
}

func (w shellWord) isDynamic() bool {
	return w.hasVar || w.hasCmdSub || w.hasANSI
}

type shellStmt struct {
	words []shellWord
	// aus Redirections / unquoted Heredocs
	cmdSubs      []string
	arithExprs   []shellArithExpr
	blockReasons []string
	condExprs    [][]shellWord
	// rohe Heredoc-Bodys und Here-Strings (<<<) dieser Anweisung
	heredocBodies     []string
	hereStrings       []shellWord
	hasInputRedir     bool
	hasFileInputRedir bool
	// "", ";", "\n", "&&", "||", "|", "|&", "&"
	sepAfter     string
	pipeFromPrev bool
	hasSubshell  bool
	hasCompound  bool
}

type envAssign struct {
	name             string
	dynamic          bool
	hasANSI          bool
	subscript        string
	hasSubscript     bool
	subscriptDynamic bool
	rhs              string
}

func envAssignFromWord(w shellWord) envAssign {
	return envAssign{
		name:             w.envName,
		dynamic:          w.envValDynamic || w.isDynamic(),
		hasANSI:          w.hasANSI,
		subscript:        w.envSubscript,
		hasSubscript:     w.envHasSubscript,
		subscriptDynamic: w.envSubscriptDynamic,
		rhs:              w.envRHS,
	}
}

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
	e.guardMu.Lock()
	e.parallelBatchRemaining += n
	e.parallelBatchActive = true
	e.guardMu.Unlock()
	return nil
}

func (e *Extension) onAgentMore(_ *core.Call) error {
	if e == nil {
		return nil
	}
	e.guardMu.Lock()
	if e.parallelBatchRemaining == 0 {
		e.parallelBatchActive = false
	}
	e.guardMu.Unlock()
	return nil
}

func (e *Extension) wrapToolsRun(call *core.Call, next func() error) error {
	if e == nil {
		return next()
	}
	defer func() {
		e.guardMu.Lock()
		if e.parallelBatchRemaining > 0 {
			e.parallelBatchRemaining--
			if e.parallelBatchRemaining == 0 {
				e.parallelBatchActive = false
			}
		}
		e.guardMu.Unlock()
	}()
	return next()
}

func (e *Extension) wrapToolsInvoke(call *core.Call, next func() error) error {
	if e == nil || call == nil {
		return next()
	}
	if call.Extras == nil {
		call.Extras = make(map[string]any)
	}
	call.Extras[reviewInvokeWrappedExtra] = true

	e.guardMu.Lock()
	e.inFlightToolInvokes++
	e.guardMu.Unlock()

	defer func() {
		e.guardMu.Lock()
		if e.inFlightToolInvokes > 0 {
			e.inFlightToolInvokes--
		}
		if active, _ := call.Extras[reviewDeliveryActiveExtra].(bool); active {
			delete(call.Extras, reviewDeliveryActiveExtra)
			if e.activeDeliveryCount > 0 {
				e.activeDeliveryCount--
			}
		}
		e.guardMu.Unlock()
	}()

	return next()
}

func (e *Extension) isDeliveryActive() bool {
	e.guardMu.Lock()
	defer e.guardMu.Unlock()
	return e.activeDeliveryCount > 0
}

func (e *Extension) tryBeginDelivery(call *core.Call, label string) string {
	e.guardMu.Lock()
	defer e.guardMu.Unlock()
	if e.parallelBatchActive || e.parallelBatchRemaining > 1 {
		return fmt.Sprintf("%s: parallele Tool-Aufrufe in derselben Nachricht sind im Modus enforce wegen TOCTOU-Gefahr blockiert", label)
	}
	if e.inFlightToolInvokes > 1 {
		return fmt.Sprintf("%s: parallele Tool-Ausführung ist im Modus enforce wegen TOCTOU-Gefahr blockiert", label)
	}
	if e.activeDeliveryCount > 0 {
		return fmt.Sprintf("%s: parallele Delivery-Ausführung ist im Modus enforce blockiert", label)
	}
	if call != nil && call.Extras != nil {
		if wrapped, _ := call.Extras[reviewInvokeWrappedExtra].(bool); wrapped {
			e.activeDeliveryCount++
			call.Extras[reviewDeliveryActiveExtra] = true
		}
	}
	return ""
}

func (e *Extension) checkRunningTerminalSessions(ctx context.Context, label string) string {
	if e.TerminalBusyFunc != nil {
		if e.TerminalBusyFunc() {
			return fmt.Sprintf("%s: aktive oder im Hintergrund laufende Terminal-Sessions sind im Modus enforce wegen TOCTOU-Gefahr blockiert", label)
		}
		return ""
	}
	res, err := e.hooks().InvokeContext(ctx, "terminal.running", nil)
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
			return fmt.Sprintf("%s: aktive oder im Hintergrund laufende Terminal-Sessions sind im Modus enforce wegen TOCTOU-Gefahr blockiert", label)
		}
	}
	return ""
}

// resolveDeliveryGuardMode ermittelt vorrangig den effektiven Review-Modus (Laufzeit,
// S0LITE_REVIEW_MODE, review.mode, Default assist), bevor die übrigen Konfigurationsfelder
// strikt validiert werden. So bleiben terminal-Aufrufe bei eindeutigem Modus assist/off
// nutzbar, während ein nicht bestimmbarer Modus oder eine ungültige Konfiguration im Modus
// enforce weiterhin fail-closed blockieren.
func (e *Extension) resolveDeliveryGuardMode() (string, error) {
	envNow := strings.TrimSpace(os.Getenv(EnvReviewMode))
	e.mu.Lock()
	hasRuntime := e.hasRuntimeMode && e.runtimeModeEnvSnap == envNow
	runtimeMode := e.runtimeMode
	e.mu.Unlock()
	if hasRuntime {
		if norm, valid := parseReviewMode(runtimeMode); valid {
			return norm, nil
		}
		return "", fmt.Errorf("review.mode (Laufzeit): ungültiger Modus %q (erlaubt: assist, enforce, off)", runtimeMode)
	}

	if envModeRaw, ok := os.LookupEnv(EnvReviewMode); ok && strings.TrimSpace(envModeRaw) != "" {
		norm, valid := parseReviewMode(envModeRaw)
		if !valid {
			return "", fmt.Errorf("%s: ungültiger Modus %q (erlaubt: assist, enforce, off)", EnvReviewMode, envModeRaw)
		}
		return norm, nil
	}

	coreCfg := e.config()
	if coreCfg != nil {
		if rawReview, exists := coreCfg.Get("review"); exists && rawReview != nil {
			reviewMap, ok := rawReview.(map[string]any)
			if !ok {
				return "", fmt.Errorf("review: Objekt erwartet (bekam %T)", rawReview)
			}
			if rawMode, hasMode := reviewMap["mode"]; hasMode && rawMode != nil {
				s, ok := rawMode.(string)
				if !ok {
					return "", fmt.Errorf("review.mode: Zeichenkette erwartet (bekam %T)", rawMode)
				}
				norm, valid := parseReviewMode(s)
				if !valid {
					return "", fmt.Errorf("review.mode: ungültiger Modus %q (erlaubt: assist, enforce, off)", s)
				}
				return norm, nil
			}
		}
	}

	return DefaultMode, nil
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
	if mode != ModeEnforce {
		return nil
	}

	rc, _, cfgErr := e.effectiveConfig()
	if cfgErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("Review-Konfiguration ungültig: %v", cfgErr))
		return nil
	}
	if rc.Mode != ModeEnforce {
		return nil
	}

	if e.isDeliveryActive() {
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

	intent, blockReason := analyzeTerminalCommand(req.Command)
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
		e.blockTerminalCall(call, fmt.Sprintf("%s mit reset=true ist im Modus enforce blockiert, da der Reset das Shell-Arbeitsverzeichnis zurücksetzt", intent.CommandLabel))
		return nil
	}
	if concurrencyErr := e.tryBeginDelivery(call, intent.CommandLabel); concurrencyErr != "" {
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
		Text: SanitizeAndScan(msg).Text,
		OK:   tools.BoolPtr(false),
	})
}

func (e *Extension) verifyDeliveryIntent(
	ctx context.Context,
	call *core.Call,
	rc Config,
	session int,
	intent *deliveryIntent,
) {
	var cwdStr string
	if e.TerminalCwdFunc != nil {
		got, ok := e.TerminalCwdFunc(session)
		if !ok || strings.TrimSpace(got) == "" {
			e.blockTerminalCall(call, fmt.Sprintf("%s: aktuelles Shell-Arbeitsverzeichnis für Session %d fehlt", intent.CommandLabel, session))
			return
		}
		cwdStr = got
	} else {
		cwdRes, cwdErr := e.hooks().InvokeContext(ctx, "terminal.cwd", nil, session)
		if cwdErr != nil {
			e.blockTerminalCall(call, fmt.Sprintf("%s: Shell-Arbeitsverzeichnis für Session %d nicht ermittelbar: %v", intent.CommandLabel, session, cwdErr))
			return
		}
		var ok bool
		cwdStr, ok = cwdRes.(string)
		if !ok || strings.TrimSpace(cwdStr) == "" {
			e.blockTerminalCall(call, fmt.Sprintf("%s: aktuelles Shell-Arbeitsverzeichnis für Session %d fehlt", intent.CommandLabel, session))
			return
		}
	}
	effectiveCwd := filepath.Clean(strings.TrimSpace(cwdStr))
	if info, statErr := os.Stat(effectiveCwd); statErr != nil || !info.IsDir() {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Shell-Arbeitsverzeichnis %q ist kein erreichbares Verzeichnis", intent.CommandLabel, effectiveCwd))
		return
	}
	if resolvedCwd, evalErr := filepath.EvalSymlinks(effectiveCwd); evalErr == nil && strings.TrimSpace(resolvedCwd) != "" {
		effectiveCwd = filepath.Clean(resolvedCwd)
	}

	hasRelativeCd := false
	for _, dc := range intent.DirChanges {
		if dc.IsCd && !filepath.IsAbs(dc.Path) {
			hasRelativeCd = true
			break
		}
	}
	if !hasRelativeCd {
		for _, pa := range intent.PendingAliases {
			for _, dc := range pa.DirChanges {
				if dc.IsCd && !filepath.IsAbs(dc.Path) {
					hasRelativeCd = true
					break
				}
			}
			if hasRelativeCd {
				break
			}
		}
	}
	if envErr := checkInheritedProcessEnv(intent.IsGhDelivery, hasRelativeCd); envErr != "" {
		e.blockTerminalCall(call, fmt.Sprintf("%s: %s", intent.CommandLabel, envErr))
		return
	}

	if len(intent.PendingAliases) > 0 {
		var resolvedDelivery *deliveryIntent
		var resolvedCwd string
		for _, pa := range intent.PendingAliases {
			if pa.DirErr != "" {
				e.blockTerminalCall(call, pa.DirErr)
				return
			}
			aliasCwd := effectiveCwd
			for _, dc := range pa.DirChanges {
				nextDir, dirErr := resolvePhysicalDirStep(aliasCwd, dc.Path)
				if dirErr != nil {
					e.blockTerminalCall(call, fmt.Sprintf("git %s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", pa.Subcommand, dc.Path))
					return
				}
				aliasCwd = nextDir
			}
			aliasIntent := &deliveryIntent{
				CommandLabel:     "git " + pa.Subcommand,
				DirChanges:       pa.DirChanges,
				PendingGitAlias:  true,
				GitSubcommand:    pa.Subcommand,
				GitSubArgs:       pa.Args,
				GitAssigns:       pa.Assigns,
				GitForbiddenOpt:  pa.ForbiddenOpt,
				GitInlineAliases: pa.InlineAliases,
				GitAliasVisited:  pa.AliasVisited,
				GitAliasDepth:    pa.AliasDepth,
			}
			resolved, isDeliv, extraDirs, aliasErr := resolveConfiguredGitAlias(ctx, aliasCwd, aliasIntent)
			if aliasErr != "" {
				e.blockTerminalCall(call, aliasErr)
				return
			}
			if pa.PreCmdErr != "" {
				e.blockTerminalCall(call, pa.PreCmdErr)
				return
			}
			if !isDeliv {
				continue
			}
			if pa.ChainErr != "" {
				e.blockTerminalCall(call, pa.ChainErr)
				return
			}
			if resolvedDelivery != nil {
				e.blockTerminalCall(call, "mehrere verkettete Delivery-Kommandos sind im Modus enforce blockiert")
				return
			}
			for _, dc := range extraDirs {
				nextDir, dirErr := resolvePhysicalDirStep(aliasCwd, dc.Path)
				if dirErr != nil {
					e.blockTerminalCall(call, fmt.Sprintf("%s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", resolved.CommandLabel, dc.Path))
					return
				}
				aliasCwd = nextDir
			}
			resolvedDelivery = resolved
			resolvedCwd = aliasCwd
		}
		if resolvedDelivery == nil {
			return
		}
		intent = resolvedDelivery
		effectiveCwd = resolvedCwd
	} else {
		for _, dc := range intent.DirChanges {
			nextDir, dirErr := resolvePhysicalDirStep(effectiveCwd, dc.Path)
			if dirErr != nil {
				e.blockTerminalCall(call, fmt.Sprintf("%s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", intent.CommandLabel, dc.Path))
				return
			}
			effectiveCwd = nextDir
		}

		if intent.PendingGitAlias {
			resolved, isDeliv, extraDirs, aliasErr := resolveConfiguredGitAlias(ctx, effectiveCwd, intent)
			if aliasErr != "" {
				e.blockTerminalCall(call, aliasErr)
				return
			}
			if !isDeliv {
				return
			}
			intent = resolved
			for _, dc := range extraDirs {
				nextDir, dirErr := resolvePhysicalDirStep(effectiveCwd, dc.Path)
				if dirErr != nil {
					e.blockTerminalCall(call, fmt.Sprintf("%s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", intent.CommandLabel, dc.Path))
					return
				}
				effectiveCwd = nextDir
			}
		}
	}

	topRaw, topErr := runGit(ctx, effectiveCwd, "rev-parse", "--show-toplevel")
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
		if memRun, hasMem := e.lastRunForTask(taskID); hasMem && (memRun.RepoID == "" || memRun.RepoID == repoID) {
			runID = memRun.RunID
		}
	}
	if runID == "" {
		e.blockTerminalCall(call, fmt.Sprintf("%s: kein Review-Run für Repository %q und Task %q vorhanden", intent.CommandLabel, repoID, taskID))
		return
	}

	targetRef := strings.TrimSpace(intent.TargetRef)
	if intent.IsGitPush {
		effectiveRemote, pushCfgErr := checkGitPushRepoConfig(ctx, repoRoot, intent)
		if pushCfgErr != "" {
			e.blockTerminalCall(call, fmt.Sprintf("%s: %s", intent.CommandLabel, pushCfgErr))
			return
		}
		if intent.ImplicitPushRefspec {
			resolvedRef, refCfgErr := resolveImplicitGitPushTargetRef(ctx, repoRoot, effectiveRemote)
			if refCfgErr != "" {
				e.blockTerminalCall(call, fmt.Sprintf("%s: %s", intent.CommandLabel, refCfgErr))
				return
			}
			targetRef = resolvedRef
		}
	}
	if intent.IsGhDelivery && intent.GhReleaseTag != "" {
		resolvedGhRef, ghRefErr := resolveGhReleaseTargetRef(ctx, repoRoot, intent.GhReleaseTag, targetRef)
		if ghRefErr != "" {
			e.blockTerminalCall(call, fmt.Sprintf("%s: %s", intent.CommandLabel, ghRefErr))
			return
		}
		targetRef = resolvedGhRef
	}
	if targetRef == "" {
		targetRef = "HEAD"
	}
	cleanRef, refErr := validateDeliveryTargetRef(targetRef)
	if refErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Ziel-Ref nicht eindeutig: %v", intent.CommandLabel, refErr))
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
	e.recordVerify(VerifyReport{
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

func pathHasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func resolvePhysicalDirStep(baseDir, target string) (string, error) {
	cur := filepath.Clean(baseDir)
	if resolved, err := filepath.EvalSymlinks(cur); err == nil && strings.TrimSpace(resolved) != "" {
		cur = filepath.Clean(resolved)
	}
	if filepath.IsAbs(target) {
		cur = string(filepath.Separator)
	}
	for _, seg := range strings.Split(target, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
		default:
			next := filepath.Join(cur, seg)
			resolved, err := filepath.EvalSymlinks(next)
			if err != nil {
				return "", err
			}
			info, statErr := os.Stat(resolved)
			if statErr != nil {
				return "", statErr
			}
			if !info.IsDir() {
				return "", fmt.Errorf("%q ist kein Verzeichnis", next)
			}
			cur = filepath.Clean(resolved)
		}
	}
	info, err := os.Stat(cur)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q ist kein Verzeichnis", cur)
	}
	return cur, nil
}

// checkInheritedProcessEnv prüft geerbte Umgebungsvariablen des s0lite-Prozesses
// (nicht Laufzeit-Mutationen innerhalb einer bereits laufenden Terminal-Shell,
// z. B. vor einem Moduswechsel auf enforce).
func checkInheritedProcessEnv(isGh bool, hasRelativeCd bool) string {
	gitVars := []string{
		"GIT_DIR",
		"GIT_WORK_TREE",
		"GIT_COMMON_DIR",
		"GIT_INDEX_FILE",
		"GIT_NAMESPACE",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_EXEC_PATH",
		"GIT_CONFIG",
		"GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_PARAMETERS",
		"GIT_CONFIG_COUNT",
	}
	for _, key := range gitVars {
		if val, ok := os.LookupEnv(key); ok && strings.TrimSpace(val) != "" {
			return fmt.Sprintf("geerbte Prozess-Umgebungsvariable %s ist im Modus enforce für Delivery-Kommandos blockiert", key)
		}
	}
	if hasRelativeCd {
		if val, ok := os.LookupEnv("CDPATH"); ok && val != "" {
			return "geerbte Prozess-Umgebungsvariable CDPATH ist im Modus enforce bei relativem cd vor Delivery-Kommandos blockiert"
		}
	}
	if isGh {
		for _, key := range []string{"GH_REPO", "GH_CONFIG_DIR", "GH_HOST"} {
			if val, ok := os.LookupEnv(key); ok && strings.TrimSpace(val) != "" {
				return fmt.Sprintf("geerbte Prozess-Umgebungsvariable %s ist im Modus enforce für gh-Delivery-Kommandos blockiert", key)
			}
		}
	}
	return ""
}

// gitConfigQueryEnv liefert die minimale Umgebung für Git-Konfigurationsabfragen
// auf Basis der s0lite-Prozessumgebung (HOME, XDG_CONFIG_HOME, PATH). Etwaige
// zuvor außerhalb von enforce in der PTY-Shell geänderte Werte werden nicht aus
// der Shell ausgelesen; beim Wechsel auf enforce empfiehlt sich ein Shell-Reset.
func gitConfigQueryEnv() []string {
	env := make([]string, 0, 6)
	for _, key := range []string{"PATH", "HOME", "XDG_CONFIG_HOME"} {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	env = append(env,
		"LANG=C",
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
	)
	return env
}

func queryGitConfigValues(ctx context.Context, dir string, args ...string) ([]string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fullArgs := append([]string{"config", "--includes", "--null"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = gitConfigQueryEnv()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("git %s fehlgeschlagen: %w (%s)", strings.Join(fullArgs, " "), err, strings.TrimSpace(stderr.String()))
	}
	raw := strings.TrimSuffix(stdout.String(), "\x00")
	if raw == "" {
		return []string{""}, true, nil
	}
	return strings.Split(raw, "\x00"), true, nil
}

type gitConfigScopedEntry struct {
	Scope    string
	Key      string
	Value    string
	HasValue bool
}

func queryGitConfigScopedEntries(ctx context.Context, dir string) ([]gitConfigScopedEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fullArgs := []string{"config", "--includes", "--null", "--show-scope", "--list"}
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = gitConfigQueryEnv()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("git %s fehlgeschlagen: %w (%s)", strings.Join(fullArgs, " "), err, strings.TrimSpace(stderr.String()))
	}
	raw := stdout.String()
	if raw == "" {
		return nil, nil
	}
	if !strings.HasSuffix(raw, "\x00") {
		return nil, fmt.Errorf("unerwartete Ausgabe von git %s ohne NUL-Abschluss", strings.Join(fullArgs, " "))
	}
	parts := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	if len(parts)%2 != 0 {
		return nil, fmt.Errorf("unerwartete Feldanzahl (%d) in git %s", len(parts), strings.Join(fullArgs, " "))
	}
	entries := make([]gitConfigScopedEntry, 0, len(parts)/2)
	for i := 0; i < len(parts); i += 2 {
		scope := strings.ToLower(strings.TrimSpace(parts[i]))
		key, val, hasVal := strings.Cut(parts[i+1], "\n")
		keyLower := strings.ToLower(strings.TrimSpace(key))
		if keyLower == "" {
			continue
		}
		entries = append(entries, gitConfigScopedEntry{
			Scope:    scope,
			Key:      keyLower,
			Value:    val,
			HasValue: hasVal,
		})
	}
	return entries, nil
}

func queryGitConfigValue(ctx context.Context, dir string, args ...string) (string, bool, error) {
	vals, found, err := queryGitConfigValues(ctx, dir, args...)
	if err != nil || !found || len(vals) == 0 {
		return "", found, err
	}
	return vals[len(vals)-1], true, nil
}

func queryGitExecPath(ctx context.Context, dir string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "--exec-path")
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitConfigQueryEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func pathHasRelativeEntries() bool {
	pathEnv, hasPath := os.LookupEnv("PATH")
	if !hasPath {
		return false
	}
	for _, entry := range strings.Split(pathEnv, string(os.PathListSeparator)) {
		if entry == "" || !filepath.IsAbs(entry) {
			return true
		}
	}
	return false
}

func gitSubcommandSearchDependsOnDir(ctx context.Context) bool {
	if pathHasRelativeEntries() {
		return true
	}
	if execPath := queryGitExecPath(ctx, ""); execPath != "" {
		for _, execDir := range strings.Split(execPath, string(os.PathListSeparator)) {
			if execDir != "" && !filepath.IsAbs(execDir) {
				return true
			}
		}
	}
	return false
}

func findGitSubcommandBinary(ctx context.Context, dir, sub string) (string, bool) {
	if strings.TrimSpace(sub) == "" || strings.ContainsAny(sub, "/\\") {
		return "", false
	}
	binName := "git-" + sub
	cleanDir := strings.TrimSpace(dir)
	if execPath := queryGitExecPath(ctx, cleanDir); execPath != "" {
		for _, execDir := range strings.Split(execPath, string(os.PathListSeparator)) {
			if execDir == "" {
				continue
			}
			searchDir := execDir
			if !filepath.IsAbs(searchDir) {
				if cleanDir == "" {
					continue
				}
				searchDir = filepath.Join(cleanDir, searchDir)
			}
			candidate := filepath.Join(searchDir, binName)
			if isExecutableFile(candidate) {
				return candidate, true
			}
		}
	}
	if pathEnv, hasPath := os.LookupEnv("PATH"); hasPath {
		for _, entry := range strings.Split(pathEnv, string(os.PathListSeparator)) {
			searchDir := entry
			if searchDir == "" {
				searchDir = "."
			}
			if !filepath.IsAbs(searchDir) {
				if cleanDir == "" {
					continue
				}
				searchDir = filepath.Join(cleanDir, searchDir)
			}
			candidate := filepath.Join(searchDir, binName)
			if isExecutableFile(candidate) {
				return candidate, true
			}
		}
	} else {
		for _, searchDir := range []string{"/usr/bin", "/bin"} {
			candidate := filepath.Join(searchDir, binName)
			if isExecutableFile(candidate) {
				return candidate, true
			}
		}
	}
	return "", false
}

func isGitBuiltinSubcommand(ctx context.Context, dir, sub string) bool {
	if sub == "" || strings.ContainsAny(sub, " \t\n\r\v\f/\\") {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "--list-cmds=builtins")
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitConfigQueryEnv()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == sub {
			return true
		}
	}
	return false
}

// isValidGitAliasConfigKey prüft, ob "alias."+sub ein syntaktisch gültiger
// Git-Konfigurationsschlüssel gemäß Gits git_config_parse_key ist: kein NUL oder
// Zeilenumbruch, und der Variablenname (nach dem letzten '.') beginnt mit einem
// ASCII-Buchstaben und besteht nur aus ASCII-Alphanumerika oder '-'.
func isValidGitAliasConfigKey(sub string) bool {
	if sub == "" || strings.ContainsAny(sub, "\x00\n") {
		return false
	}
	varName := sub
	if lastDot := strings.LastIndexByte(sub, '.'); lastDot >= 0 {
		varName = sub[lastDot+1:]
	}
	if varName == "" {
		return false
	}
	first := varName[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) {
		return false
	}
	for i := 1; i < len(varName); i++ {
		c := varName[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

const maxGitAliasDepth = 8

func isGitAliasSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// parseGitAliasWords zerlegt einen nicht-Shell-Git-Alias gemäß Git-Argumentsemantik
// (analog zu Gits split_cmdline: Whitespace-Trennung, '...' ohne Backslash-Escapes,
// "..." mit Backslash-Escapes sowie Backslash-Escapes außerhalb von Quotes; keine
// Shell-Umleitungen, Kommentare, Pipes oder Substitutionen).
func parseGitAliasWords(aliasName, aliasVal string) ([]shellWord, string) {
	trimmedLeft := strings.TrimLeft(aliasVal, " \t\n\r\v\f")
	if trimmedLeft == "" {
		return nil, fmt.Sprintf("leerer Git-Alias alias.%s ist im Modus enforce blockiert", aliasName)
	}
	if strings.HasPrefix(trimmedLeft, "!") {
		return nil, fmt.Sprintf("Git-Shell-Alias alias.%s ist im Modus enforce blockiert", aliasName)
	}

	var words []shellWord
	var cur strings.Builder
	var quoted byte
	inToken := false
	anyQuoted := false
	hasWildcard := false

	flush := func() {
		if !inToken {
			return
		}
		words = append(words, shellWord{
			value:       cur.String(),
			anyQuoted:   anyQuoted,
			hasWildcard: hasWildcard,
		})
		cur.Reset()
		inToken = false
		anyQuoted = false
		hasWildcard = false
	}

	n := len(trimmedLeft)
	for i := 0; i < n; i++ {
		c := trimmedLeft[i]
		if quoted == 0 && isGitAliasSpace(c) {
			flush()
			continue
		}
		if quoted == 0 && (c == '\'' || c == '"') {
			quoted = c
			inToken = true
			anyQuoted = true
			continue
		}
		if quoted != 0 && c == quoted {
			quoted = 0
			continue
		}
		inToken = true
		if c == '\\' && quoted != '\'' {
			i++
			if i >= n {
				return nil, fmt.Sprintf("Git-Alias alias.%s konnte im Modus enforce nicht sicher aufgelöst werden", aliasName)
			}
			c = trimmedLeft[i]
		}
		if c == '*' || c == '?' || c == '[' {
			hasWildcard = true
		}
		cur.WriteByte(c)
	}
	if quoted != 0 {
		return nil, fmt.Sprintf("Git-Alias alias.%s konnte im Modus enforce nicht sicher aufgelöst werden", aliasName)
	}
	flush()
	if len(words) == 0 {
		return nil, fmt.Sprintf("leerer Git-Alias alias.%s ist im Modus enforce blockiert", aliasName)
	}
	return words, ""
}

func resolveConfiguredGitAlias(ctx context.Context, effectiveCwd string, intent *deliveryIntent) (*deliveryIntent, bool, []dirChange, string) {
	visited := maps.Clone(intent.GitAliasVisited)
	if visited == nil {
		visited = make(map[string]bool)
	}
	inlineAliases := maps.Clone(intent.GitInlineAliases)
	curSub := intent.GitSubcommand
	curArgs := intent.GitSubArgs
	curCwd := effectiveCwd
	var extraDirs []dirChange
	forbiddenOpt := intent.GitForbiddenOpt

	for depth := intent.GitAliasDepth; depth < maxGitAliasDepth; depth++ {
		if strings.TrimSpace(curSub) == "" {
			return nil, false, nil, "leeres git-Subkommando ist im Modus enforce blockiert"
		}
		sub := curSub
		if isBlockedGitDeliverySubcommand(sub) {
			return nil, false, nil, fmt.Sprintf("git %s ist im Modus enforce blockiert", sub)
		}
		subKey := strings.ToLower(sub)
		if visited[subKey] {
			return nil, false, nil, fmt.Sprintf("zyklischer Git-Alias alias.%s ist im Modus enforce blockiert", sub)
		}
		visited[subKey] = true

		if binPath, ok := findGitSubcommandBinary(ctx, curCwd, sub); ok {
			return nil, false, nil, fmt.Sprintf("externes Git-Subkommando %q (%s) ist im Modus enforce blockiert", "git "+sub, binPath)
		}
		if isGitBuiltinSubcommand(ctx, curCwd, sub) {
			return nil, false, nil, fmt.Sprintf("unbekanntes Git-Subkommando %q (nicht freigegebenes Builtin) ist im Modus enforce blockiert", sub)
		}
		aliasVal, found := inlineAliases[subKey]
		if !found {
			if !isValidGitAliasConfigKey(sub) {
				return nil, false, nil, fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub)
			}
			var err error
			aliasVal, found, err = queryGitConfigValue(ctx, curCwd, "--get", "alias."+sub)
			if err != nil {
				return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s konnte nicht geprüft werden: %v", sub, err)
			}
			if !found {
				return nil, false, nil, fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub)
			}
		}

		aliasWords, parseReason := parseGitAliasWords(sub, aliasVal)
		if parseReason != "" {
			return nil, false, nil, parseReason
		}

		expandedArgs := make([]shellWord, 0, len(aliasWords)+len(curArgs))
		expandedArgs = append(expandedArgs, aliasWords...)
		expandedArgs = append(expandedArgs, curArgs...)

		res := analyzeGitCommandWithAliases(intent.GitAssigns, nil, expandedArgs, false, inlineAliases, visited, depth+1)
		if res.reason != "" {
			return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s blockiert: %s", sub, res.reason)
		}
		if res.forbiddenOptReason != "" && forbiddenOpt == "" {
			forbiddenOpt = res.forbiddenOptReason
		}
		for _, dc := range res.dirChanges {
			nextDir, dirErr := resolvePhysicalDirStep(curCwd, dc.Path)
			if dirErr != nil {
				return nil, false, nil, fmt.Sprintf("git %s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", intent.GitSubcommand, dc.Path)
			}
			curCwd = nextDir
			extraDirs = append(extraDirs, dc)
		}

		if res.pendingAlias {
			curSub = res.gitSubcommand
			curArgs = res.gitSubArgs
			if len(res.inlineAliases) > 0 {
				inlineAliases = maps.Clone(res.inlineAliases)
			}
			if len(res.aliasVisited) > 0 {
				visited = maps.Clone(res.aliasVisited)
			}
			if res.aliasDepth > depth+1 {
				depth = res.aliasDepth - 1
			}
			continue
		}
		if !res.isDelivery {
			return nil, false, nil, ""
		}
		if forbiddenOpt != "" {
			return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s blockiert: %s", intent.GitSubcommand, forbiddenOpt)
		}
		if envErr := hasForbiddenGitEnv(intent.GitAssigns); envErr != "" {
			return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s blockiert: %s", intent.GitSubcommand, envErr)
		}

		resolved := &deliveryIntent{
			CommandLabel:        fmt.Sprintf("git %s (Alias -> git push)", intent.GitSubcommand),
			DirChanges:          intent.DirChanges,
			TargetRef:           res.targetRef,
			IsGitPush:           true,
			ImplicitPushRefspec: res.implicitPushRefspec,
			PushRemote:          res.pushRemote,
			PushSafeRecurse:     res.pushSafeRecurse,
			PushNoFollowTags:    res.pushNoFollowTags,
			PushNoVerify:        res.pushNoVerify,
		}
		return resolved, true, extraDirs, ""
	}
	return nil, false, nil, fmt.Sprintf("Git-Alias alias.%s überschreitet die maximale Rekursionstiefe im Modus enforce", intent.GitSubcommand)
}

func resolveEffectiveGitPushRemote(ctx context.Context, repoRoot, explicitRemote string) (string, string, string) {
	curBranch := ""
	if curRaw, branchErr := runGit(ctx, repoRoot, "symbolic-ref", "--short", "-q", "HEAD"); branchErr == nil {
		curBranch = strings.TrimSpace(string(curRaw))
	}

	remote := strings.TrimSpace(explicitRemote)
	if remote == "" {
		if curBranch != "" {
			if val, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "branch."+curBranch+".pushRemote"); err != nil {
				return "", curBranch, fmt.Sprintf("branch.%s.pushRemote konnte nicht geprüft werden: %v", curBranch, err)
			} else if found && strings.TrimSpace(val) != "" {
				remote = strings.TrimSpace(val)
			}
		}
		if remote == "" {
			if val, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "remote.pushDefault"); err != nil {
				return "", curBranch, fmt.Sprintf("remote.pushDefault konnte nicht geprüft werden: %v", err)
			} else if found && strings.TrimSpace(val) != "" {
				remote = strings.TrimSpace(val)
			}
		}
		if remote == "" && curBranch != "" {
			if val, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "branch."+curBranch+".remote"); err != nil {
				return "", curBranch, fmt.Sprintf("branch.%s.remote konnte nicht geprüft werden: %v", curBranch, err)
			} else if found && strings.TrimSpace(val) != "" {
				remote = strings.TrimSpace(val)
			}
		}
		if remote == "" {
			remote = "origin"
		}
	}
	return remote, curBranch, ""
}

func checkGitPushRepoConfig(ctx context.Context, repoRoot string, intent *deliveryIntent) (string, string) {
	if !intent.PushSafeRecurse {
		if subVal, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "push.recurseSubmodules"); err != nil {
			return "", fmt.Sprintf("push.recurseSubmodules konnte nicht geprüft werden: %v", err)
		} else if found {
			mode := strings.ToLower(strings.TrimSpace(subVal))
			switch mode {
			case "", "no", "false", "0", "off", "check":
			default:
				return "", fmt.Sprintf("git push mit push.recurseSubmodules=%q ist im Modus enforce wegen unverifizierter Submodul-Pushes blockiert", subVal)
			}
		}
		if subRecVal, found, err := queryGitConfigValue(ctx, repoRoot, "--bool", "--get", "submodule.recurse"); err != nil {
			return "", fmt.Sprintf("submodule.recurse konnte nicht geprüft werden: %v", err)
		} else if found && strings.EqualFold(strings.TrimSpace(subRecVal), "true") {
			return "", "git push mit submodule.recurse=true ist im Modus enforce wegen unverifizierter Submodul-Pushes blockiert"
		}
	}

	if !intent.PushNoFollowTags {
		if ftVal, found, err := queryGitConfigValue(ctx, repoRoot, "--bool", "--get", "push.followTags"); err != nil {
			return "", fmt.Sprintf("push.followTags konnte nicht geprüft werden: %v", err)
		} else if found && strings.EqualFold(strings.TrimSpace(ftVal), "true") {
			return "", "git push mit push.followTags=true ist im Modus enforce wegen zusätzlicher Tag-Refs blockiert"
		}
	}

	scopedEntries, scopedErr := queryGitConfigScopedEntries(ctx, repoRoot)
	if scopedErr != nil {
		return "", fmt.Sprintf("repo-lokale/Worktree-Git-Konfiguration konnte nicht geprüft werden: %v", scopedErr)
	}
	for _, entry := range scopedEntries {
		switch entry.Scope {
		case "system", "global":
			continue
		default:
			if isCommandExecutingGitConfigKey(entry.Key) {
				return "", fmt.Sprintf("repo-lokale kommando-ausführende Git-Konfiguration %q (Scope %s) ist bei git push im Modus enforce blockiert", entry.Key, entry.Scope)
			}
		}
	}

	remote, _, remoteErr := resolveEffectiveGitPushRemote(ctx, repoRoot, intent.PushRemote)
	if remoteErr != "" {
		return "", remoteErr
	}
	if remote != "" && !looksLikeRemoteURL(remote) && !strings.ContainsAny(remote, `/\`) {
		if rpVal, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "remote."+remote+".receivepack"); err != nil {
			return "", fmt.Sprintf("remote.%s.receivepack konnte nicht geprüft werden: %v", remote, err)
		} else if found && strings.TrimSpace(rpVal) != "" {
			return "", fmt.Sprintf("remote.%s.receivepack ist bei git push im Modus enforce blockiert", remote)
		}
	}

	if !intent.PushNoVerify {
		hookPathRaw, hookErr := runGit(ctx, repoRoot, "rev-parse", "--git-path", "hooks/pre-push")
		if hookErr != nil {
			return "", fmt.Sprintf("Git-Hook-Pfad hooks/pre-push konnte nicht geprüft werden: %v", hookErr)
		}
		hookPath := strings.TrimSpace(string(hookPathRaw))
		if hookPath != "" {
			if !filepath.IsAbs(hookPath) {
				hookPath = filepath.Join(repoRoot, hookPath)
			}
			if info, statErr := os.Stat(hookPath); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return "", fmt.Sprintf("ausführbarer Git-Hook %q ist bei git push im Modus enforce ohne --no-verify blockiert", hookPath)
			}
		}
	}

	return remote, ""
}

func resolveGhReleaseTargetRef(ctx context.Context, repoRoot, releaseTag, explicitTarget string) (string, string) {
	tag := strings.TrimSpace(releaseTag)
	target := strings.TrimSpace(explicitTarget)
	if tag == "" {
		if target != "" {
			return target, ""
		}
		return "HEAD", ""
	}

	tagRef := "refs/tags/" + tag
	localTagSHA := ""
	if _, err := runGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", tagRef); err == nil {
		commitRaw, commitErr := runGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", tagRef+"^{commit}")
		if commitErr != nil || strings.TrimSpace(string(commitRaw)) == "" {
			return "", fmt.Sprintf("lokaler Tag %q verweist auf keinen gültigen Commit", tag)
		}
		localTagSHA = strings.TrimSpace(string(commitRaw))
	}

	if target == "" {
		if localTagSHA != "" {
			return tagRef, ""
		}
		return "HEAD", ""
	}

	if localTagSHA != "" {
		targetRaw, targetErr := runGit(ctx, repoRoot, "rev-parse", "--verify", "--quiet", target+"^{commit}")
		if targetErr != nil || strings.TrimSpace(string(targetRaw)) == "" {
			return "", fmt.Sprintf("Ziel-Ref --target=%q ist nicht auflösbar", target)
		}
		if strings.TrimSpace(string(targetRaw)) != localTagSHA {
			return "", fmt.Sprintf("lokaler Tag %q existiert bereits und weicht von --target=%q ab", tag, target)
		}
	}
	return target, ""
}

func resolveImplicitGitPushTargetRef(ctx context.Context, repoRoot, explicitRemote string) (string, string) {
	if pushDef, found, err := queryGitConfigValue(ctx, repoRoot, "--get", "push.default"); err != nil {
		return "", fmt.Sprintf("push.default konnte nicht geprüft werden: %v", err)
	} else if found {
		mode := strings.ToLower(strings.TrimSpace(pushDef))
		switch mode {
		case "", "simple", "current", "upstream", "tracking", "nothing":
		case "matching":
			return "", "git push ohne explizite Refspec ist bei push.default=matching im Modus enforce blockiert"
		default:
			return "", fmt.Sprintf("git push ohne explizite Refspec ist bei unbekanntem push.default=%q im Modus enforce blockiert", pushDef)
		}
	}

	remote, curBranch, remoteErr := resolveEffectiveGitPushRemote(ctx, repoRoot, explicitRemote)
	if remoteErr != "" {
		return "", remoteErr
	}

	if remote != "" && !looksLikeRemoteURL(remote) && !strings.ContainsAny(remote, `/\`) {
		if mirrorVal, found, err := queryGitConfigValue(ctx, repoRoot, "--bool", "--get", "remote."+remote+".mirror"); err != nil {
			return "", fmt.Sprintf("remote.%s.mirror konnte nicht geprüft werden: %v", remote, err)
		} else if found && strings.EqualFold(strings.TrimSpace(mirrorVal), "true") {
			return "", fmt.Sprintf("git push mit remote.%s.mirror=true ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert", remote)
		}

		specs, found, err := queryGitConfigValues(ctx, repoRoot, "--get-all", "remote."+remote+".push")
		if err != nil {
			return "", fmt.Sprintf("remote.%s.push konnte nicht geprüft werden: %v", remote, err)
		}
		if found && len(specs) > 0 {
			if len(specs) > 1 {
				return "", fmt.Sprintf("mehrere konfigurierte Push-Refspecs in remote.%s.push sind im Modus enforce nicht eindeutig", remote)
			}
			rawSpec := strings.TrimSpace(specs[0])
			parsedRef, specErr := parseGitPushRefspec(shellWord{
				value:       rawSpec,
				hasWildcard: strings.ContainsAny(rawSpec, "*?["),
			})
			if specErr != "" {
				return "", fmt.Sprintf("konfigurierte Push-Refspec remote.%s.push=%q blockiert: %s", remote, rawSpec, specErr)
			}
			return parsedRef, ""
		}
	}

	if curBranch == "" {
		return "", "git push ohne explizite Refspec auf detached HEAD ist im Modus enforce nicht eindeutig"
	}
	return "HEAD", ""
}

func analyzeTerminalCommand(script string) (*deliveryIntent, string) {
	return analyzeShellScript(script, false)
}

func analyzeShellScript(script string, insideNested bool) (*deliveryIntent, string) {
	stmts, err := parseShellStatements(script)
	if err != nil {
		return nil, fmt.Sprintf("Shell-Befehl konnte im Modus enforce nicht sicher analysiert werden: %v", err)
	}
	if len(stmts) == 0 {
		return nil, ""
	}

	// Alle Kommando-Substitutionen ($(...) / Backticks), bedingten Ausdrücke ([[ ... ]])
	// sowie arithmetischen Ausdrücke (((...)), for ((...)), $((...)), $[...], Subskripte/Offsets)
	// prüfen, auch innerhalb von Nicht-Delivery-Befehlen wie echo "$(git push)" oder echo "${a[HOME=0]}".
	for _, st := range stmts {
		if st.sepAfter == "&" {
			return nil, "Shell-Hintergrundjobs (&) sind im Modus enforce wegen möglicher TOCTOU-Manipulation blockiert (bitte background=true verwenden)"
		}
		for _, reason := range st.blockReasons {
			if reason != "" {
				return nil, reason
			}
		}
		for _, sub := range st.cmdSubs {
			if subIntent, reason := analyzeShellScript(sub, true); reason != "" {
				return nil, reason
			} else if subIntent != nil {
				return nil, fmt.Sprintf("dynamische Delivery-Konstruktion in Kommando-Substitution (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
			}
		}
		for _, ae := range st.arithExprs {
			if reason := checkArithExpr(ae.expr, ae.label); reason != "" {
				return nil, reason
			}
		}
		for _, cond := range st.condExprs {
			if reason := checkDoubleBracketCond(cond); reason != "" {
				return nil, reason
			}
		}
		for _, w := range st.words {
			for _, reason := range w.blockReasons {
				if reason != "" {
					return nil, reason
				}
			}
			for _, sub := range w.cmdSubs {
				if subIntent, reason := analyzeShellScript(sub, true); reason != "" {
					return nil, reason
				} else if subIntent != nil {
					return nil, fmt.Sprintf("dynamische Delivery-Konstruktion in Kommando-Substitution (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
				}
			}
			for _, ae := range w.arithExprs {
				if reason := checkArithExpr(ae.expr, ae.label); reason != "" {
					return nil, reason
				}
			}
		}
	}

	type analyzedStmt struct {
		stmt                shellStmt
		isEmpty             bool
		isQueryOnly         bool
		isCD                bool
		cdDir               string
		cdPhysical          bool
		cdErr               string
		changesDirUnknown   bool
		isDelivery          bool
		isGitPush           bool
		isGhDelivery        bool
		implicitPushRefspec bool
		pushRemote          string
		ghReleaseTag        string
		pushSafeRecurse     bool
		pushNoFollowTags    bool
		pushNoVerify        bool
		pendingGitAlias     bool
		gitSubcommand       string
		gitSubArgs          []shellWord
		gitAssigns          []envAssign
		gitForbiddenOpt     string
		gitInlineAliases    map[string]string
		gitAliasVisited     map[string]bool
		gitAliasDepth       int
		deliveryLabel       string
		targetRef           string
		dirChanges          []dirChange
	}

	analyzed := make([]analyzedStmt, 0, len(stmts))
	deliveryCount := 0
	deliveryIdx := -1
	var pendingAliasIdxs []int
	var compoundScopes []compoundScope
	pendingSubshellRead := false
	sawCoproc := false

	for idx, st := range stmts {
		if pendingSubshellRead {
			if len(st.words) == 0 && st.hasFileInputRedir {
				return nil, "Datei- oder FD-Eingabeumleitung an Block/Schleife mit read/mapfile ist im Modus enforce blockiert"
			}
			pendingSubshellRead = false
		}
		var scopeErr string
		compoundScopes, scopeErr = applyCompoundScopePrefixes(compoundScopes, st)
		if scopeErr != "" {
			return nil, scopeErr
		}
		finalizeStmtScopes := func() {
			compoundScopes, pendingSubshellRead = updateCompoundScopesAfterStmt(compoundScopes, st)
		}

		// Führende Shell-Schlüsselwörter (for, select, coproc, if, ...) und
		// Kommando-Präfixe (time, env, command, ...) bis zum Fixpunkt entpacken,
		// damit z. B. "time for HOME in ..." oder "time coproc HOME ..." geprüft wird.
		var assigns []envAssign
		var envDirs []dirChange
		words := st.words
		queryOnly := false
		sawExec := false
		for len(words) > 0 {
			prevLen := len(words)
			var kwCompound bool
			var kwCoproc bool
			var kwErr string
			words, kwCompound, kwCoproc, kwErr = stripLeadingShellKeywords(words, st.sepAfter, len(st.arithExprs) > 0)
			if kwErr != "" {
				return nil, kwErr
			}
			if kwCompound {
				st.hasCompound = true
			}
			if kwCoproc {
				sawCoproc = true
			}
			if len(words) == 0 {
				break
			}
			stepAssigns, nextWords, stepDirs, stepQuery, stepSawExec, unwrapErr := unwrapCommandPrefix(words)
			if unwrapErr != "" {
				return nil, unwrapErr
			}
			assigns = append(assigns, stepAssigns...)
			envDirs = append(envDirs, stepDirs...)
			if stepSawExec {
				sawExec = true
			}
			if stepQuery {
				queryOnly = true
				words = nil
				break
			}
			words = nextWords
			if len(words) >= prevLen {
				break
			}
		}
		if queryOnly {
			if reason := checkBareEnvAssignments(assigns); reason != "" {
				return nil, reason
			}
			if sawExec && st.hasInputRedir {
				return nil, "Eingabeumleitung über exec ist im Modus enforce blockiert"
			}
			analyzed = append(analyzed, analyzedStmt{stmt: st, isQueryOnly: true})
			finalizeStmtScopes()
			continue
		}
		unwrapped := words
		if len(unwrapped) == 0 {
			if reason := checkBareEnvAssignments(assigns); reason != "" {
				return nil, reason
			}
			if sawExec && st.hasInputRedir {
				return nil, "Eingabeumleitung über exec ist im Modus enforce blockiert"
			}
			isEmptyStmt := !stmtHasSubstitutions(st) && len(st.arithExprs) == 0 && len(st.condExprs) == 0 && len(st.blockReasons) == 0 && !st.hasCompound && !st.hasSubshell
			analyzed = append(analyzed, analyzedStmt{stmt: st, isEmpty: isEmptyStmt})
			finalizeStmtScopes()
			continue
		}

		if st.sepAfter == "(" && len(unwrapped) == 1 && !unwrapped[0].isEnvAssign &&
			idx+1 < len(stmts) && len(stmts[idx+1].words) == 0 && stmts[idx+1].sepAfter == ")" {
			return nil, fmt.Sprintf("Definieren der Shell-Funktion %q ist im Modus enforce blockiert", unwrapped[0].value)
		}

		cmdWord := unwrapped[0]
		if cmdWord.isDynamic() {
			return nil, "dynamische Kommando-Ausführung über Variable oder Substitution ist im Modus enforce blockiert"
		}

		cmdBase := filepath.Base(cmdWord.value)
		if st.pipeFromPrev && isShellExecutorName(cmdBase) {
			return nil, fmt.Sprintf("Pipe in Shell-Interpreter (%s) ist im Modus enforce blockiert", cmdBase)
		}

		switch cmdBase {
		case "eval":
			if reason := checkEvalInvocation(assigns, unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "bash", "sh", "dash", "zsh", "ksh", "ash":
			if reason := checkSubShellInvocation(cmdBase, assigns, unwrapped[1:], st); reason != "" {
				return nil, reason
			}
		case "xargs":
			if reason := checkXargsInvocation(assigns, unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "function":
			return nil, "Definieren von Shell-Funktionen (function) ist im Modus enforce blockiert"
		case "alias":
			if reason := checkAliasInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "enable":
			if reason := checkEnableInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "hash":
			if reason := checkHashInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "trap":
			if reason := checkTrapInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "export":
			if reason := checkExportInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "declare", "typeset", "readonly", "local":
			if reason := checkDeclareInvocation(cmdBase, unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "unset":
			if reason := checkUnsetInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "read":
			if len(compoundScopes) > 0 {
				compoundScopes[len(compoundScopes)-1].hasReadOrMapfile = true
			}
			if reason := checkReadInvocation(unwrapped[1:], st); reason != "" {
				return nil, reason
			}
		case "printf":
			if reason := checkPrintfInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "mapfile", "readarray":
			if len(compoundScopes) > 0 {
				compoundScopes[len(compoundScopes)-1].hasReadOrMapfile = true
			}
			if reason := checkMapfileInvocation(cmdBase, unwrapped[1:], st); reason != "" {
				return nil, reason
			}
		case "getopts":
			if reason := checkGetoptsInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "let":
			if reason := checkLetInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "wait":
			if reason := checkWaitInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "set":
			if reason := checkSetInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "test", "[":
			if reason := checkTestInvocation(cmdBase, unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "source", ".":
			return nil, fmt.Sprintf("Einbinden externer Shell-Skripte (%s) ist im Modus enforce blockiert", cmdBase)
		case "cd":
			if len(assigns) == 0 && len(envDirs) == 0 {
				cdDir, cdPhysical, cdErr := parseLiteralCdDir(unwrapped[1:])
				if cdErr == "" {
					analyzed = append(analyzed, analyzedStmt{
						stmt:       st,
						isCD:       true,
						cdDir:      cdDir,
						cdPhysical: cdPhysical,
					})
					finalizeStmtScopes()
					continue
				}
				analyzed = append(analyzed, analyzedStmt{
					stmt:  st,
					cdErr: cdErr,
				})
				finalizeStmtScopes()
				continue
			}
			if reason := checkBareEnvAssignments(assigns); reason != "" {
				return nil, reason
			}
			analyzed = append(analyzed, analyzedStmt{stmt: st, changesDirUnknown: true})
			finalizeStmtScopes()
			continue
		case "pushd", "popd":
			if reason := checkBareEnvAssignments(assigns); reason != "" {
				return nil, reason
			}
			analyzed = append(analyzed, analyzedStmt{stmt: st, changesDirUnknown: true})
			finalizeStmtScopes()
			continue
		default:
			if reason := checkExtendedExecutorInvocation(cmdBase, assigns, unwrapped[1:], st, 0); reason != "" {
				return nil, reason
			}
		}

		if dashedSub, isDashedGit := gitDashSubcommand(cmdBase); isDashedGit || cmdBase == "git" {
			gitArgs := unwrapped[1:]
			if isDashedGit {
				gitArgs = prependShellWord(dashedSub, gitArgs)
			}
			gitRes := analyzeGitCommand(assigns, envDirs, gitArgs, isDashedGit)
			if gitRes.reason != "" {
				return nil, gitRes.reason
			}
			if isDashedGit && strings.ContainsAny(cmdWord.value, "/\\") && !isTrustedGitExecPathBinary(context.Background(), cmdWord.value) {
				return nil, fmt.Sprintf("Dashed-Git-Aufruf %q außerhalb von git --exec-path ist im Modus enforce blockiert", cmdWord.value)
			}
			if gitRes.isDelivery {
				if reason := checkBareEnvAssignments(assigns); reason != "" {
					return nil, reason
				}
				deliveryCount++
				deliveryIdx = len(analyzed)
				label := "git push"
				if isDashedGit {
					label = "git-push"
				}
				analyzed = append(analyzed, analyzedStmt{
					stmt:                st,
					isDelivery:          true,
					isGitPush:           true,
					implicitPushRefspec: gitRes.implicitPushRefspec,
					pushRemote:          gitRes.pushRemote,
					pushSafeRecurse:     gitRes.pushSafeRecurse,
					pushNoFollowTags:    gitRes.pushNoFollowTags,
					pushNoVerify:        gitRes.pushNoVerify,
					deliveryLabel:       label,
					targetRef:           gitRes.targetRef,
					dirChanges:          gitRes.dirChanges,
				})
				finalizeStmtScopes()
				continue
			}
			if gitRes.pendingAlias {
				if stmtHasSubstitutions(st) || st.sepAfter == "(" {
					return nil, fmt.Sprintf("Kommando- oder Prozess-Substitution bei Git-Alias %q ist im Modus enforce blockiert", "git "+gitRes.gitSubcommand)
				}
				if reason := checkBareEnvAssignments(assigns); reason != "" {
					return nil, reason
				}
				pendingAliasIdxs = append(pendingAliasIdxs, len(analyzed))
				analyzed = append(analyzed, analyzedStmt{
					stmt:             st,
					pendingGitAlias:  true,
					gitSubcommand:    gitRes.gitSubcommand,
					gitSubArgs:       gitRes.gitSubArgs,
					gitAssigns:       assigns,
					gitForbiddenOpt:  gitRes.forbiddenOptReason,
					gitInlineAliases: gitRes.inlineAliases,
					gitAliasVisited:  gitRes.aliasVisited,
					gitAliasDepth:    gitRes.aliasDepth,
					deliveryLabel:    "git " + gitRes.gitSubcommand,
					dirChanges:       gitRes.dirChanges,
				})
				finalizeStmtScopes()
				continue
			}
		} else if cmdBase == "gh" {
			isDeliv, label, ref, releaseTag, reason := analyzeGhCommand(assigns, envDirs, unwrapped[1:])
			if reason != "" {
				return nil, reason
			}
			if isDeliv {
				if reason := checkBareEnvAssignments(assigns); reason != "" {
					return nil, reason
				}
				deliveryCount++
				deliveryIdx = len(analyzed)
				analyzed = append(analyzed, analyzedStmt{
					stmt:          st,
					isDelivery:    true,
					isGhDelivery:  true,
					ghReleaseTag:  releaseTag,
					deliveryLabel: label,
					targetRef:     ref,
					dirChanges:    envDirs,
				})
				finalizeStmtScopes()
				continue
			}
		}

		if reason := checkBareEnvAssignments(assigns); reason != "" {
			return nil, reason
		}

		analyzed = append(analyzed, analyzedStmt{stmt: st})
		finalizeStmtScopes()
	}

	validateDeliveryChain := func(targetIdx int) ([]dirChange, string) {
		deliv := analyzed[targetIdx]
		if deliv.stmt.hasSubshell || deliv.stmt.hasCompound || deliv.stmt.pipeFromPrev {
			return nil, fmt.Sprintf("Delivery-Kommando %q in Subshell, Block oder Pipeline ist im Modus enforce blockiert", deliv.deliveryLabel)
		}
		for i := targetIdx + 1; i < len(analyzed); i++ {
			if !analyzed[i].isEmpty {
				return nil, fmt.Sprintf("nachgelagerter Befehl nach Delivery-Kommando %q ist im Modus enforce blockiert", deliv.deliveryLabel)
			}
		}
		switch deliv.stmt.sepAfter {
		case "", ";", "\n":
		default:
			return nil, fmt.Sprintf("verkettetes Delivery-Kommando %q (%s) ist im Modus enforce blockiert", deliv.deliveryLabel, deliv.stmt.sepAfter)
		}

		var dirs []dirChange
		for i := 0; i < targetIdx; i++ {
			prev := analyzed[i]
			if prev.isEmpty {
				continue
			}
			if prev.stmt.hasSubshell || prev.stmt.hasCompound || prev.stmt.pipeFromPrev {
				return nil, fmt.Sprintf("vorgelagertes Konstrukt vor %q ist im Modus enforce blockiert", deliv.deliveryLabel)
			}
			if !prev.isCD {
				if prev.cdErr != "" {
					return nil, fmt.Sprintf("cd vor Delivery-Kommando %q abgelehnt: %s", deliv.deliveryLabel, prev.cdErr)
				}
				return nil, fmt.Sprintf("vorgelagerter Befehl vor Delivery-Kommando %q ist im Modus enforce blockiert", deliv.deliveryLabel)
			}
			if prev.stmt.sepAfter != "&&" {
				return nil, fmt.Sprintf("ungültige Verkettung (%s) nach cd vor %q (nur && erlaubt)", prev.stmt.sepAfter, deliv.deliveryLabel)
			}
			dirs = append(dirs, dirChange{Path: prev.cdDir, IsCd: true, Physical: prev.cdPhysical})
		}
		dirs = append(dirs, deliv.dirChanges...)
		return dirs, ""
	}

	const coprocBlockReason = "asynchrone Shell-Coprozesse (coproc) sind im Modus enforce wegen möglicher TOCTOU-Manipulation blockiert (bitte background=true verwenden)"

	if insideNested {
		if deliveryCount > 0 {
			deliv := analyzed[deliveryIdx]
			return &deliveryIntent{
				CommandLabel:        deliv.deliveryLabel,
				DirChanges:          deliv.dirChanges,
				TargetRef:           deliv.targetRef,
				IsGitPush:           deliv.isGitPush,
				IsGhDelivery:        deliv.isGhDelivery,
				ImplicitPushRefspec: deliv.implicitPushRefspec,
				PushRemote:          deliv.pushRemote,
				GhReleaseTag:        deliv.ghReleaseTag,
				PushSafeRecurse:     deliv.pushSafeRecurse,
				PushNoFollowTags:    deliv.pushNoFollowTags,
				PushNoVerify:        deliv.pushNoVerify,
			}, ""
		}
		if len(pendingAliasIdxs) > 0 {
			deliv := analyzed[pendingAliasIdxs[0]]
			return &deliveryIntent{
				CommandLabel:     deliv.deliveryLabel,
				DirChanges:       deliv.dirChanges,
				PendingGitAlias:  true,
				GitSubcommand:    deliv.gitSubcommand,
				GitSubArgs:       deliv.gitSubArgs,
				GitAssigns:       deliv.gitAssigns,
				GitForbiddenOpt:  deliv.gitForbiddenOpt,
				GitInlineAliases: deliv.gitInlineAliases,
				GitAliasVisited:  deliv.gitAliasVisited,
				GitAliasDepth:    deliv.gitAliasDepth,
			}, ""
		}
		if sawCoproc {
			return nil, coprocBlockReason
		}
		return nil, ""
	}

	if deliveryCount > 1 {
		return nil, "mehrere verkettete Delivery-Kommandos sind im Modus enforce blockiert"
	}
	if deliveryCount == 1 {
		deliv := analyzed[deliveryIdx]
		dirChanges, chainErr := validateDeliveryChain(deliveryIdx)
		if chainErr != "" {
			return nil, chainErr
		}
		if sawCoproc {
			return nil, coprocBlockReason
		}
		return &deliveryIntent{
			CommandLabel:        deliv.deliveryLabel,
			DirChanges:          dirChanges,
			TargetRef:           deliv.targetRef,
			IsGitPush:           deliv.isGitPush,
			IsGhDelivery:        deliv.isGhDelivery,
			ImplicitPushRefspec: deliv.implicitPushRefspec,
			PushRemote:          deliv.pushRemote,
			GhReleaseTag:        deliv.ghReleaseTag,
			PushSafeRecurse:     deliv.pushSafeRecurse,
			PushNoFollowTags:    deliv.pushNoFollowTags,
			PushNoVerify:        deliv.pushNoVerify,
		}, ""
	}
	if sawCoproc {
		return nil, coprocBlockReason
	}
	if deliveryCount == 0 && len(pendingAliasIdxs) == 0 {
		return nil, ""
	}

	// Keine direkten Delivery-Kommandos, aber ein oder mehrere unbekannte Git-Subkommandos
	// (mögliche Aliase): erst nach Alias-Auflösung gegen git config entscheiden, sodass
	// harmlose Aliase mit nachgelagerten Befehlen (z. B. "git co && git status") erlaubt
	// bleiben, während vorgelagerte Nicht-cd-Befehle (TOCTOU-Schutz gegen Alias-/Verzeichnis-
	// änderungen), Delivery-Aliase und unbekannte Subkommandos fail-closed blockiert werden.
	pendingRefs := make([]pendingGitAliasRef, 0, len(pendingAliasIdxs))
	for _, pIdx := range pendingAliasIdxs {
		stItem := analyzed[pIdx]
		_, chainErr := validateDeliveryChain(pIdx)
		var aliasDirs []dirChange
		dirErr := ""
		preCmdErr := ""
		for k := 0; k < pIdx; k++ {
			prev := analyzed[k]
			if prev.isEmpty {
				continue
			}
			if len(prev.stmt.words) == 0 && len(prev.stmt.arithExprs) == 0 && len(prev.stmt.condExprs) == 0 &&
				len(prev.stmt.cmdSubs) == 0 && len(prev.stmt.blockReasons) == 0 && prev.stmt.sepAfter == "(" {
				continue
			}
			if prev.isCD {
				if prev.stmt.hasSubshell || prev.stmt.hasCompound || prev.stmt.pipeFromPrev ||
					prev.stmt.sepAfter != "&&" {
					dirErr = fmt.Sprintf("nicht eindeutiger Verzeichniswechsel vor %q ist im Modus enforce blockiert", stItem.deliveryLabel)
					break
				}
				aliasDirs = append(aliasDirs, dirChange{Path: prev.cdDir, IsCd: true, Physical: prev.cdPhysical})
				continue
			}
			if prev.cdErr != "" {
				dirErr = fmt.Sprintf("cd vor %q abgelehnt: %s", stItem.deliveryLabel, prev.cdErr)
				break
			}
			if prev.changesDirUnknown {
				dirErr = fmt.Sprintf("nicht eindeutiger Verzeichniswechsel vor %q ist im Modus enforce blockiert", stItem.deliveryLabel)
				break
			}
			preCmdErr = fmt.Sprintf("vorgelagerter Befehl vor Git-Alias %q ist im Modus enforce wegen möglicher Alias-/Verzeichnisänderung blockiert", stItem.deliveryLabel)
			break
		}
		aliasDirs = append(aliasDirs, stItem.dirChanges...)
		pendingRefs = append(pendingRefs, pendingGitAliasRef{
			StmtIdx:       pIdx,
			Subcommand:    stItem.gitSubcommand,
			Args:          stItem.gitSubArgs,
			Assigns:       stItem.gitAssigns,
			ForbiddenOpt:  stItem.gitForbiddenOpt,
			InlineAliases: stItem.gitInlineAliases,
			AliasVisited:  stItem.gitAliasVisited,
			AliasDepth:    stItem.gitAliasDepth,
			DirChanges:    aliasDirs,
			DirErr:        dirErr,
			PreCmdErr:     preCmdErr,
			ChainErr:      chainErr,
		})
	}
	return &deliveryIntent{
		CommandLabel:   analyzed[pendingAliasIdxs[0]].deliveryLabel,
		PendingAliases: pendingRefs,
	}, ""
}

type compoundScope struct {
	kind             string
	hasReadOrMapfile bool
}

func applyCompoundScopePrefixes(scopes []compoundScope, st shellStmt) ([]compoundScope, string) {
	for i := 0; i < len(st.words); {
		w := st.words[i]
		if w.anyQuoted || w.isDynamic() {
			break
		}
		switch w.value {
		case "if":
			scopes = append(scopes, compoundScope{kind: "if"})
			i++
		case "while", "until", "for", "select":
			scopes = append(scopes, compoundScope{kind: "loop"})
			i++
		case "case":
			scopes = append(scopes, compoundScope{kind: "case"})
			i++
		case "{":
			scopes = append(scopes, compoundScope{kind: "{"})
			i++
		case "}":
			var errMsg string
			scopes, errMsg = closeCompoundScope(scopes, "{", st.hasFileInputRedir)
			if errMsg != "" {
				return nil, errMsg
			}
			i++
		case "fi":
			var errMsg string
			scopes, errMsg = closeCompoundScope(scopes, "if", st.hasFileInputRedir)
			if errMsg != "" {
				return nil, errMsg
			}
			i++
		case "done":
			var errMsg string
			scopes, errMsg = closeCompoundScope(scopes, "loop", st.hasFileInputRedir)
			if errMsg != "" {
				return nil, errMsg
			}
			i++
		case "esac":
			var errMsg string
			scopes, errMsg = closeCompoundScope(scopes, "case", st.hasFileInputRedir)
			if errMsg != "" {
				return nil, errMsg
			}
			i++
		case "then", "elif", "else", "do", "!":
			i++
		case "time":
			i++
			for i < len(st.words) && !st.words[i].anyQuoted && !st.words[i].isDynamic() && strings.HasPrefix(st.words[i].value, "-") {
				i++
			}
		case "coproc":
			i++
			if i < len(st.words) && !st.words[i].anyQuoted && !st.words[i].isDynamic() && !isCoprocCompoundStart(st.words[i]) {
				if (i+1 < len(st.words) && isCoprocCompoundStart(st.words[i+1])) ||
					(i+1 == len(st.words) && (st.sepAfter == "(" || len(st.arithExprs) > 0)) {
					i++
				}
			}
		default:
			i = len(st.words)
		}
	}
	return scopes, ""
}

func closeCompoundScope(scopes []compoundScope, kind string, hasFileInputRedir bool) ([]compoundScope, string) {
	for idx := len(scopes) - 1; idx >= 0; idx-- {
		if scopes[idx].kind != kind {
			continue
		}
		hasRead := false
		for j := idx; j < len(scopes); j++ {
			if scopes[j].hasReadOrMapfile {
				hasRead = true
				break
			}
		}
		scopes = scopes[:idx]
		if hasRead {
			if hasFileInputRedir {
				return nil, "Datei- oder FD-Eingabeumleitung an Block/Schleife mit read/mapfile ist im Modus enforce blockiert"
			}
			if len(scopes) > 0 {
				scopes[len(scopes)-1].hasReadOrMapfile = true
			}
		}
		return scopes, ""
	}
	return scopes, ""
}

func updateCompoundScopesAfterStmt(scopes []compoundScope, st shellStmt) ([]compoundScope, bool) {
	if st.sepAfter == "(" {
		return append(scopes, compoundScope{kind: "("}), false
	}
	if st.sepAfter == ")" && len(scopes) > 0 && scopes[len(scopes)-1].kind == "(" {
		closed := scopes[len(scopes)-1]
		scopes = scopes[:len(scopes)-1]
		if closed.hasReadOrMapfile && len(scopes) > 0 {
			scopes[len(scopes)-1].hasReadOrMapfile = true
		}
		return scopes, closed.hasReadOrMapfile
	}
	return scopes, false
}

func isCoprocCompoundStart(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "{", "if", "while", "until", "for", "select", "case", "[[":
		return true
	default:
		return false
	}
}

func stripLeadingShellKeywords(words []shellWord, sepAfter string, hasArith bool) ([]shellWord, bool, bool, string) {
	sawCompound := false
	sawCoproc := false
	for len(words) > 0 && !words[0].anyQuoted && !words[0].isDynamic() {
		switch words[0].value {
		case "for", "select":
			kw := words[0].value
			if len(words) > 1 {
				loopVar := words[1]
				if loopVar.isDynamic() {
					return nil, sawCompound, sawCoproc, fmt.Sprintf("dynamische Schleifenvariable bei %s ist im Modus enforce blockiert", kw)
				}
				if name := extractShellVarName(loopVar.value); isProtectedShellEnvVar(name) {
					return nil, sawCompound, sawCoproc, fmt.Sprintf("Änderung der geschützten Variable %s über %s-Schleife ist im Modus enforce blockiert", name, kw)
				}
			}
			words = words[1:]
		case "coproc":
			sawCompound = true
			sawCoproc = true
			if len(words) > 1 {
				next := words[1]
				if next.isDynamic() {
					return nil, sawCompound, sawCoproc, "dynamischer coproc-Aufruf ist im Modus enforce blockiert"
				}
				if !isCoprocCompoundStart(next) {
					if next.isEnvAssign && isProtectedShellEnvVar(next.envName) {
						return nil, sawCompound, sawCoproc, fmt.Sprintf("Änderung der geschützten Variable %s über coproc ist im Modus enforce blockiert", next.envName)
					}
					if name := extractShellVarName(next.value); isProtectedShellEnvVar(name) {
						return nil, sawCompound, sawCoproc, fmt.Sprintf("Änderung der geschützten Variable %s über coproc ist im Modus enforce blockiert", name)
					}
					if (len(words) > 2 && isCoprocCompoundStart(words[2])) ||
						(len(words) == 2 && (sepAfter == "(" || hasArith)) {
						words = words[2:]
						continue
					}
				}
			}
			words = words[1:]
		case "if", "then", "elif", "else", "fi", "do", "done", "while", "until", "case", "esac", "!", "{", "}":
			words = words[1:]
		default:
			return words, sawCompound, sawCoproc, ""
		}
	}
	return words, sawCompound, sawCoproc, ""
}

func isShellExecutorName(name string) bool {
	switch name {
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "fish", "eval", "source", ".":
		return true
	default:
		return false
	}
}

func unwrapCommandPrefix(words []shellWord) (assigns []envAssign, rest []shellWord, dirChanges []dirChange, queryOnly bool, sawExec bool, blockErr string) {
	i := 0
	for i < len(words) {
		w := words[i]
		if w.isEnvAssign {
			assigns = append(assigns, envAssignFromWord(w))
			i++
			continue
		}
		if w.isDynamic() {
			break
		}
		base := filepath.Base(w.value)
		switch base {
		case "env":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isEnvAssign {
					assigns = append(assigns, envAssignFromWord(cur))
					i++
					continue
				}
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei env ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--ignore-environment":
					assigns = append(assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
					i++
				case val == "--null" || val == "--debug":
					i++
				case val == "--unset" || val == "--chdir" || val == "--split-string":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
					}
					next := words[i+1]
					if val == "--unset" {
						if next.isDynamic() {
							return assigns, nil, dirChanges, false, sawExec, "dynamisches env --unset ist im Modus enforce blockiert"
						}
						if name := strings.TrimSpace(next.value); name != "" {
							assigns = append(assigns, envAssign{name: name})
						}
					}
					if val == "--chdir" {
						if errMsg := validateLiteralDirWord(next, "env --chdir"); errMsg != "" {
							return assigns, nil, dirChanges, false, sawExec, errMsg
						}
						dirChanges = append(dirChanges, dirChange{Path: next.value, Physical: true})
					}
					if val == "--split-string" {
						if next.isDynamic() {
							return assigns, nil, dirChanges, false, sawExec, "dynamisches env --split-string ist im Modus enforce blockiert"
						}
						if subIntent, reason := analyzeShellScript(next.value, true); reason != "" {
							return assigns, nil, dirChanges, false, sawExec, reason
						} else if subIntent != nil {
							return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
						}
					}
					i += 2
				case strings.HasPrefix(val, "--unset="):
					if name := strings.TrimSpace(strings.TrimPrefix(val, "--unset=")); name != "" {
						assigns = append(assigns, envAssign{name: name})
					}
					i++
				case strings.HasPrefix(val, "--chdir="):
					dir := strings.TrimPrefix(val, "--chdir=")
					if errMsg := validateLiteralDirString(dir, "env --chdir"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
					i++
				case strings.HasPrefix(val, "--split-string="):
					script := strings.TrimPrefix(val, "--split-string=")
					if subIntent, reason := analyzeShellScript(script, true); reason != "" {
						return assigns, nil, dirChanges, false, sawExec, reason
					} else if subIntent != nil {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
					}
					i++
				case !strings.HasPrefix(val, "--") && len(val) > 1:
					flags := val[1:]
					for j := 0; j < len(flags); j++ {
						switch flags[j] {
						case 'i':
							assigns = append(assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
						case 'u':
							if j+1 < len(flags) {
								if name := strings.TrimSpace(flags[j+1:]); name != "" {
									assigns = append(assigns, envAssign{name: name})
								}
							} else {
								if i+1 >= len(words) {
									return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
								}
								next := words[i+1]
								if next.isDynamic() {
									return assigns, nil, dirChanges, false, sawExec, "dynamisches env -u ist im Modus enforce blockiert"
								}
								if name := strings.TrimSpace(next.value); name != "" {
									assigns = append(assigns, envAssign{name: name})
								}
								i++
							}
							j = len(flags)
						case 'C':
							if j+1 < len(flags) {
								dir := flags[j+1:]
								if errMsg := validateLiteralDirString(dir, "env -C"); errMsg != "" {
									return assigns, nil, dirChanges, false, sawExec, errMsg
								}
								dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
							} else {
								if i+1 >= len(words) {
									return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
								}
								next := words[i+1]
								if errMsg := validateLiteralDirWord(next, "env -C"); errMsg != "" {
									return assigns, nil, dirChanges, false, sawExec, errMsg
								}
								dirChanges = append(dirChanges, dirChange{Path: next.value, Physical: true})
								i++
							}
							j = len(flags)
						case 'S':
							var script string
							if j+1 < len(flags) {
								script = flags[j+1:]
							} else {
								if i+1 >= len(words) {
									return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("env-Option %q ohne Wert", val)
								}
								next := words[i+1]
								if next.isDynamic() {
									return assigns, nil, dirChanges, false, sawExec, "dynamisches env -S ist im Modus enforce blockiert"
								}
								script = next.value
								i++
							}
							if subIntent, reason := analyzeShellScript(script, true); reason != "" {
								return assigns, nil, dirChanges, false, sawExec, reason
							} else if subIntent != nil {
								return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
							}
							j = len(flags)
						}
					}
					i++
				default:
					i++
				}
			}
			continue

		case "command":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei command ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if (val == "-v" || val == "-V") && !sawExec {
					return assigns, nil, dirChanges, true, sawExec, ""
				}
				i++
			}
			continue

		case "exec":
			sawExec = true
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei exec ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch val {
				case "-c":
					assigns = append(assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
					i++
				case "-l":
					i++
				case "-a":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, "exec-Option \"-a\" ohne Wert"
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei exec -a ist im Modus enforce blockiert"
					}
					i += 2
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte exec-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "nohup", "builtin", "eatmydata":
			i++
			if i < len(words) && !words[i].isDynamic() && words[i].value == "--" {
				i++
			}
			continue

		case "time":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei time ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "-p" || val == "--portability" || val == "-v" || val == "--verbose" ||
					val == "-a" || val == "--append" || val == "-q" || val == "--quiet":
					i++
				case val == "-f" || val == "--format" || val == "-o" || val == "--output":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("time-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei time ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--format=") || strings.HasPrefix(val, "--output=") ||
					(len(val) > 2 && (val[1] == 'f' || val[1] == 'o')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte time-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "timeout":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei timeout ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-v" || val == "--verbose" || val == "--preserve-status" || val == "--foreground":
					i++
				case val == "-k" || val == "--kill-after" || val == "-s" || val == "--signal":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("timeout-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei timeout ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--kill-after=") || strings.HasPrefix(val, "--signal=") ||
					(len(val) > 2 && (val[1] == 'k' || val[1] == 's')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte timeout-Option %q ist im Modus enforce blockiert", val)
				}
			}
			if i >= len(words) {
				break
			}
			if words[i].isDynamic() {
				return assigns, nil, dirChanges, false, sawExec, "dynamische Dauer bei timeout ist im Modus enforce blockiert"
			}
			i++
			continue

		case "nice":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei nice ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-n" || val == "--adjustment":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("nice-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei nice ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--adjustment=") || (strings.HasPrefix(val, "-n") && len(val) > 2) || isLegacyNiceAdjustment(val):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte nice-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "ionice":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei ionice ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "-h" || val == "--help" || val == "-V" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-t" || val == "--ignore":
					i++
				case val == "-c" || val == "--class" || val == "-n" || val == "--classdata" ||
					val == "-p" || val == "--pid" || val == "-P" || val == "--pgid" || val == "-u" || val == "--uid":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("ionice-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei ionice ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--class=") || strings.HasPrefix(val, "--classdata=") ||
					strings.HasPrefix(val, "--pid=") || strings.HasPrefix(val, "--pgid=") || strings.HasPrefix(val, "--uid=") ||
					(len(val) > 2 && (val[1] == 'c' || val[1] == 'n' || val[1] == 'p' || val[1] == 'P' || val[1] == 'u')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte ionice-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "stdbuf":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei stdbuf ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "--version":
					return assigns, nil, dirChanges, true, sawExec, ""
				case val == "-i" || val == "--input" || val == "-o" || val == "--output" || val == "-e" || val == "--error":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("stdbuf-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei stdbuf ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--input=") || strings.HasPrefix(val, "--output=") || strings.HasPrefix(val, "--error=") ||
					(len(val) > 2 && (val[1] == 'i' || val[1] == 'o' || val[1] == 'e')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte stdbuf-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "sudo":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isEnvAssign {
					assigns = append(assigns, envAssignFromWord(cur))
					i++
					continue
				}
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei sudo ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "--help" || val == "-V" || val == "--version" || val == "-l" || val == "--list" ||
					val == "-v" || val == "--validate" || val == "-k" || val == "--reset-timestamp" || val == "-K" || val == "--remove-timestamp":
					i++
				case val == "-s" || val == "--shell" || val == "-i" || val == "--login":
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("sudo %s (Shell-Aufruf) ist im Modus enforce blockiert", val)
				case val == "-R" || val == "--chroot" || strings.HasPrefix(val, "--chroot=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
					return assigns, nil, dirChanges, false, sawExec, "sudo --chroot ist im Modus enforce blockiert"
				case val == "-D" || val == "--chdir":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("sudo-Option %q ohne Wert", val)
					}
					if errMsg := validateLiteralDirWord(words[i+1], "sudo -D"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: words[i+1].value, Physical: true})
					i += 2
				case strings.HasPrefix(val, "--chdir="):
					dir := strings.TrimPrefix(val, "--chdir=")
					if errMsg := validateLiteralDirString(dir, "sudo --chdir"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
					i++
				case strings.HasPrefix(val, "-D") && len(val) > 2:
					dir := val[2:]
					if errMsg := validateLiteralDirString(dir, "sudo -D"); errMsg != "" {
						return assigns, nil, dirChanges, false, sawExec, errMsg
					}
					dirChanges = append(dirChanges, dirChange{Path: dir, Physical: true})
					i++
				case val == "-A" || val == "--askpass" || val == "-b" || val == "--background" ||
					val == "-E" || val == "--preserve-env" || val == "-H" || val == "--set-home" ||
					val == "-n" || val == "--non-interactive" || val == "-P" || val == "--preserve-groups" ||
					val == "-S" || val == "--stdin" || strings.HasPrefix(val, "--preserve-env="):
					i++
				case val == "-h":
					if i+1 < len(words) && !strings.HasPrefix(words[i+1].value, "-") {
						if words[i+1].isDynamic() {
							return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei sudo -h ist im Modus enforce blockiert"
						}
						i += 2
					} else {
						i++
					}
				case val == "-u" || val == "--user" || val == "-g" || val == "--group" ||
					val == "--host" || val == "-p" || val == "--prompt" ||
					val == "-r" || val == "--role" || val == "-t" || val == "--type" ||
					val == "-C" || val == "--close-from" || val == "-T" || val == "--command-timeout" ||
					val == "-U" || val == "--other-user":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("sudo-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei sudo ist im Modus enforce blockiert"
					}
					i += 2
				case strings.HasPrefix(val, "--user=") || strings.HasPrefix(val, "--group=") ||
					strings.HasPrefix(val, "--host=") || strings.HasPrefix(val, "--prompt=") ||
					strings.HasPrefix(val, "--role=") || strings.HasPrefix(val, "--type=") ||
					strings.HasPrefix(val, "--close-from=") || strings.HasPrefix(val, "--command-timeout=") ||
					strings.HasPrefix(val, "--other-user=") ||
					(len(val) > 2 && (val[1] == 'u' || val[1] == 'g' || val[1] == 'p' || val[1] == 'r' || val[1] == 't' || val[1] == 'C' || val[1] == 'T' || val[1] == 'U')):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte sudo-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "doas":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei doas ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				switch {
				case val == "-s":
					return assigns, nil, dirChanges, false, sawExec, "doas -s (Shell-Aufruf) ist im Modus enforce blockiert"
				case val == "-L" || val == "-n":
					i++
				case val == "-C" || val == "-u" || val == "-a":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("doas-Option %q ohne Wert", val)
					}
					if words[i+1].isDynamic() {
						return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei doas ist im Modus enforce blockiert"
					}
					i += 2
				case len(val) > 2 && (val[1] == 'C' || val[1] == 'u' || val[1] == 'a'):
					i++
				default:
					return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte doas-Option %q ist im Modus enforce blockiert", val)
				}
			}
			continue

		case "chronic":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei chronic ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-e" || val == "-v" || val == "-ev" || val == "-ve" {
					i++
					continue
				}
				return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte chronic-Option %q ist im Modus enforce blockiert", val)
			}
			continue

		case "unbuffer":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei unbuffer ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-p" {
					i++
					continue
				}
				return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte unbuffer-Option %q ist im Modus enforce blockiert", val)
			}
			continue

		case "setsid":
			i++
			for i < len(words) {
				cur := words[i]
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, sawExec, "dynamisches Argument bei setsid ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-c" || val == "--ctty" || val == "-f" || val == "--fork" || val == "-w" || val == "--wait" {
					i++
					continue
				}
				return assigns, nil, dirChanges, false, sawExec, fmt.Sprintf("unbekannte setsid-Option %q ist im Modus enforce blockiert", val)
			}
			continue
		}
		break
	}
	return assigns, words[i:], dirChanges, false, sawExec, ""
}

func isLegacyNiceAdjustment(val string) bool {
	if len(val) < 2 || val[0] != '-' {
		return false
	}
	rest := val[1:]
	if len(rest) > 0 && (rest[0] == '-' || rest[0] == '+') {
		rest = rest[1:]
	}
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

func checkEvalInvocation(assigns []envAssign, args []shellWord) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "eval"); reason != "" {
		return reason
	}
	parts := make([]string, 0, len(args))
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer eval-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "--" && len(parts) == 0 {
			continue
		}
		parts = append(parts, a.value)
	}
	if len(parts) == 0 {
		return ""
	}
	subScript := strings.Join(parts, " ")
	if subIntent, reason := analyzeShellScript(subScript, true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über eval (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
	}
	return ""
}

func checkSubShellInvocation(shellName string, assigns []envAssign, args []shellWord, st shellStmt) string {
	if reason := checkGitConfigOverrideAssigns(assigns, shellName); reason != "" {
		return reason
	}
	for _, body := range st.heredocBodies {
		if subIntent, reason := analyzeShellScript(body, true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("Delivery-Konstrukt über %s-Heredoc (%s) ist im Modus enforce blockiert", shellName, subIntent.CommandLabel)
		}
	}
	if st.hasFileInputRedir || (st.hasInputRedir && len(st.heredocBodies) == 0) {
		return fmt.Sprintf("Eingabeumleitung an %s ist im Modus enforce blockiert", shellName)
	}
	hasDashC := false
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return fmt.Sprintf("dynamischer %s-Aufruf ist im Modus enforce blockiert", shellName)
		}
		val := w.value
		if val == "--" {
			i++
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		if val == "-c" || (!strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'c')) {
			hasDashC = true
			i++
			break
		}
		if val == "-o" || val == "+o" {
			i += 2
			continue
		}
		i++
	}
	if !hasDashC {
		return ""
	}
	if i >= len(args) {
		return fmt.Sprintf("%s -c ohne literales Skript ist im Modus enforce blockiert", shellName)
	}
	scriptWord := args[i]
	if scriptWord.isDynamic() {
		return fmt.Sprintf("dynamisches %s -c ist im Modus enforce blockiert", shellName)
	}
	if subIntent, reason := analyzeShellScript(scriptWord.value, true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über %s -c (%s) ist im Modus enforce blockiert", shellName, subIntent.CommandLabel)
	}
	return ""
}

func checkXargsInvocation(assigns []envAssign, args []shellWord) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "xargs"); reason != "" {
		return reason
	}
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return "dynamische Option bei xargs ist im Modus enforce blockiert"
		}
		val := w.value
		if val == "--" {
			i++
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		switch {
		case val == "-0" || val == "--null" || val == "-r" || val == "--no-run-if-empty" ||
			val == "-t" || val == "--verbose" || val == "-p" || val == "--interactive" ||
			val == "-x" || val == "--exit" || val == "-o" || val == "--open-tty":
			i++
		case val == "-I" || val == "-L" || val == "-n" || val == "-P" || val == "-d" || val == "-s" || val == "-a" || val == "-E" ||
			val == "--replace" || val == "--max-lines" || val == "--max-args" || val == "--max-procs" ||
			val == "--delimiter" || val == "--max-chars" || val == "--arg-file" || val == "--eof":
			i += 2
		default:
			i++
		}
	}
	if i < len(args) {
		innerAssigns, unwrapped, envDirs, queryOnly, _, unwrapErr := unwrapCommandPrefix(args[i:])
		if unwrapErr != "" {
			return unwrapErr
		}
		allAssigns := make([]envAssign, 0, len(assigns)+len(innerAssigns))
		allAssigns = append(allAssigns, assigns...)
		allAssigns = append(allAssigns, innerAssigns...)
		if !queryOnly && len(unwrapped) > 0 {
			if unwrapped[0].isDynamic() {
				return "dynamisches Kommando bei xargs ist im Modus enforce blockiert"
			}
			base := filepath.Base(unwrapped[0].value)
			if isShellExecutorName(base) {
				return fmt.Sprintf("xargs mit Shell-Ausführung (%s) ist im Modus enforce blockiert", base)
			}
			if dashedSub, isDashedGit := gitDashSubcommand(base); isDashedGit || base == "git" {
				gitArgs := unwrapped[1:]
				if isDashedGit {
					gitArgs = prependShellWord(dashedSub, gitArgs)
				}
				gitRes := analyzeGitCommand(allAssigns, envDirs, gitArgs, isDashedGit)
				if gitRes.reason != "" {
					return "xargs " + gitRes.reason
				}
				if gitRes.isDelivery {
					if isDashedGit {
						return fmt.Sprintf("Delivery-Konstrukt über xargs %s ist im Modus enforce blockiert", base)
					}
					return "Delivery-Konstrukt über xargs git push ist im Modus enforce blockiert"
				}
				if isDashedGit && strings.ContainsAny(unwrapped[0].value, "/\\") && !isTrustedGitExecPathBinary(context.Background(), unwrapped[0].value) {
					return fmt.Sprintf("Dashed-Git-Aufruf %q über xargs außerhalb von git --exec-path ist im Modus enforce blockiert", unwrapped[0].value)
				}
				if gitRes.pendingAlias {
					return fmt.Sprintf("Delivery- oder Alias-Konstrukt über xargs git %s ist im Modus enforce blockiert", gitRes.gitSubcommand)
				}
				if !gitRes.hasSubcommand {
					return "xargs git ohne eindeutiges Subkommando ist im Modus enforce blockiert"
				}
			} else if base == "gh" {
				isDeliv, label, _, _, reason := analyzeGhCommand(allAssigns, envDirs, unwrapped[1:])
				if reason != "" {
					return reason
				}
				if isDeliv {
					return fmt.Sprintf("Delivery-Konstrukt über xargs %s ist im Modus enforce blockiert", label)
				}
			} else if reason := checkExtendedExecutorInvocation(base, allAssigns, unwrapped[1:], shellStmt{}, 1); reason != "" {
				return reason
			}
			if reason := checkBareEnvAssignments(allAssigns); reason != "" {
				return reason
			}
		}
	}
	return scanLiteralDeliveryWords("xargs", args)
}

func checkNestedCommandWords(label string, outerAssigns []envAssign, cmdWords []shellWord, depth int) string {
	const maxNestedDepth = 8
	if depth >= maxNestedDepth {
		return fmt.Sprintf("maximale Verschachtelungstiefe bei %s ist im Modus enforce überschritten", label)
	}
	if len(cmdWords) == 0 {
		return ""
	}
	innerAssigns, unwrapped, envDirs, queryOnly, _, unwrapErr := unwrapCommandPrefix(cmdWords)
	if unwrapErr != "" {
		return unwrapErr
	}
	allAssigns := make([]envAssign, 0, len(outerAssigns)+len(innerAssigns))
	allAssigns = append(allAssigns, outerAssigns...)
	allAssigns = append(allAssigns, innerAssigns...)
	if queryOnly || len(unwrapped) == 0 {
		return checkBareEnvAssignments(allAssigns)
	}
	if unwrapped[0].isDynamic() {
		return fmt.Sprintf("dynamisches Kommando bei %s ist im Modus enforce blockiert", label)
	}
	base := filepath.Base(unwrapped[0].value)
	switch base {
	case "eval":
		if reason := checkEvalInvocation(allAssigns, unwrapped[1:]); reason != "" {
			return reason
		}
	case "bash", "sh", "dash", "zsh", "ksh", "ash":
		if reason := checkSubShellInvocation(base, allAssigns, unwrapped[1:], shellStmt{}); reason != "" {
			return reason
		}
	case "fish", "source", ".":
		return fmt.Sprintf("%s mit Shell-Ausführung (%s) ist im Modus enforce blockiert", label, base)
	case "xargs":
		if reason := checkXargsInvocation(allAssigns, unwrapped[1:]); reason != "" {
			return reason
		}
	default:
		if reason := checkExtendedExecutorInvocation(base, allAssigns, unwrapped[1:], shellStmt{}, depth+1); reason != "" {
			return reason
		}
	}
	if dashedSub, isDashedGit := gitDashSubcommand(base); isDashedGit || base == "git" {
		gitArgs := unwrapped[1:]
		if isDashedGit {
			gitArgs = prependShellWord(dashedSub, gitArgs)
		}
		gitRes := analyzeGitCommand(allAssigns, envDirs, gitArgs, isDashedGit)
		if gitRes.reason != "" {
			return gitRes.reason
		}
		if isDashedGit && strings.ContainsAny(unwrapped[0].value, "/\\") && !isTrustedGitExecPathBinary(context.Background(), unwrapped[0].value) {
			return fmt.Sprintf("Dashed-Git-Aufruf %q über %s außerhalb von git --exec-path ist im Modus enforce blockiert", unwrapped[0].value, label)
		}
		if gitRes.isDelivery {
			if isDashedGit {
				return fmt.Sprintf("Delivery-Konstrukt über %s %s ist im Modus enforce blockiert", label, base)
			}
			return fmt.Sprintf("Delivery-Konstrukt über %s git push ist im Modus enforce blockiert", label)
		}
		if gitRes.pendingAlias {
			return fmt.Sprintf("Delivery- oder Alias-Konstrukt über %s git %s ist im Modus enforce blockiert", label, gitRes.gitSubcommand)
		}
	} else if base == "gh" {
		isDeliv, ghLabel, _, _, reason := analyzeGhCommand(allAssigns, envDirs, unwrapped[1:])
		if reason != "" {
			return reason
		}
		if isDeliv {
			return fmt.Sprintf("Delivery-Konstrukt über %s %s ist im Modus enforce blockiert", label, ghLabel)
		}
	}
	return checkBareEnvAssignments(allAssigns)
}

func checkExtendedExecutorInvocation(cmdBase string, assigns []envAssign, args []shellWord, st shellStmt, depth int) string {
	if cmdBase == "git" || cmdBase == "gh" {
		return ""
	}
	if _, isDashedGit := gitDashSubcommand(cmdBase); isDashedGit {
		return ""
	}
	switch cmdBase {
	case "find":
		return checkFindInvocation(assigns, args, depth)
	case "watch":
		return checkWatchInvocation(assigns, args, depth)
	case "script":
		return checkScriptInvocation(assigns, args)
	case "flock":
		return checkFlockInvocation(assigns, args, depth)
	case "ssh":
		return checkSshInvocation(assigns, args, depth)
	case "su", "runuser", "sg":
		return checkSuInvocation(cmdBase, assigns, args)
	case "entr":
		return checkEntrInvocation(assigns, args, depth)
	case "parallel":
		return checkParallelInvocation(assigns, args, depth)
	case "echo", ":", "true", "false":
		return ""
	}
	if kind, ok := isScriptInterpreter(cmdBase); ok {
		return checkScriptInterpreterInvocation(cmdBase, kind, assigns, args, st)
	}
	return checkUnknownExecutorInvocation(cmdBase, assigns, args, st)
}

func stmtHasSubstitutions(st shellStmt) bool {
	if len(st.cmdSubs) > 0 {
		return true
	}
	for _, w := range st.words {
		if w.hasCmdSub || len(w.cmdSubs) > 0 {
			return true
		}
	}
	return false
}

func isPureSearchOrReadTool(cmdBase string) bool {
	switch cmdBase {
	case "grep", "egrep", "fgrep", "zgrep", "bzgrep", "xzgrep", "rg",
		"cat", "tac", "head", "tail", "wc", "nl", "cut", "tr", "uniq",
		"rev", "comm", "cmp", "ls", "stat", "file", "strings",
		"basename", "dirname", "realpath", "readlink", "pwd", "which",
		"date", "uname", "id", "whoami":
		return true
	default:
		return false
	}
}

func checkRipgrepArgs(args []shellWord) string {
	for _, w := range args {
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei rg ist im Modus enforce blockiert"
		}
		if val == "--pre" || strings.HasPrefix(val, "--pre=") ||
			val == "--hostname-bin" || strings.HasPrefix(val, "--hostname-bin=") {
			return fmt.Sprintf("rg %s ist im Modus enforce blockiert", val)
		}
	}
	return ""
}

func checkUnknownExecutorInvocation(cmdBase string, assigns []envAssign, args []shellWord, st shellStmt) string {
	if reason := checkGitConfigOverrideAssigns(assigns, cmdBase); reason != "" {
		return reason
	}
	if isPureSearchOrReadTool(cmdBase) {
		if cmdBase == "rg" {
			return checkRipgrepArgs(args)
		}
		return ""
	}
	for j, w := range args {
		if w.isDynamic() || w.value == "" {
			continue
		}
		argBase := filepath.Base(w.value)
		if kind, ok := isScriptInterpreter(argBase); ok {
			if reason := checkScriptInterpreterInvocation(argBase, kind, assigns, args[j+1:], st); reason != "" {
				return reason
			}
		}
	}
	if st.pipeFromPrev {
		return fmt.Sprintf("Pipe in unbekannten Ausführer (%s) ist im Modus enforce blockiert", cmdBase)
	}
	for _, body := range st.heredocBodies {
		if reason := checkInlineCodeForDelivery(cmdBase, body, true); reason != "" {
			return reason
		}
	}
	for _, hs := range st.hereStrings {
		if reason := checkInlineCodeForDelivery(cmdBase, hs.value, true); reason != "" {
			return reason
		}
	}
	return scanLiteralDeliveryWords(cmdBase, args)
}

func checkFindInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "find"); reason != "" {
		return reason
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.isDynamic() {
			continue
		}
		if w.value != "-exec" && w.value != "-execdir" && w.value != "-ok" && w.value != "-okdir" {
			continue
		}
		action := w.value
		start := i + 1
		end := start
		for end < len(args) {
			if !args[end].isDynamic() && (args[end].value == ";" || args[end].value == "+") {
				break
			}
			end++
		}
		execWords := args[start:end]
		i = end
		if len(execWords) == 0 {
			continue
		}
		if execWords[0].isDynamic() || strings.Contains(execWords[0].value, "{}") {
			return fmt.Sprintf("dynamisches Kommando bei find %s ist im Modus enforce blockiert", action)
		}
		if reason := checkNestedCommandWords("find "+action, assigns, execWords, depth+1); reason != "" {
			return reason
		}
		if reason := scanLiteralDeliveryWords("find "+action, execWords); reason != "" {
			return reason
		}
	}
	return ""
}

func checkWatchInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "watch"); reason != "" {
		return reason
	}
	execMode := false
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei watch ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		switch {
		case val == "-x" || val == "--exec":
			execMode = true
			i++
		case val == "-n" || val == "--interval" || val == "-q" || val == "--equexit":
			if i+1 >= len(args) {
				return fmt.Sprintf("watch-Option %q ohne Wert", val)
			}
			if args[i+1].isDynamic() {
				return "dynamisches Argument bei watch ist im Modus enforce blockiert"
			}
			i += 2
		case strings.HasPrefix(val, "--"):
			i++
		case len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'x':
					execMode = true
				case 'n', 'q':
					if j+1 >= len(flags) {
						if i+1 >= len(args) {
							return fmt.Sprintf("watch-Option -%c ohne Wert", flags[j])
						}
						if args[i+1].isDynamic() {
							return "dynamisches Argument bei watch ist im Modus enforce blockiert"
						}
						i++
					}
					j = len(flags)
				}
			}
			i++
		default:
			i++
		}
	}
	pos := args[i:]
	if len(pos) == 0 {
		return ""
	}
	if reason := checkNestedCommandWords("watch", assigns, pos, depth+1); reason != "" {
		return reason
	}
	if !execMode {
		parts := make([]string, 0, len(pos))
		for _, pw := range pos {
			if pw.isDynamic() {
				return "dynamisches Kommando bei watch ist im Modus enforce blockiert"
			}
			parts = append(parts, pw.value)
		}
		if subIntent, reason := analyzeShellScript(strings.Join(parts, " "), true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("Delivery-Konstrukt über watch (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
		}
	}
	return ""
}

func checkScriptInvocation(assigns []envAssign, args []shellWord) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "script"); reason != "" {
		return reason
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei script ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case val == "-c" || val == "--command":
			if i+1 >= len(args) {
				return fmt.Sprintf("script %s ohne Kommando ist im Modus enforce blockiert", val)
			}
			next := args[i+1]
			if next.isDynamic() {
				return fmt.Sprintf("dynamisches Kommando bei script %s ist im Modus enforce blockiert", val)
			}
			if subIntent, reason := analyzeShellScript(next.value, true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über script %s (%s) ist im Modus enforce blockiert", val, subIntent.CommandLabel)
			}
			i++
		case strings.HasPrefix(val, "--command="):
			cmdStr := strings.TrimPrefix(val, "--command=")
			if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über script --command (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
			}
		case val == "-B" || val == "--log-io" || val == "-I" || val == "--log-in" ||
			val == "-O" || val == "--log-out" || val == "-T" || val == "--log-timing" ||
			val == "-o" || val == "--output-limit" || val == "-E" || val == "--echo":
			i++
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'c':
					var cmdStr string
					if j+1 < len(flags) {
						cmdStr = flags[j+1:]
					} else {
						if i+1 >= len(args) {
							return "script -c ohne Kommando ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamisches Kommando bei script -c ist im Modus enforce blockiert"
						}
						cmdStr = args[i+1].value
						i++
					}
					if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
						return reason
					} else if subIntent != nil {
						return fmt.Sprintf("Delivery-Konstrukt über script -c (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
					}
					j = len(flags)
				case 'B', 'I', 'O', 'T', 'o', 'E':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
		}
	}
	return ""
}

func checkFlockInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "flock"); reason != "" {
		return reason
	}
	analyzeFlockCmd := func(cmdStr string) string {
		if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("Delivery-Konstrukt über flock -c (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
		}
		return ""
	}
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei flock ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		switch {
		case val == "-c" || val == "--command":
			if i+1 >= len(args) {
				return fmt.Sprintf("flock %s ohne Kommando ist im Modus enforce blockiert", val)
			}
			if args[i+1].isDynamic() {
				return fmt.Sprintf("dynamisches Kommando bei flock %s ist im Modus enforce blockiert", val)
			}
			if reason := analyzeFlockCmd(args[i+1].value); reason != "" {
				return reason
			}
			i += 2
		case strings.HasPrefix(val, "--command="):
			if reason := analyzeFlockCmd(strings.TrimPrefix(val, "--command=")); reason != "" {
				return reason
			}
			i++
		case val == "-w" || val == "--wait" || val == "--timeout" || val == "-E" || val == "--conflict-exit-code":
			if i+1 < len(args) {
				i += 2
			} else {
				i++
			}
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'c':
					var cmdStr string
					if j+1 < len(flags) {
						cmdStr = flags[j+1:]
					} else {
						if i+1 >= len(args) {
							return "flock -c ohne Kommando ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamisches Kommando bei flock -c ist im Modus enforce blockiert"
						}
						cmdStr = args[i+1].value
						i++
					}
					if reason := analyzeFlockCmd(cmdStr); reason != "" {
						return reason
					}
					j = len(flags)
				case 'w', 'E':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
			i++
		default:
			i++
		}
	}
	if i >= len(args) {
		return ""
	}
	// Erstes Positionsargument ist Lock-Datei/Verzeichnis/FD.
	i++
	if i >= len(args) {
		return ""
	}
	// Optionales -c / --command direkt nach dem Lock-Ziel.
	next := args[i]
	if !next.isDynamic() && (next.value == "-c" || next.value == "--command") {
		if i+1 >= len(args) {
			return fmt.Sprintf("flock %s ohne Kommando ist im Modus enforce blockiert", next.value)
		}
		if args[i+1].isDynamic() {
			return fmt.Sprintf("dynamisches Kommando bei flock %s ist im Modus enforce blockiert", next.value)
		}
		return analyzeFlockCmd(args[i+1].value)
	}
	if !next.isDynamic() && strings.HasPrefix(next.value, "--command=") {
		return analyzeFlockCmd(strings.TrimPrefix(next.value, "--command="))
	}
	if !next.isDynamic() && strings.HasPrefix(next.value, "-c") && len(next.value) > 2 {
		return analyzeFlockCmd(next.value[2:])
	}
	return checkNestedCommandWords("flock", assigns, args[i:], depth+1)
}

func checkSshInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "ssh"); reason != "" {
		return reason
	}
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei ssh ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		if !strings.HasPrefix(val, "--") && len(val) > 1 {
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				ch := flags[j]
				if strings.ContainsRune("BbcDEeFIiJLlmOopQRSWw", rune(ch)) {
					var optVal string
					optDyn := false
					if j+1 < len(flags) {
						optVal = flags[j+1:]
						optDyn = w.isDynamic()
					} else if i+1 < len(args) {
						optVal = args[i+1].value
						optDyn = args[i+1].isDynamic()
						i++
					}
					if ch == 'o' {
						if optDyn {
							return "dynamische ssh -o Option ist im Modus enforce blockiert"
						}
						optLower := strings.ToLower(strings.TrimSpace(optVal))
						if strings.HasPrefix(optLower, "proxycommand") || strings.HasPrefix(optLower, "localcommand") {
							return fmt.Sprintf("ssh -o %s ist im Modus enforce blockiert", optVal)
						}
					}
					j = len(flags)
				}
			}
		}
		i++
	}
	if i >= len(args) {
		return ""
	}
	// Zielhost überspringen.
	i++
	if i >= len(args) {
		return ""
	}
	cmdArgs := args[i:]
	if cmdArgs[0].isDynamic() {
		return "dynamisches Kommando bei ssh ist im Modus enforce blockiert"
	}
	if reason := checkNestedCommandWords("ssh", assigns, cmdArgs, depth+1); reason != "" {
		return reason
	}
	parts := make([]string, 0, len(cmdArgs))
	for _, cw := range cmdArgs {
		parts = append(parts, cw.value)
	}
	if subIntent, reason := analyzeShellScript(strings.Join(parts, " "), true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über ssh (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
	}
	return ""
}

func checkSuInvocation(cmdBase string, assigns []envAssign, args []shellWord) string {
	if reason := checkGitConfigOverrideAssigns(assigns, cmdBase); reason != "" {
		return reason
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return fmt.Sprintf("dynamische Option bei %s ist im Modus enforce blockiert", cmdBase)
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case val == "-c" || val == "--command":
			if i+1 >= len(args) {
				return fmt.Sprintf("%s %s ohne Kommando ist im Modus enforce blockiert", cmdBase, val)
			}
			if args[i+1].isDynamic() {
				return fmt.Sprintf("dynamisches Kommando bei %s %s ist im Modus enforce blockiert", cmdBase, val)
			}
			if subIntent, reason := analyzeShellScript(args[i+1].value, true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über %s %s (%s) ist im Modus enforce blockiert", cmdBase, val, subIntent.CommandLabel)
			}
			i++
		case strings.HasPrefix(val, "--command="):
			if subIntent, reason := analyzeShellScript(strings.TrimPrefix(val, "--command="), true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über %s --command (%s) ist im Modus enforce blockiert", cmdBase, subIntent.CommandLabel)
			}
		case !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'c'):
			idx := strings.IndexByte(val[1:], 'c') + 1
			var cmdStr string
			if idx+1 < len(val) {
				cmdStr = val[idx+1:]
			} else {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s -c ohne Kommando ist im Modus enforce blockiert", cmdBase)
				}
				if args[i+1].isDynamic() {
					return fmt.Sprintf("dynamisches Kommando bei %s -c ist im Modus enforce blockiert", cmdBase)
				}
				cmdStr = args[i+1].value
				i++
			}
			if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über %s -c (%s) ist im Modus enforce blockiert", cmdBase, subIntent.CommandLabel)
			}
		}
	}
	return ""
}

func checkEntrInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "entr"); reason != "" {
		return reason
	}
	shellMode := false
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei entr ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		if !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 's') {
			shellMode = true
		}
		i++
	}
	if i >= len(args) {
		return ""
	}
	if shellMode {
		if args[i].isDynamic() {
			return "dynamisches Kommando bei entr -s ist im Modus enforce blockiert"
		}
		if subIntent, reason := analyzeShellScript(args[i].value, true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("Delivery-Konstrukt über entr -s (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
		}
		return ""
	}
	return checkNestedCommandWords("entr", assigns, args[i:], depth+1)
}

func checkParallelInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "parallel"); reason != "" {
		return reason
	}
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && (val == "--" || val == ":::" || val == "::::") {
			if val == "--" {
				i++
			}
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		i++
	}
	end := i
	for end < len(args) && (args[end].isDynamic() || (args[end].value != ":::" && args[end].value != "::::")) {
		end++
	}
	if i < end {
		if reason := checkNestedCommandWords("parallel", assigns, args[i:end], depth+1); reason != "" {
			return reason
		}
	}
	return scanLiteralDeliveryWords("parallel", args)
}

func isShellBinaryName(name string) bool {
	switch name {
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "fish":
		return true
	default:
		return false
	}
}

func scanLiteralDeliveryWords(label string, args []shellWord) string {
	for j := 0; j < len(args); j++ {
		w := args[j]
		if w.isDynamic() || w.value == "" {
			continue
		}
		base := filepath.Base(w.value)
		if isShellBinaryName(base) {
			return fmt.Sprintf("%s mit Shell-Ausführung (%s) ist im Modus enforce blockiert", label, base)
		}
		if dashedSub, isDashedGit := gitDashSubcommand(base); isDashedGit {
			if strings.ContainsAny(w.value, "/\\") && !isTrustedGitExecPathBinary(context.Background(), w.value) {
				return fmt.Sprintf("Dashed-Git-Aufruf %q über %s außerhalb von git --exec-path ist im Modus enforce blockiert", w.value, label)
			}
			gitArgs := prependShellWord(dashedSub, args[j+1:])
			gitRes := analyzeGitCommand(nil, nil, gitArgs, true)
			if gitRes.reason != "" || gitRes.isDelivery || gitRes.pendingAlias {
				return fmt.Sprintf("Delivery-Konstrukt über %s %s ist im Modus enforce blockiert", label, base)
			}
		}
		if base == "git" && j+1 < len(args) {
			gitRes := analyzeGitCommand(nil, nil, args[j+1:], false)
			if gitRes.reason != "" {
				return fmt.Sprintf("Delivery-Konstrukt über %s (%s) ist im Modus enforce blockiert", label, gitRes.reason)
			}
			if gitRes.isDelivery {
				return fmt.Sprintf("Delivery-Konstrukt über %s git push ist im Modus enforce blockiert", label)
			}
			if gitRes.pendingAlias {
				return fmt.Sprintf("Delivery- oder Alias-Konstrukt über %s git %s ist im Modus enforce blockiert", label, gitRes.gitSubcommand)
			}
		}
		if base == "gh" && j+1 < len(args) {
			isDeliv, ghLabel, _, _, reason := analyzeGhCommand(nil, nil, args[j+1:])
			if reason != "" {
				return fmt.Sprintf("Delivery-Konstrukt über %s (%s) ist im Modus enforce blockiert", label, reason)
			}
			if isDeliv {
				return fmt.Sprintf("Delivery-Konstrukt über %s %s ist im Modus enforce blockiert", label, ghLabel)
			}
		}
		if strings.ContainsAny(w.value, " \t\n;()\"'`") {
			if reason := checkInlineCodeForDelivery(label, w.value, false); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func isScriptInterpreter(base string) (string, bool) {
	switch base {
	case "python", "python2", "python3":
		return "python", true
	case "perl":
		return "perl", true
	case "ruby":
		return "ruby", true
	case "node", "nodejs", "bun":
		return "node", true
	case "deno":
		return "deno", true
	case "php":
		return "php", true
	case "lua":
		return "lua", true
	case "awk", "gawk", "mawk", "nawk":
		return "awk", true
	case "pwsh", "powershell":
		return "pwsh", true
	case "Rscript", "rscript":
		return "rscript", true
	case "julia":
		return "julia", true
	}
	switch {
	case strings.HasPrefix(base, "python3.") || strings.HasPrefix(base, "python2."):
		return "python", true
	case strings.HasPrefix(base, "perl5."):
		return "perl", true
	case strings.HasPrefix(base, "ruby2.") || strings.HasPrefix(base, "ruby3."):
		return "ruby", true
	case strings.HasPrefix(base, "php7.") || strings.HasPrefix(base, "php8."):
		return "php", true
	case strings.HasPrefix(base, "lua5."):
		return "lua", true
	}
	return "", false
}

func isBareDynamicCodeWord(w shellWord) bool {
	if !w.isDynamic() {
		return false
	}
	if w.hasCmdSub || w.hasANSI {
		return true
	}
	trimmed := strings.TrimSpace(w.value)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "$") && !strings.ContainsAny(trimmed, " \t\n;()") {
		return true
	}
	return false
}

func checkScriptInterpreterInvocation(cmdBase, kind string, assigns []envAssign, args []shellWord, st shellStmt) string {
	if reason := checkGitConfigOverrideAssigns(assigns, cmdBase); reason != "" {
		return reason
	}
	hasInlineCode := false
	hasScriptFile := false
	hasModuleFlag := false

	checkCodeWord := func(w shellWord) string {
		hasInlineCode = true
		if isBareDynamicCodeWord(w) {
			return fmt.Sprintf("dynamischer Code bei %s ist im Modus enforce blockiert", cmdBase)
		}
		return checkInlineCodeForDelivery(cmdBase, w.value, true)
	}

	switch kind {
	case "python":
		for i := 0; i < len(args); i++ {
			w := args[i]
			val := w.value
			if !w.isDynamic() && val == "--" {
				if i+1 < len(args) {
					hasScriptFile = true
				}
				break
			}
			if !strings.HasPrefix(val, "-") || val == "-" {
				hasScriptFile = true
				break
			}
			if val == "-c" {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s -c ohne Code ist im Modus enforce blockiert", cmdBase)
				}
				if reason := checkCodeWord(args[i+1]); reason != "" {
					return reason
				}
				break
			}
			if val == "-m" {
				hasModuleFlag = true
				break
			}
			if val == "-W" || val == "-X" {
				i++
				continue
			}
			if !strings.HasPrefix(val, "--") && len(val) > 1 {
				if idx := strings.IndexByte(val[1:], 'c'); idx >= 0 {
					cPos := idx + 1
					if cPos+1 < len(val) {
						if reason := checkCodeWord(shellWord{
							value:     val[cPos+1:],
							hasVar:    w.hasVar,
							hasCmdSub: w.hasCmdSub,
							hasANSI:   w.hasANSI,
						}); reason != "" {
							return reason
						}
					} else {
						if i+1 >= len(args) {
							return fmt.Sprintf("%s -c ohne Code ist im Modus enforce blockiert", cmdBase)
						}
						if reason := checkCodeWord(args[i+1]); reason != "" {
							return reason
						}
					}
					break
				}
				if strings.ContainsRune(val[1:], 'm') {
					hasModuleFlag = true
					break
				}
			}
		}

	case "perl", "ruby", "lua", "rscript":
		for i := 0; i < len(args); i++ {
			w := args[i]
			val := w.value
			if !w.isDynamic() && val == "--" {
				if i+1 < len(args) {
					hasScriptFile = true
				}
				break
			}
			if !strings.HasPrefix(val, "-") || val == "-" {
				hasScriptFile = true
				break
			}
			if val == "-e" || (kind == "perl" && val == "-E") {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", cmdBase, val)
				}
				if reason := checkCodeWord(args[i+1]); reason != "" {
					return reason
				}
				i++
				continue
			}
			if !strings.HasPrefix(val, "--") && len(val) > 1 {
				flags := val[1:]
				for j := 0; j < len(flags); j++ {
					if flags[j] == 'e' || (kind == "perl" && flags[j] == 'E') {
						if j+1 < len(flags) {
							if reason := checkCodeWord(shellWord{
								value:     flags[j+1:],
								hasVar:    w.hasVar,
								hasCmdSub: w.hasCmdSub,
								hasANSI:   w.hasANSI,
							}); reason != "" {
								return reason
							}
						} else {
							if i+1 >= len(args) {
								return fmt.Sprintf("%s -%c ohne Code ist im Modus enforce blockiert", cmdBase, flags[j])
							}
							if reason := checkCodeWord(args[i+1]); reason != "" {
								return reason
							}
							i++
						}
						break
					}
				}
			}
		}

	case "node", "julia":
		for i := 0; i < len(args); i++ {
			w := args[i]
			val := w.value
			if !w.isDynamic() && val == "--" {
				if i+1 < len(args) {
					hasScriptFile = true
				}
				break
			}
			if !strings.HasPrefix(val, "-") || val == "-" {
				hasScriptFile = true
				break
			}
			switch {
			case val == "-e" || val == "--eval" || val == "-p" || val == "--print" || (kind == "julia" && val == "-E"):
				if i+1 >= len(args) {
					return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", cmdBase, val)
				}
				if reason := checkCodeWord(args[i+1]); reason != "" {
					return reason
				}
				i++
			case strings.HasPrefix(val, "--eval=") || strings.HasPrefix(val, "--print="):
				_, code, _ := strings.Cut(val, "=")
				if reason := checkCodeWord(shellWord{
					value:     code,
					hasVar:    w.hasVar,
					hasCmdSub: w.hasCmdSub,
					hasANSI:   w.hasANSI,
				}); reason != "" {
					return reason
				}
			case !strings.HasPrefix(val, "--") && len(val) > 2 &&
				(val[1] == 'e' || (kind == "node" && val[1] == 'p') || (kind == "julia" && val[1] == 'E')):
				if reason := checkCodeWord(shellWord{
					value:     val[2:],
					hasVar:    w.hasVar,
					hasCmdSub: w.hasCmdSub,
					hasANSI:   w.hasANSI,
				}); reason != "" {
					return reason
				}
			}
		}

	case "deno":
		if len(args) > 0 && !args[0].isDynamic() && args[0].value == "eval" {
			for i := 1; i < len(args); i++ {
				w := args[i]
				if !w.isDynamic() && strings.HasPrefix(w.value, "-") && w.value != "-" {
					continue
				}
				if reason := checkCodeWord(w); reason != "" {
					return reason
				}
			}
			break
		}
		if reason := scanLiteralDeliveryWords(cmdBase, args); reason != "" {
			return reason
		}
		if len(args) > 0 {
			hasScriptFile = true
		}

	case "php":
		for i := 0; i < len(args); i++ {
			w := args[i]
			val := w.value
			if !w.isDynamic() && val == "--" {
				if i+1 < len(args) {
					hasScriptFile = true
				}
				break
			}
			if !strings.HasPrefix(val, "-") || val == "-" {
				hasScriptFile = true
				break
			}
			if val == "-r" || val == "-R" || val == "-B" || val == "-E" {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", cmdBase, val)
				}
				if reason := checkCodeWord(args[i+1]); reason != "" {
					return reason
				}
				i++
				continue
			}
			if len(val) > 2 && val[0] == '-' && (val[1] == 'r' || val[1] == 'R' || val[1] == 'B' || val[1] == 'E') {
				if reason := checkCodeWord(shellWord{
					value:     val[2:],
					hasVar:    w.hasVar,
					hasCmdSub: w.hasCmdSub,
					hasANSI:   w.hasANSI,
				}); reason != "" {
					return reason
				}
			}
		}

	case "pwsh":
		for i := 0; i < len(args); i++ {
			w := args[i]
			lower := strings.ToLower(w.value)
			if lower == "-c" || lower == "-command" {
				if i+1 >= len(args) {
					return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", cmdBase, w.value)
				}
				if reason := checkCodeWord(args[i+1]); reason != "" {
					return reason
				}
				break
			}
			if !strings.HasPrefix(w.value, "-") {
				hasScriptFile = true
				break
			}
		}

	case "awk":
		hasProgFile := false
		i := 0
		for i < len(args) {
			w := args[i]
			val := w.value
			if !w.isDynamic() && val == "--" {
				i++
				break
			}
			if !strings.HasPrefix(val, "-") || val == "-" {
				break
			}
			switch {
			case val == "-f" || val == "--file":
				hasProgFile = true
				i += 2
			case strings.HasPrefix(val, "-f") && len(val) > 2, strings.HasPrefix(val, "--file="):
				hasProgFile = true
				i++
			case val == "-F" || val == "-v" || val == "-i" || val == "-E" || val == "--assign" || val == "--field-separator":
				i += 2
			default:
				i++
			}
		}
		if !hasProgFile && i < len(args) {
			if reason := checkCodeWord(args[i]); reason != "" {
				return reason
			}
		}
		return ""
	}

	if !hasInlineCode && !hasScriptFile && !hasModuleFlag {
		if st.pipeFromPrev {
			return fmt.Sprintf("Pipe in Skript-Interpreter (%s) ist im Modus enforce blockiert", cmdBase)
		}
		for _, body := range st.heredocBodies {
			if reason := checkInlineCodeForDelivery(cmdBase, body, true); reason != "" {
				return reason
			}
		}
		for _, hs := range st.hereStrings {
			if reason := checkInlineCodeForDelivery(cmdBase, hs.value, true); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func tokenizeInlineCode(code string) []string {
	var toks []string
	n := len(code)
	i := 0
	for i < n {
		if isCodeTokenChar(code[i]) {
			j := i + 1
			for j < n && isCodeTokenChar(code[j]) {
				j++
			}
			toks = append(toks, code[i:j])
			i = j
			continue
		}
		i++
	}
	return toks
}

func isCodeTokenChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '_' || c == '-' || c == '/' || c == '.' || c == ':'
}

func isInlineProcessExecToken(tok string) bool {
	clean := strings.TrimLeft(tok, ".")
	if clean == "" {
		return false
	}
	switch clean {
	case "subprocess", "os.system", "os.popen", "os.execute", "io.popen", "pty.spawn",
		"child_process", "node:child_process", "execSync", "execFile", "execFileSync", "spawnSync",
		"system", "system2", "shell_exec", "passthru", "proc_open", "popen", "pcntl_exec",
		"Open3", "Process.spawn", "Kernel.system", "Kernel.exec",
		"Deno.Command", "Bun.spawn", "Bun.spawnSync":
		return true
	}
	return strings.HasPrefix(clean, "subprocess.") ||
		strings.HasPrefix(clean, "os.exec") ||
		strings.HasPrefix(clean, "os.spawn") ||
		strings.HasPrefix(clean, "Open3.") ||
		strings.HasPrefix(clean, "Kernel.system") ||
		strings.HasPrefix(clean, "Kernel.exec")
}

func checkInlineCodeForDelivery(interpreter, code string, blockProcessExec bool) string {
	if blockProcessExec && strings.ContainsRune(code, '`') {
		if kind, ok := isScriptInterpreter(interpreter); ok && (kind == "perl" || kind == "ruby" || kind == "php" || kind == "julia") {
			return fmt.Sprintf("Prozessausführung über Backticks in %s-Code ist im Modus enforce blockiert", interpreter)
		}
	}
	toks := tokenizeInlineCode(code)
	for idx, tok := range toks {
		if isDangerousGitTransportURL(tok) {
			return fmt.Sprintf("Transport-Muster %q in %s-Code ist im Modus enforce blockiert", tok, interpreter)
		}
		if blockProcessExec && isInlineProcessExecToken(tok) {
			return fmt.Sprintf("Prozessausführung (%s) in %s-Code ist im Modus enforce blockiert", strings.TrimLeft(tok, "."), interpreter)
		}
		base := filepath.Base(tok)
		if dashedSub, isDashed := gitDashSubcommand(base); isDashed {
			if dashedSub == "push" || isBlockedGitDeliverySubcommand(dashedSub) || dashedSub == "difftool" || dashedSub == "mergetool" {
				return fmt.Sprintf("Delivery-Muster %q in %s-Code ist im Modus enforce blockiert", base, interpreter)
			}
		}
		if base == "git" {
			for k := idx + 1; k < len(toks) && k <= idx+8; k++ {
				t := toks[k]
				if strings.HasPrefix(t, "-") {
					if t == "--git-dir" || t == "--work-tree" || t == "--exec-path" || t == "--config-env" || t == "--bare" {
						return fmt.Sprintf("Delivery-/Config-Muster \"git %s\" in %s-Code ist im Modus enforce blockiert", t, interpreter)
					}
					if t == "-c" && k+1 < len(toks) {
						if isForbiddenGitConfigKey(strings.ToLower(toks[k+1])) {
							return fmt.Sprintf("Config-Muster \"git -c %s\" in %s-Code ist im Modus enforce blockiert", toks[k+1], interpreter)
						}
						k++
						continue
					}
					if strings.HasPrefix(t, "-c") && len(t) > 2 && isForbiddenGitConfigKey(strings.ToLower(t[2:])) {
						return fmt.Sprintf("Config-Muster \"git %s\" in %s-Code ist im Modus enforce blockiert", t, interpreter)
					}
					if t == "-C" || t == "--namespace" || t == "--super-prefix" || t == "--attr-source" || t == "--shallow-file" {
						k++
					}
					continue
				}
				if t == "push" || isBlockedGitDeliverySubcommand(t) || t == "difftool" || t == "mergetool" {
					return fmt.Sprintf("Delivery-Muster \"git %s\" in %s-Code ist im Modus enforce blockiert", t, interpreter)
				}
				if t == "grep" {
					for m := k + 1; m < len(toks) && m <= k+8; m++ {
						gt := toks[m]
						if isGitLongOptAbbrev(gt, "--open-files-in-pager") || (strings.HasPrefix(gt, "-") && !strings.HasPrefix(gt, "--") && strings.ContainsRune(gt[1:], 'O')) {
							return fmt.Sprintf("Delivery-Muster \"git grep %s\" in %s-Code ist im Modus enforce blockiert", gt, interpreter)
						}
					}
				}
				if t == "ls-remote" || t == "clone" || t == "fetch" || t == "pull" || t == "archive" {
					for m := k + 1; m < len(toks) && m <= k+8; m++ {
						gt := toks[m]
						if isGitLongOptAbbrev(gt, "--upload-pack") || isGitLongOptAbbrev(gt, "--exec") ||
							((t == "ls-remote" || t == "clone") && strings.HasPrefix(gt, "-") && !strings.HasPrefix(gt, "--") && strings.ContainsRune(gt[1:], 'u')) {
							return fmt.Sprintf("Delivery-Muster \"git %s %s\" in %s-Code ist im Modus enforce blockiert", t, gt, interpreter)
						}
					}
				}
				if t == "config" {
					for m := k + 1; m < len(toks) && m <= k+4; m++ {
						if isForbiddenGitConfigKey(strings.ToLower(toks[m])) {
							return fmt.Sprintf("Config-Muster \"git config %s\" in %s-Code ist im Modus enforce blockiert", toks[m], interpreter)
						}
					}
				}
				break
			}
		}
		if base == "gh" {
			k := idx + 1
			for k < len(toks) && k <= idx+6 && strings.HasPrefix(toks[k], "-") {
				if toks[k] == "-R" || toks[k] == "--repo" || toks[k] == "--hostname" {
					k += 2
					continue
				}
				k++
			}
			if k < len(toks) {
				grp := toks[k]
				if grp == "api" {
					return fmt.Sprintf("Delivery-Muster \"gh api\" in %s-Code ist im Modus enforce blockiert", interpreter)
				}
				if k+1 < len(toks) {
					act := toks[k+1]
					if (grp == "pr" && (act == "create" || act == "new" || act == "merge" || act == "ready")) ||
						(grp == "release" && (act == "create" || act == "new" || act == "upload" || act == "edit")) ||
						(grp == "repo" && (act == "sync" || act == "create" || act == "new")) ||
						(grp == "workflow" && act == "run") ||
						(grp == "alias" && (act == "set" || act == "import")) {
						return fmt.Sprintf("Delivery-Muster \"gh %s %s\" in %s-Code ist im Modus enforce blockiert", grp, act, interpreter)
					}
				}
			}
		}
	}
	return ""
}

func extractShellVarName(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '['); idx > 0 && strings.HasSuffix(s, "]") {
		s = s[:idx]
	}
	return s
}

// protectedShellEnvVars ist die zentrale Menge geschützter Shell- und Umgebungsvariablen
// im Modus enforce: Config-/Pfad-Overrides, Laufzeit-/Suchpfade, sämtliche von der
// interaktiven PTY-Shell ausgewerteten Prompt-/Mail-Variablen (PROMPT_COMMAND, PS0–PS4,
// MAIL, MAILPATH, MAILCHECK) sowie eingebaute Integer-/Statusvariablen.
var protectedShellEnvVars = map[string]bool{
	"HOME":                true,
	"XDG_CONFIG_HOME":     true,
	"GH_REPO":             true,
	"GH_CONFIG_DIR":       true,
	"GH_HOST":             true,
	"PATH":                true,
	"CDPATH":              true,
	"IFS":                 true,
	"BASH_ENV":            true,
	"ENV":                 true,
	"SHELLOPTS":           true,
	"BASHOPTS":            true,
	"BASH_LOADABLES_PATH": true,
	"PROMPT_COMMAND":      true,
	"PS0":                 true,
	"PS1":                 true,
	"PS2":                 true,
	"PS3":                 true,
	"PS4":                 true,
	"MAIL":                true,
	"MAILPATH":            true,
	"MAILCHECK":           true,
	"RANDOM":              true,
	"SRANDOM":             true,
	"SECONDS":             true,
	"LINENO":              true,
	"HISTCMD":             true,
	"BASHPID":             true,
	"BASH_SUBSHELL":       true,
	"EPOCHSECONDS":        true,
	"EPOCHREALTIME":       true,
	"UID":                 true,
	"EUID":                true,
	"PPID":                true,
	"PAGER":               true,
	"EDITOR":              true,
	"VISUAL":              true,
	"SSH_ASKPASS":         true,
}

func isProtectedShellEnvVar(name string) bool {
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, "GIT_") ||
		strings.HasPrefix(name, "LD_") ||
		strings.HasPrefix(name, "DYLD_") ||
		strings.HasPrefix(name, "S0LITE_") ||
		strings.HasPrefix(name, "BASH_FUNC_") {
		return true
	}
	return protectedShellEnvVars[name]
}

func checkShellVarSubscript(raw, label string) string {
	s := strings.TrimSpace(raw)
	idx := strings.IndexByte(s, '[')
	if idx < 0 {
		return ""
	}
	sub, endIdx, ok := scanBalancedBracketSubscript(s, idx)
	if !ok || endIdx != len(s) {
		return fmt.Sprintf("ungeschlossenes oder ungültiges Array-Subskript bei %s ist im Modus enforce blockiert", label)
	}
	trimmed := strings.TrimSpace(sub)
	if trimmed == "@" || trimmed == "*" {
		return ""
	}
	return checkArithExpr(sub, label)
}

func scanBalancedBracketSubscript(s string, start int) (string, int, bool) {
	n := len(s)
	if start < 0 || start >= n || s[start] != '[' {
		return "", 0, false
	}
	depth := 1
	i := start + 1
	for i < n {
		switch s[i] {
		case '\\':
			if i+1 < n {
				i += 2
			} else {
				i++
			}
		case '\'':
			i++
			end := strings.IndexByte(s[i:], '\'')
			if end < 0 {
				return "", 0, false
			}
			i += end + 1
		case '"':
			i++
			closed := false
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", 0, false
			}
		case '[':
			depth++
			i++
		case ']':
			depth--
			if depth == 0 {
				subStart := start + 1
				return s[subStart:i], i + 1, true
			}
			i++
		default:
			i++
		}
	}
	return "", 0, false
}

func splitShellAssignText(raw string) (name string, subscript string, hasSubscript bool, rhs string, hasEq bool, errMsg string) {
	s := strings.TrimSpace(raw)
	n := len(s)
	if n == 0 {
		return "", "", false, "", false, ""
	}
	i := 0
	if isShellVarStart(s[0]) {
		i = 1
		for i < n && isShellVarCont(s[i]) {
			i++
		}
		name = s[:i]
	} else {
		left, right, eq := strings.Cut(s, "=")
		left = strings.TrimSuffix(strings.TrimSpace(left), "+")
		return extractShellVarName(left), "", false, right, eq, ""
	}
	if i < n && s[i] == '[' {
		sub, nextIdx, ok := scanBalancedBracketSubscript(s, i)
		if !ok {
			return name, "", false, "", false, "ungeschlossenes Array-Subskript"
		}
		subscript = sub
		hasSubscript = true
		i = nextIdx
	}
	if i < n && s[i] == '+' && i+1 < n && s[i+1] == '=' {
		i++
	}
	if i < n && s[i] == '=' {
		hasEq = true
		rhsStart := i + 1
		rhs = s[rhsStart:]
		return name, subscript, hasSubscript, rhs, hasEq, ""
	}
	return name, subscript, hasSubscript, "", false, ""
}

func checkUnsafeValueString(val, label string) string {
	if strings.Contains(val, "$(") {
		return fmt.Sprintf("Kommando-Substitution \"$(\" im Wert bei %s ist im Modus enforce blockiert", label)
	}
	if strings.ContainsRune(val, '`') {
		return fmt.Sprintf("Backtick-Substitution im Wert bei %s ist im Modus enforce blockiert", label)
	}
	if strings.ContainsRune(val, '[') {
		return fmt.Sprintf("Subskript-Zeichen \"[\" im Wert bei %s ist im Modus enforce blockiert", label)
	}
	return ""
}

func checkAssignSubscriptAndRHS(a envAssign, label string) string {
	if a.hasSubscript {
		if a.subscriptDynamic {
			return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s ist im Modus enforce blockiert", label)
		}
		if reason := checkArithExpr(a.subscript, label); reason != "" {
			return reason
		}
	}
	if a.hasANSI {
		return "ANSI-C-Zeichenkette in Zuweisung ist im Modus enforce blockiert"
	}
	if a.rhs != "" {
		if reason := checkArithMutationStatic(a.rhs, "Zuweisung"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkBareEnvAssignments(assigns []envAssign) string {
	for _, a := range assigns {
		if isProtectedShellEnvVar(a.name) {
			return fmt.Sprintf("Setzen der geschützten Shell-Variable %s ist im Modus enforce blockiert", a.name)
		}
		if reason := checkAssignSubscriptAndRHS(a, "Array-Subskript"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkAliasInvocation(args []shellWord) string {
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer alias-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "-p" || a.value == "--" {
			continue
		}
		if strings.Contains(a.value, "=") {
			return "Setzen von Shell-Aliasen (alias) ist im Modus enforce blockiert"
		}
	}
	return ""
}

func checkEnableInvocation(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer enable-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "-p" || a.value == "-a" || a.value == "-s" {
			continue
		}
		return "Ändern von Shell-Builtins (enable) ist im Modus enforce blockiert"
	}
	return ""
}

func checkHashInvocation(args []shellWord) string {
	for _, w := range args {
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() {
			return "dynamischer hash-Aufruf ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		if val == "-p" || (!strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'p')) {
			return "Umleiten von Befehlspfaden über hash -p ist im Modus enforce blockiert"
		}
	}
	return ""
}

func checkTrapInvocation(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer trap-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "-p" || a.value == "-l" {
			continue
		}
		return "Setzen von Shell-Traps (trap) ist im Modus enforce blockiert"
	}
	return ""
}

func checkExportInvocation(args []shellWord) string {
	afterEnd := false
	for _, a := range args {
		if !afterEnd && !a.isDynamic() && a.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !a.isDynamic() && strings.HasPrefix(a.value, "-") && a.value != "-" {
			if strings.ContainsRune(a.value[1:], 'f') {
				return "Exportieren von Shell-Funktionen (export -f) ist im Modus enforce blockiert"
			}
			continue
		}
		if a.isEnvAssign {
			if isProtectedShellEnvVar(a.envName) {
				return fmt.Sprintf("Exportieren der geschützten Variable %s ist im Modus enforce blockiert", a.envName)
			}
			if reason := checkAssignSubscriptAndRHS(envAssignFromWord(a), "export Array-Subskript"); reason != "" {
				return reason
			}
			continue
		}
		if a.isDynamic() {
			return "dynamischer export-Aufruf ist im Modus enforce blockiert"
		}
		name, sub, hasSub, rhs, hasEq, subErr := splitShellAssignText(a.value)
		if subErr != "" {
			return fmt.Sprintf("%s bei export ist im Modus enforce blockiert", subErr)
		}
		if isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Exportieren der geschützten Variable %s ist im Modus enforce blockiert", name)
		}
		if hasSub {
			if reason := checkArithExpr(sub, "export Array-Subskript"); reason != "" {
				return reason
			}
		}
		if hasEq && rhs != "" {
			if reason := checkArithMutationStatic(rhs, "export"); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func checkDeclareInvocation(cmdName string, args []shellWord) string {
	afterEnd := false
	hasExport := false
	hasGlobal := false
	hasNameref := false
	hasInteger := false
	hasPrintOnly := false
	for _, a := range args {
		if !afterEnd && !a.isDynamic() && a.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !a.isDynamic() && (strings.HasPrefix(a.value, "-") || strings.HasPrefix(a.value, "+")) && len(a.value) > 1 {
			flags := a.value[1:]
			if strings.HasPrefix(a.value, "-") {
				if strings.ContainsRune(flags, 'x') {
					hasExport = true
				}
				if strings.ContainsRune(flags, 'g') {
					hasGlobal = true
				}
				if strings.ContainsRune(flags, 'n') {
					hasNameref = true
				}
				if strings.ContainsRune(flags, 'i') {
					hasInteger = true
				}
				if strings.ContainsRune(flags, 'p') || strings.ContainsRune(flags, 'f') || strings.ContainsRune(flags, 'F') {
					hasPrintOnly = true
				}
			}
			continue
		}
		if a.isEnvAssign {
			if isProtectedShellEnvVar(a.envName) {
				return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", a.envName, cmdName)
			}
			if a.envHasSubscript {
				if a.envSubscriptDynamic {
					return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s Array-Subskript ist im Modus enforce blockiert", cmdName)
				}
				if reason := checkArithExpr(a.envSubscript, cmdName+" Array-Subskript"); reason != "" {
					return reason
				}
			}
			if hasNameref {
				if a.envValDynamic || isProtectedShellEnvVar(extractShellVarName(a.envRHS)) {
					return fmt.Sprintf("Nameref-Bindung über %s -n ist im Modus enforce blockiert", cmdName)
				}
				if reason := checkShellVarSubscript(a.envRHS, cmdName+" -n"); reason != "" {
					return reason
				}
			}
			if hasInteger {
				if a.envValDynamic {
					return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s -i ist im Modus enforce blockiert", cmdName)
				}
				if reason := checkArithExpr(a.envRHS, cmdName+" -i"); reason != "" {
					return reason
				}
			} else {
				if a.hasANSI {
					return fmt.Sprintf("ANSI-C-Zeichenkette bei %s ist im Modus enforce blockiert", cmdName)
				}
				if a.envRHS != "" {
					if reason := checkArithMutationStatic(a.envRHS, cmdName); reason != "" {
						return reason
					}
				}
			}
			continue
		}
		if a.isDynamic() {
			if hasExport || hasGlobal || hasNameref || hasInteger || !hasPrintOnly {
				return fmt.Sprintf("dynamischer %s-Aufruf ist im Modus enforce blockiert", cmdName)
			}
			continue
		}
		name, sub, hasSub, rhs, hasEq, subErr := splitShellAssignText(a.value)
		if subErr != "" {
			return fmt.Sprintf("%s bei %s ist im Modus enforce blockiert", subErr, cmdName)
		}
		if isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", name, cmdName)
		}
		if hasSub {
			if reason := checkArithExpr(sub, cmdName+" Array-Subskript"); reason != "" {
				return reason
			}
		}
		if hasNameref && hasEq {
			if isProtectedShellEnvVar(extractShellVarName(rhs)) {
				return fmt.Sprintf("Nameref-Bindung an geschützte Variable %s über %s -n ist im Modus enforce blockiert", extractShellVarName(rhs), cmdName)
			}
			if reason := checkShellVarSubscript(rhs, cmdName+" -n"); reason != "" {
				return reason
			}
		}
		if hasInteger && hasEq {
			if reason := checkArithExpr(rhs, cmdName+" -i"); reason != "" {
				return reason
			}
		} else if hasEq && rhs != "" {
			if reason := checkArithMutationStatic(rhs, cmdName); reason != "" {
				return reason
			}
		}
	}
	if hasNameref && !hasPrintOnly {
		return fmt.Sprintf("Setzen des Nameref-Attributs (-n) über %s ist im Modus enforce blockiert", cmdName)
	}
	if hasInteger && !hasPrintOnly {
		return fmt.Sprintf("Setzen des Integer-Attributs (-i) über %s ist im Modus enforce blockiert", cmdName)
	}
	return ""
}

func checkUnsetInvocation(args []shellWord) string {
	afterEnd := false
	funcOnly := false
	for _, a := range args {
		if !afterEnd && !a.isDynamic() && a.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !a.isDynamic() && strings.HasPrefix(a.value, "-") && a.value != "-" {
			if strings.ContainsRune(a.value[1:], 'f') && !strings.ContainsRune(a.value[1:], 'v') {
				funcOnly = true
			} else if strings.ContainsRune(a.value[1:], 'v') {
				funcOnly = false
			}
			continue
		}
		if funcOnly {
			continue
		}
		if a.isDynamic() {
			return "dynamischer unset-Aufruf ist im Modus enforce blockiert"
		}
		if name := extractShellVarName(a.value); isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Aufheben der geschützten Variable %s über unset ist im Modus enforce blockiert", name)
		}
		if reason := checkShellVarSubscript(a.value, "unset"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkReadInvocation(args []shellWord, st shellStmt) string {
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return "dynamischer read-Aufruf ist im Modus enforce blockiert"
		}
		val := w.value
		if val == "--" {
			i++
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		flags := val[1:]
		j := 0
		for j < len(flags) {
			ch := flags[j]
			switch ch {
			case 'e', 'r', 's':
				j++
			case 'a':
				var targetWord shellWord
				if j+1 < len(flags) {
					targetWord = shellWord{value: flags[j+1:]}
				} else {
					if i+1 >= len(args) {
						return "read -a ohne Zielvariable ist im Modus enforce blockiert"
					}
					i++
					targetWord = args[i]
				}
				if targetWord.isDynamic() {
					return "dynamische Zielvariable bei read -a ist im Modus enforce blockiert"
				}
				if name := extractShellVarName(targetWord.value); isProtectedShellEnvVar(name) {
					return fmt.Sprintf("Änderung der geschützten Variable %s über read -a ist im Modus enforce blockiert", name)
				}
				if reason := checkShellVarSubscript(targetWord.value, "read -a"); reason != "" {
					return reason
				}
				j = len(flags)
			case 'u':
				return "read -u (Eingabe aus Dateideskriptor) ist im Modus enforce blockiert"
			case 'd', 'i', 'n', 'N', 'p', 't':
				if j+1 < len(flags) {
					if ch == 'i' {
						if reason := checkUnsafeValueString(flags[j+1:], "read -i"); reason != "" {
							return reason
						}
					}
					j = len(flags)
				} else {
					if i+1 >= len(args) {
						return fmt.Sprintf("read-Option -%c ohne Wert ist im Modus enforce blockiert", ch)
					}
					i++
					if ch == 'i' {
						if args[i].hasANSI {
							return "ANSI-C-Zeichenkette bei read -i ist im Modus enforce blockiert"
						}
						if reason := checkUnsafeValueString(args[i].value, "read -i"); reason != "" {
							return reason
						}
					}
					j = len(flags)
				}
			default:
				return fmt.Sprintf("unbekannte read-Option %q ist im Modus enforce blockiert", val)
			}
		}
		i++
	}
	for _, w := range args[i:] {
		if w.isDynamic() {
			return "dynamische Zielvariable bei read ist im Modus enforce blockiert"
		}
		if name := extractShellVarName(w.value); isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über read ist im Modus enforce blockiert", name)
		}
		if reason := checkShellVarSubscript(w.value, "read"); reason != "" {
			return reason
		}
	}
	if st.hasFileInputRedir {
		return "Datei- oder FD-Eingabeumleitung bei read ist im Modus enforce blockiert"
	}
	for _, hs := range st.hereStrings {
		if hs.hasANSI {
			return "ANSI-C-Zeichenkette bei read ist im Modus enforce blockiert"
		}
		if reason := checkUnsafeValueString(hs.value, "read"); reason != "" {
			return reason
		}
	}
	for _, body := range st.heredocBodies {
		if reason := checkUnsafeValueString(body, "read"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkPrintfInvocation(args []shellWord) string {
	hasAssignTarget := false
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if val == "-v" {
			if w.isDynamic() {
				return "dynamische Zielvariable bei printf -v ist im Modus enforce blockiert"
			}
			if i+1 >= len(args) {
				return "printf -v ohne Zielvariable ist im Modus enforce blockiert"
			}
			target := args[i+1]
			if target.isDynamic() {
				return "dynamische Zielvariable bei printf -v ist im Modus enforce blockiert"
			}
			if name := extractShellVarName(target.value); isProtectedShellEnvVar(name) {
				return fmt.Sprintf("Änderung der geschützten Variable %s über printf -v ist im Modus enforce blockiert", name)
			}
			if reason := checkShellVarSubscript(target.value, "printf -v"); reason != "" {
				return reason
			}
			hasAssignTarget = true
			i += 2
			continue
		}
		if strings.HasPrefix(val, "-v") && len(val) > 2 {
			if w.isDynamic() {
				return "dynamische Zielvariable bei printf -v ist im Modus enforce blockiert"
			}
			if name := extractShellVarName(val[2:]); isProtectedShellEnvVar(name) {
				return fmt.Sprintf("Änderung der geschützten Variable %s über printf -v ist im Modus enforce blockiert", name)
			}
			if reason := checkShellVarSubscript(val[2:], "printf -v"); reason != "" {
				return reason
			}
			hasAssignTarget = true
			i++
			continue
		}
		if w.isDynamic() {
			return "dynamischer printf-Aufruf ist im Modus enforce blockiert"
		}
		break
	}
	if hasAssignTarget {
		for _, arg := range args[i:] {
			if arg.hasANSI {
				return "ANSI-C-Zeichenkette bei printf -v ist im Modus enforce blockiert"
			}
			if reason := checkUnsafeValueString(arg.value, "printf -v"); reason != "" {
				return reason
			}
			if decoded, hasEsc := decodePrintfEscapes(arg.value, false); hasEsc {
				if reason := checkUnsafeValueString(decoded, "printf -v"); reason != "" {
					return reason
				}
			}
			if decoded, hasEsc := decodePrintfEscapes(arg.value, true); hasEsc {
				if reason := checkUnsafeValueString(decoded, "printf -v"); reason != "" {
					return reason
				}
			}
		}
	}
	return ""
}

func decodePrintfEscapes(s string, skipLeadingZero bool) (string, bool) {
	if !strings.ContainsRune(s, '\\') {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] != '\\' || i+1 >= n {
			b.WriteByte(s[i])
			continue
		}
		next := s[i+1]
		switch {
		case next == '\\':
			b.WriteByte('\\')
			changed = true
			i++
		case next == 'x':
			val := 0
			digits := 0
			j := i + 2
			for j < n && digits < 2 {
				d, ok := parseHexDigit(s[j])
				if !ok {
					break
				}
				val = val*16 + d
				digits++
				j++
			}
			if digits > 0 {
				b.WriteByte(byte(val))
				changed = true
				i = j - 1
			} else {
				b.WriteByte('\\')
			}
		case next == 'u' || next == 'U':
			maxDigits := 4
			if next == 'U' {
				maxDigits = 8
			}
			var val rune
			digits := 0
			j := i + 2
			for j < n && digits < maxDigits {
				d, ok := parseHexDigit(s[j])
				if !ok {
					break
				}
				val = val*16 + rune(d)
				digits++
				j++
			}
			if digits > 0 {
				b.WriteRune(val)
				changed = true
				i = j - 1
			} else {
				b.WriteByte('\\')
			}
		case next >= '0' && next <= '7':
			val := 0
			digits := 0
			j := i + 1
			if skipLeadingZero && next == '0' && j+1 < n && s[j+1] >= '0' && s[j+1] <= '7' {
				j++
			}
			for j < n && digits < 3 && s[j] >= '0' && s[j] <= '7' {
				val = val*8 + int(s[j]-'0')
				digits++
				j++
			}
			b.WriteByte(byte(val))
			changed = true
			i = j - 1
		default:
			b.WriteByte('\\')
		}
	}
	return b.String(), changed
}

func parseHexDigit(c byte) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	default:
		return 0, false
	}
}

func checkMapfileInvocation(cmdName string, args []shellWord, st shellStmt) string {
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return fmt.Sprintf("dynamischer %s-Aufruf ist im Modus enforce blockiert", cmdName)
		}
		val := w.value
		if val == "--" {
			i++
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		flags := val[1:]
		j := 0
		for j < len(flags) {
			ch := flags[j]
			switch ch {
			case 't':
				j++
			case 'C':
				var cbWord shellWord
				if j+1 < len(flags) {
					cbWord = shellWord{value: flags[j+1:]}
				} else {
					if i+1 >= len(args) {
						return fmt.Sprintf("%s-Option -C ohne Callback ist im Modus enforce blockiert", cmdName)
					}
					i++
					cbWord = args[i]
				}
				if cbWord.isDynamic() {
					return fmt.Sprintf("dynamischer Callback bei %s -C ist im Modus enforce blockiert", cmdName)
				}
				if subIntent, reason := analyzeShellScript(cbWord.value, true); reason != "" {
					return reason
				} else if subIntent != nil {
					return fmt.Sprintf("Delivery-Konstrukt über %s -C (%s) ist im Modus enforce blockiert", cmdName, subIntent.CommandLabel)
				}
				j = len(flags)
			case 'u':
				return fmt.Sprintf("%s -u (Eingabe aus Dateideskriptor) ist im Modus enforce blockiert", cmdName)
			case 'd', 'n', 'O', 's', 'c':
				if j+1 < len(flags) {
					j = len(flags)
				} else {
					if i+1 >= len(args) {
						return fmt.Sprintf("%s-Option -%c ohne Wert ist im Modus enforce blockiert", cmdName, ch)
					}
					i++
					j = len(flags)
				}
			default:
				return fmt.Sprintf("unbekannte %s-Option %q ist im Modus enforce blockiert", cmdName, val)
			}
		}
		i++
	}
	for _, w := range args[i:] {
		if w.isDynamic() {
			return fmt.Sprintf("dynamische Zielvariable bei %s ist im Modus enforce blockiert", cmdName)
		}
		if name := extractShellVarName(w.value); isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", name, cmdName)
		}
		if reason := checkShellVarSubscript(w.value, cmdName); reason != "" {
			return reason
		}
	}
	if st.hasFileInputRedir {
		return fmt.Sprintf("Datei- oder FD-Eingabeumleitung bei %s ist im Modus enforce blockiert", cmdName)
	}
	for _, hs := range st.hereStrings {
		if hs.hasANSI {
			return fmt.Sprintf("ANSI-C-Zeichenkette bei %s ist im Modus enforce blockiert", cmdName)
		}
		if reason := checkUnsafeValueString(hs.value, cmdName); reason != "" {
			return reason
		}
	}
	for _, body := range st.heredocBodies {
		if reason := checkUnsafeValueString(body, cmdName); reason != "" {
			return reason
		}
	}
	return ""
}

func checkGetoptsInvocation(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	i := 0
	if !args[0].isDynamic() && args[0].value == "--" {
		i = 1
	} else if args[0].isDynamic() {
		for k := 1; k < len(args) && k <= 2; k++ {
			if k == 1 && args[k].isDynamic() {
				return "dynamische Zielvariable bei getopts ist im Modus enforce blockiert"
			}
			if !args[k].isDynamic() {
				if name := extractShellVarName(args[k].value); isProtectedShellEnvVar(name) {
					return fmt.Sprintf("Änderung der geschützten Variable %s über getopts ist im Modus enforce blockiert", name)
				}
				if reason := checkShellVarSubscript(args[k].value, "getopts"); reason != "" {
					return reason
				}
			}
		}
		return ""
	}
	if i+1 >= len(args) {
		return ""
	}
	target := args[i+1]
	if target.isDynamic() {
		return "dynamische Zielvariable bei getopts ist im Modus enforce blockiert"
	}
	if name := extractShellVarName(target.value); isProtectedShellEnvVar(name) {
		return fmt.Sprintf("Änderung der geschützten Variable %s über getopts ist im Modus enforce blockiert", name)
	}
	if reason := checkShellVarSubscript(target.value, "getopts"); reason != "" {
		return reason
	}
	return ""
}

func checkLetInvocation(args []shellWord) string {
	i := 0
	if len(args) > 0 && !args[0].isDynamic() && args[0].value == "--" {
		i = 1
	}
	for _, w := range args[i:] {
		if w.isDynamic() {
			return "dynamischer let-Aufruf ist im Modus enforce blockiert"
		}
		if reason := checkArithExpr(w.value, "let"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkWaitInvocation(args []shellWord) string {
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() {
			return "dynamischer wait-Aufruf ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		flags := val[1:]
		j := 0
		for j < len(flags) {
			ch := flags[j]
			switch ch {
			case 'f', 'n':
				j++
			case 'p':
				var targetWord shellWord
				if j+1 < len(flags) {
					targetWord = shellWord{value: flags[j+1:]}
				} else {
					if i+1 >= len(args) {
						return "wait -p ohne Zielvariable ist im Modus enforce blockiert"
					}
					i++
					targetWord = args[i]
				}
				if targetWord.isDynamic() {
					return "dynamische Zielvariable bei wait -p ist im Modus enforce blockiert"
				}
				if name := extractShellVarName(targetWord.value); isProtectedShellEnvVar(name) {
					return fmt.Sprintf("Änderung der geschützten Variable %s über wait -p ist im Modus enforce blockiert", name)
				}
				if reason := checkShellVarSubscript(targetWord.value, "wait -p"); reason != "" {
					return reason
				}
				j = len(flags)
			default:
				return fmt.Sprintf("unbekannte wait-Option %q ist im Modus enforce blockiert", val)
			}
		}
		i++
	}
	return ""
}

type arithTokenKind int

const (
	arithIdent arithTokenKind = iota
	arithNum
	arithAssignOp
	arithIncDec
	arithLBracket
	arithRBracket
	arithOtherOp
)

type arithToken struct {
	kind arithTokenKind
	text string
}

func checkArithExpr(expr, label string) string {
	return checkArithExprWithMode(expr, label, false)
}

func checkArithMutationStatic(expr, label string) string {
	return checkArithExprWithMode(expr, label, true)
}

func checkArithExprWithMode(expr, label string, allowDynamic bool) string {
	s := strings.ReplaceAll(strings.ReplaceAll(expr, "\\\r\n", ""), "\\\n", "")
	n := len(s)
	toks := make([]arithToken, 0, 8)
	i := 0
	for i < n {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			i++
			continue
		}
		if ch == '$' || ch == '`' {
			if !allowDynamic {
				return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s ist im Modus enforce blockiert", label)
			}
			toks = append(toks, arithToken{kind: arithOtherOp, text: s[i : i+1]})
			i++
			continue
		}
		if isShellVarStart(ch) {
			j := i + 1
			for j < n && isShellVarCont(s[j]) {
				j++
			}
			toks = append(toks, arithToken{kind: arithIdent, text: s[i:j]})
			i = j
			continue
		}
		if ch >= '0' && ch <= '9' {
			j := i + 1
			for j < n && (isShellVarCont(s[j]) || s[j] == '#' || s[j] == '@') {
				j++
			}
			toks = append(toks, arithToken{kind: arithNum, text: s[i:j]})
			i = j
			continue
		}
		if i+2 < n {
			three := s[i : i+3]
			if three == "<<=" || three == ">>=" {
				toks = append(toks, arithToken{kind: arithAssignOp, text: three})
				i += 3
				continue
			}
		}
		if i+1 < n {
			two := s[i : i+2]
			switch two {
			case "++", "--":
				toks = append(toks, arithToken{kind: arithIncDec, text: two})
				i += 2
				continue
			case "+=", "-=", "*=", "/=", "%=", "&=", "^=", "|=":
				toks = append(toks, arithToken{kind: arithAssignOp, text: two})
				i += 2
				continue
			case "==", "!=", "<=", ">=", "<<", ">>", "&&", "||", "**":
				toks = append(toks, arithToken{kind: arithOtherOp, text: two})
				i += 2
				continue
			}
		}
		switch ch {
		case '=':
			toks = append(toks, arithToken{kind: arithAssignOp, text: "="})
		case '[':
			toks = append(toks, arithToken{kind: arithLBracket, text: "["})
		case ']':
			toks = append(toks, arithToken{kind: arithRBracket, text: "]"})
		default:
			toks = append(toks, arithToken{kind: arithOtherOp, text: s[i : i+1]})
		}
		i++
	}

	for k, tok := range toks {
		if tok.kind != arithIdent || !isProtectedShellEnvVar(tok.text) {
			continue
		}
		if k > 0 && toks[k-1].kind == arithIncDec {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", tok.text, label)
		}
		nextIdx := k + 1
		if nextIdx < len(toks) && toks[nextIdx].kind == arithLBracket {
			depth := 1
			nextIdx++
			for nextIdx < len(toks) && depth > 0 {
				switch toks[nextIdx].kind {
				case arithLBracket:
					depth++
				case arithRBracket:
					depth--
				}
				nextIdx++
			}
			if depth != 0 {
				if allowDynamic {
					continue
				}
				return fmt.Sprintf("ungeschlossener Array-Index bei %s ist im Modus enforce blockiert", label)
			}
		}
		if nextIdx < len(toks) && (toks[nextIdx].kind == arithAssignOp || toks[nextIdx].kind == arithIncDec) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", tok.text, label)
		}
	}
	if allowDynamic {
		return checkUnsafeValueString(expr, label)
	}
	for _, tok := range toks {
		if tok.kind == arithIdent {
			return fmt.Sprintf("Bezeichner %q in arithmetischem Ausdruck bei %s ist im Modus enforce blockiert", tok.text, label)
		}
		if tok.kind == arithLBracket || tok.kind == arithRBracket {
			return fmt.Sprintf("Array-Subskript in arithmetischem Ausdruck bei %s ist im Modus enforce blockiert", label)
		}
	}
	return ""
}

func isCondArithBinaryOp(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "-eq", "-ne", "-lt", "-le", "-gt", "-ge":
		return true
	default:
		return false
	}
}

func isCondNonArithBinaryOp(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "==", "=", "!=", "=~", "<", ">", "-ef", "-nt", "-ot":
		return true
	default:
		return false
	}
}

func isCondBinaryOp(w shellWord) bool {
	return isCondArithBinaryOp(w) || isCondNonArithBinaryOp(w)
}

func isCondUnaryOp(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	if len(w.value) != 2 || w.value[0] != '-' {
		return false
	}
	switch w.value[1] {
	case 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'k', 'p', 'r', 's', 't', 'u', 'w', 'x',
		'G', 'L', 'N', 'O', 'S', 'o', 'v', 'R', 'z', 'n':
		return true
	default:
		return false
	}
}

func isCondLogicOrClose(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "&&", "||", ")":
		return true
	default:
		return false
	}
}

type condParser struct {
	words []shellWord
	pos   int
}

func (p *condParser) parseOr() string {
	if err := p.parseAnd(); err != "" {
		return err
	}
	for p.pos < len(p.words) && !p.words[p.pos].anyQuoted && !p.words[p.pos].isDynamic() && p.words[p.pos].value == "||" {
		p.pos++
		if err := p.parseAnd(); err != "" {
			return err
		}
	}
	return ""
}

func (p *condParser) parseAnd() string {
	if err := p.parseNot(); err != "" {
		return err
	}
	for p.pos < len(p.words) && !p.words[p.pos].anyQuoted && !p.words[p.pos].isDynamic() && p.words[p.pos].value == "&&" {
		p.pos++
		if err := p.parseNot(); err != "" {
			return err
		}
	}
	return ""
}

func (p *condParser) parseNot() string {
	for p.pos < len(p.words) && !p.words[p.pos].anyQuoted && !p.words[p.pos].isDynamic() && p.words[p.pos].value == "!" {
		if p.pos+2 < len(p.words) && isCondBinaryOp(p.words[p.pos+1]) && !isCondLogicOrClose(p.words[p.pos+2]) {
			break
		}
		p.pos++
	}
	return p.parsePrimary()
}

func (p *condParser) parsePrimary() string {
	if p.pos >= len(p.words) {
		return "unvollständiger bedingter Ausdruck [[ ... ]] ist im Modus enforce blockiert"
	}
	cur := p.words[p.pos]
	if !cur.anyQuoted && !cur.isDynamic() && cur.value == "(" {
		p.pos++
		if err := p.parseOr(); err != "" {
			return err
		}
		if p.pos >= len(p.words) || p.words[p.pos].anyQuoted || p.words[p.pos].isDynamic() || p.words[p.pos].value != ")" {
			return "ungeschlossene Klammer in [[ ... ]] ist im Modus enforce blockiert"
		}
		p.pos++
		return ""
	}
	if p.pos+2 < len(p.words) && isCondBinaryOp(p.words[p.pos+1]) && !isCondLogicOrClose(p.words[p.pos+2]) {
		lhs := p.words[p.pos]
		op := p.words[p.pos+1]
		rhs := p.words[p.pos+2]
		p.pos += 3
		if isCondArithBinaryOp(op) {
			if lhs.isDynamic() {
				return "dynamischer arithmetischer Ausdruck bei [[ ... ]] ist im Modus enforce blockiert"
			}
			if err := checkArithExpr(lhs.value, "[[ ... ]]"); err != "" {
				return err
			}
			if rhs.isDynamic() {
				return "dynamischer arithmetischer Ausdruck bei [[ ... ]] ist im Modus enforce blockiert"
			}
			if err := checkArithExpr(rhs.value, "[[ ... ]]"); err != "" {
				return err
			}
		}
		return ""
	}
	if isCondUnaryOp(cur) && p.pos+1 < len(p.words) && !isCondLogicOrClose(p.words[p.pos+1]) {
		arg := p.words[p.pos+1]
		p.pos += 2
		if cur.value == "-v" || cur.value == "-R" {
			if arg.isDynamic() {
				return fmt.Sprintf("dynamischer Operand bei [[ %s ... ]] ist im Modus enforce blockiert", cur.value)
			}
			if err := checkShellVarSubscript(arg.value, "[[ "+cur.value+" ]]"); err != "" {
				return err
			}
		}
		return ""
	}
	if !isCondLogicOrClose(cur) {
		p.pos++
		return ""
	}
	return "unerwartetes Token in [[ ... ]] ist im Modus enforce blockiert"
}

func checkDoubleBracketCond(words []shellWord) string {
	if len(words) == 0 {
		return ""
	}
	p := &condParser{words: words}
	if err := p.parseOr(); err != "" {
		return err
	}
	if p.pos != len(p.words) {
		return "unerwartetes Token in [[ ... ]] ist im Modus enforce blockiert"
	}
	return ""
}

func isTestBinaryOp(w shellWord) bool {
	if w.isDynamic() {
		return false
	}
	switch w.value {
	case "=", "==", "!=", "<", ">", "-eq", "-ne", "-lt", "-le", "-gt", "-ge", "-ef", "-nt", "-ot":
		return true
	default:
		return false
	}
}

func checkTestInvocation(cmdName string, args []shellWord) string {
	if cmdName == "[" && len(args) > 0 {
		last := args[len(args)-1]
		if !last.isDynamic() && last.value == "]" {
			args = args[:len(args)-1]
		}
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		if i > 0 && isTestBinaryOp(w) {
			i++
			continue
		}
		if w.isDynamic() {
			if !(i+1 < len(args) && isTestBinaryOp(args[i+1])) && i+1 < len(args) &&
				(args[i+1].isDynamic() || strings.ContainsRune(args[i+1].value, '[')) {
				return fmt.Sprintf("dynamischer Operand bei %s ist im Modus enforce blockiert", cmdName)
			}
			continue
		}
		if w.value == "-v" || w.value == "-R" {
			if i+2 < len(args) && isTestBinaryOp(args[i+1]) {
				continue
			}
			if i+1 < len(args) {
				target := args[i+1]
				if target.isDynamic() {
					return fmt.Sprintf("dynamischer Operand bei %s %s ist im Modus enforce blockiert", cmdName, w.value)
				}
				if reason := checkShellVarSubscript(target.value, cmdName+" "+w.value); reason != "" {
					return reason
				}
				i++
			}
		}
	}
	return ""
}

func checkSetInvocation(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && (val == "--" || val == "-") {
			break
		}
		if w.isDynamic() {
			return "dynamischer set-Aufruf ist im Modus enforce blockiert"
		}
		if val == "-a" || (strings.HasPrefix(val, "-") && !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'a')) {
			return "set -a (allexport) ist im Modus enforce blockiert"
		}
		if val == "-o" {
			if i+1 < len(args) {
				next := args[i+1]
				if next.isDynamic() || strings.EqualFold(strings.TrimSpace(next.value), "allexport") {
					return "set -o allexport ist im Modus enforce blockiert"
				}
				i++
			}
		}
	}
	return ""
}

func validateLiteralDirWord(w shellWord, label string) string {
	if w.isDynamic() {
		return fmt.Sprintf("dynamisches Verzeichnis bei %s ist im Modus enforce blockiert", label)
	}
	return validateLiteralDirString(w.value, label)
}

func validateLiteralDirString(dir, label string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" || trimmed == "-" || strings.HasPrefix(trimmed, "~") {
		return fmt.Sprintf("nicht eindeutiges Zielverzeichnis %q bei %s im Modus enforce blockiert", dir, label)
	}
	if strings.ContainsAny(dir, "*?[") {
		return fmt.Sprintf("Wildcards im Zielverzeichnis %q bei %s im Modus enforce blockiert", dir, label)
	}
	return ""
}

func parseLiteralCdDir(args []shellWord) (string, bool, string) {
	var pos []shellWord
	afterEnd := false
	physical := false
	for _, w := range args {
		if w.isDynamic() {
			return "", false, "dynamisches Ziel bei cd ist im Modus enforce blockiert"
		}
		if !afterEnd && w.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && strings.HasPrefix(w.value, "-") && w.value != "-" {
			if strings.HasPrefix(w.value, "--") {
				return "", false, fmt.Sprintf("nicht eindeutige cd-Option %q", w.value)
			}
			for j := 1; j < len(w.value); j++ {
				switch w.value[j] {
				case 'P':
					physical = true
				case 'L':
					physical = false
				case 'e':
				default:
					return "", false, fmt.Sprintf("nicht eindeutige cd-Option %q", w.value)
				}
			}
			continue
		}
		pos = append(pos, w)
	}
	if len(pos) != 1 {
		return "", false, "cd erfordert genau ein literales Zielverzeichnis"
	}
	if errMsg := validateLiteralDirWord(pos[0], "cd"); errMsg != "" {
		return "", false, errMsg
	}
	if !physical && pathHasDotDotSegment(pos[0].value) {
		return "", false, "logisches cd mit \"..\" ist wegen möglicher Symlink-Abweichung im Modus enforce blockiert (bitte absoluten Pfad oder cd -P verwenden)"
	}
	return pos[0].value, physical, ""
}

func isGitConfigOverrideEnv(name string) bool {
	if strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
		return true
	}
	switch name {
	case "HOME", "XDG_CONFIG_HOME",
		"GIT_CONFIG", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_EXEC_PATH":
		return true
	default:
		return false
	}
}

func checkGitConfigOverrideAssigns(assigns []envAssign, cmdLabel string) string {
	for _, a := range assigns {
		if isGitConfigOverrideEnv(a.name) {
			return fmt.Sprintf("Umgebungsvariable %s bei %s ist im Modus enforce blockiert", a.name, cmdLabel)
		}
		if a.dynamic && (a.name == "PATH" || strings.HasPrefix(a.name, "GIT_")) {
			return fmt.Sprintf("dynamische Zuweisung an %s ist im Modus enforce blockiert", a.name)
		}
		if reason := checkAssignSubscriptAndRHS(a, "Array-Subskript"); reason != "" {
			return reason
		}
	}
	return ""
}

// gitDashSubcommand erkennt Dashed-Git-Aufrufe (git-<subcommand>). Im Modus enforce
// gilt jeder Befehlsname mit Präfix "git-" fail-closed als Git-Subkommando; externe
// Werkzeuge (z. B. git-lfs, git-crypt, git-filter-repo) sowie nicht in
// isKnownNonDeliveryGitBuiltin gelistete Builtins werden daher strikt blockiert.
func gitDashSubcommand(cmdBase string) (string, bool) {
	if strings.HasPrefix(cmdBase, "git-") && len(cmdBase) > len("git-") {
		return strings.TrimPrefix(cmdBase, "git-"), true
	}
	return "", false
}

// isTrustedGitExecPathBinary prüft bei Dashed-Git-Aufrufen mit Pfadpräfix (z. B.
// /usr/lib/git-core/git-push), ob das Binary direkt im echten git --exec-path liegt.
// Relative oder beliebige andere Pfade (z. B. ./git-status, /tmp/git-push) werden
// fail-closed abgelehnt.
func isTrustedGitExecPathBinary(ctx context.Context, rawPath string) bool {
	if !strings.ContainsAny(rawPath, "/\\") {
		return true
	}
	if strings.ContainsRune(rawPath, '\\') || !filepath.IsAbs(rawPath) {
		return false
	}
	cleanPath := filepath.Clean(rawPath)
	if !strings.HasPrefix(filepath.Base(cleanPath), "git-") {
		return false
	}
	parentDir := filepath.Dir(cleanPath)
	if parentDir == "" || parentDir == "." || parentDir == cleanPath {
		return false
	}
	execPath := queryGitExecPath(ctx, "")
	if execPath == "" {
		return false
	}
	for _, execDir := range strings.Split(execPath, string(os.PathListSeparator)) {
		execDir = strings.TrimSpace(execDir)
		if execDir == "" || !filepath.IsAbs(execDir) {
			continue
		}
		if sameCanonicalPath(parentDir, execDir) {
			return true
		}
	}
	return false
}

func prependShellWord(val string, rest []shellWord) []shellWord {
	out := make([]shellWord, 0, len(rest)+1)
	out = append(out, shellWord{value: val})
	out = append(out, rest...)
	return out
}

func isBlockedGitDeliverySubcommand(sub string) bool {
	switch sub {
	case "send-email", "send-pack", "http-push", "subtree", "svn", "p4",
		"receive-pack", "upload-pack", "upload-archive",
		"imap-send", "request-pull", "cvsexportcommit", "cvsimport",
		"archimport", "quiltimport":
		return true
	default:
		return false
	}
}

func hasForbiddenGitEnv(assigns []envAssign) string {
	for _, a := range assigns {
		if a.name == "GIT_DIR" || a.name == "GIT_WORK_TREE" || a.name == "GIT_COMMON_DIR" ||
			a.name == "GIT_INDEX_FILE" || a.name == "GIT_NAMESPACE" ||
			a.name == "GIT_ALTERNATE_OBJECT_DIRECTORIES" || isGitConfigOverrideEnv(a.name) {
			return fmt.Sprintf("Umgebungsvariable %s ist im Modus enforce für Delivery-Kommandos blockiert", a.name)
		}
		if a.dynamic && (a.name == "PATH" || strings.HasPrefix(a.name, "GIT_") || strings.HasPrefix(a.name, "GH_")) {
			return fmt.Sprintf("dynamische Zuweisung an %s ist im Modus enforce blockiert", a.name)
		}
		if reason := checkAssignSubscriptAndRHS(a, "Array-Subskript"); reason != "" {
			return reason
		}
	}
	return ""
}

func hasForbiddenGhEnv(assigns []envAssign) string {
	if errMsg := hasForbiddenGitEnv(assigns); errMsg != "" {
		return errMsg
	}
	for _, a := range assigns {
		if a.name == "GH_REPO" || a.name == "GH_CONFIG_DIR" || a.name == "GH_HOST" {
			return fmt.Sprintf("Umgebungsvariable %s ist im Modus enforce für gh-Delivery-Kommandos blockiert", a.name)
		}
	}
	return ""
}

type gitCommandAnalysis struct {
	isDelivery          bool
	pendingAlias        bool
	hasSubcommand       bool
	dirChanges          []dirChange
	targetRef           string
	implicitPushRefspec bool
	pushRemote          string
	pushSafeRecurse     bool
	pushNoFollowTags    bool
	pushNoVerify        bool
	gitSubcommand       string
	gitSubArgs          []shellWord
	inlineAliases       map[string]string
	aliasVisited        map[string]bool
	aliasDepth          int
	forbiddenOptReason  string
	reason              string
}

func isCommandExecutingGitConfigKey(keyLower string) bool {
	switch keyLower {
	case "core.hookspath", "core.sshcommand", "core.pager", "core.editor",
		"core.fsmonitor", "core.askpass", "core.gitproxy",
		"sequence.editor", "diff.external", "credential.helper",
		"gpg.program", "gpg.ssh.defaultkeycommand",
		"sendemail.sendmailcmd", "web.browser":
		return true
	}
	if strings.HasPrefix(keyLower, "pager.") || strings.HasPrefix(keyLower, "filter.") || strings.HasPrefix(keyLower, "protocol.") {
		return true
	}
	if strings.HasPrefix(keyLower, "credential.") && strings.HasSuffix(keyLower, ".helper") {
		return true
	}
	if strings.HasPrefix(keyLower, "diff.") && (strings.HasSuffix(keyLower, ".command") || strings.HasSuffix(keyLower, ".textconv")) {
		return true
	}
	if strings.HasPrefix(keyLower, "merge.") && strings.HasSuffix(keyLower, ".driver") {
		return true
	}
	if strings.HasPrefix(keyLower, "gpg.") && strings.HasSuffix(keyLower, ".program") {
		return true
	}
	if (strings.HasPrefix(keyLower, "difftool.") || strings.HasPrefix(keyLower, "mergetool.") ||
		strings.HasPrefix(keyLower, "browser.") || strings.HasPrefix(keyLower, "man.") ||
		strings.HasPrefix(keyLower, "guitool.")) && strings.HasSuffix(keyLower, ".cmd") {
		return true
	}
	if strings.HasPrefix(keyLower, "remote.") && (strings.HasSuffix(keyLower, ".uploadpack") || strings.HasSuffix(keyLower, ".receivepack")) {
		return true
	}
	if strings.HasPrefix(keyLower, "submodule.") && strings.HasSuffix(keyLower, ".update") {
		return true
	}
	return false
}

func isForbiddenGitConfigKey(keyLower string) bool {
	if isCommandExecutingGitConfigKey(keyLower) {
		return true
	}
	if strings.HasPrefix(keyLower, "alias.") || strings.HasPrefix(keyLower, "push.") || strings.HasPrefix(keyLower, "includeif.") {
		return true
	}
	if strings.HasPrefix(keyLower, "remote.") && (strings.HasSuffix(keyLower, ".push") ||
		strings.HasSuffix(keyLower, ".mirror") || strings.HasSuffix(keyLower, ".url") || strings.HasSuffix(keyLower, ".pushurl")) {
		return true
	}
	if strings.HasPrefix(keyLower, "url.") && (strings.HasSuffix(keyLower, ".insteadof") || strings.HasSuffix(keyLower, ".pushinsteadof")) {
		return true
	}
	switch keyLower {
	case "core.worktree", "include.path", "submodule.recurse":
		return true
	default:
		return false
	}
}

func inspectGitInlineConfigOpt(rawKV string) (aliasName string, aliasVal string, isAlias bool, immediateErr string, deliveryErr string) {
	key, val, hasEq := strings.Cut(rawKV, "=")
	keyLower := strings.ToLower(strings.TrimSpace(key))
	if strings.HasPrefix(keyLower, "alias.") {
		name := strings.TrimPrefix(keyLower, "alias.")
		if name == "" || strings.ContainsAny(name, " \t\n") || !hasEq || !isValidGitAliasConfigKey(name) {
			return "", "", false, fmt.Sprintf("ungültige git -c Alias-Definition %q ist im Modus enforce blockiert", rawKV), ""
		}
		trimmedLeft := strings.TrimLeft(val, " \t\n\r\v\f")
		if trimmedLeft == "" {
			return "", "", false, fmt.Sprintf("leerer Git-Alias alias.%s ist im Modus enforce blockiert", name), ""
		}
		if strings.HasPrefix(trimmedLeft, "!") {
			return "", "", false, fmt.Sprintf("Git-Shell-Alias alias.%s ist im Modus enforce blockiert", name), ""
		}
		return name, trimmedLeft, true, "", ""
	}
	if keyLower == "include.path" || strings.HasPrefix(keyLower, "includeif.") || isCommandExecutingGitConfigKey(keyLower) {
		return "", "", false, fmt.Sprintf("git -c %s ist im Modus enforce blockiert", keyLower), ""
	}
	if keyLower == "core.worktree" {
		return "", "", false, "", "-c core.worktree ist im Modus enforce bei Delivery-Kommandos blockiert"
	}
	if strings.HasPrefix(keyLower, "push.") || strings.HasPrefix(keyLower, "remote.") ||
		keyLower == "submodule.recurse" ||
		(strings.HasPrefix(keyLower, "url.") && (strings.HasSuffix(keyLower, ".insteadof") || strings.HasSuffix(keyLower, ".pushinsteadof"))) {
		return "", "", false, "", fmt.Sprintf("-c %s ist im Modus enforce bei Delivery-Kommandos blockiert", keyLower)
	}
	return "", "", false, "", ""
}

func analyzeGitCommand(assigns []envAssign, envDirs []dirChange, args []shellWord, dashed bool) gitCommandAnalysis {
	return analyzeGitCommandWithAliases(assigns, envDirs, args, dashed, nil, nil, 0)
}

func analyzeGitCommandWithAliases(
	assigns []envAssign,
	envDirs []dirChange,
	args []shellWord,
	dashed bool,
	inheritedAliases map[string]string,
	inheritedVisited map[string]bool,
	aliasDepth int,
) gitCommandAnalysis {
	var out gitCommandAnalysis
	out.dirChanges = append(out.dirChanges, envDirs...)
	inlineAliases := maps.Clone(inheritedAliases)
	visited := maps.Clone(inheritedVisited)

	if reason := checkGitConfigOverrideAssigns(assigns, "git"); reason != "" {
		out.reason = reason
		return out
	}

	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value

		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && (strings.HasPrefix(val, "-") || i == 0) {
			out.reason = "dynamische Option oder Subkommando bei git ist im Modus enforce blockiert"
			return out
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}

		switch {
		case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
			out.reason = "git --git-dir ist im Modus enforce blockiert"
			return out
		case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
			out.reason = "git --work-tree ist im Modus enforce blockiert"
			return out
		case val == "--bare":
			out.reason = "git --bare ist im Modus enforce blockiert"
			return out
		case val == "-C":
			if i+1 >= len(args) {
				out.reason = "git -C ohne Verzeichnisangabe"
				return out
			}
			if errMsg := validateLiteralDirWord(args[i+1], "git -C"); errMsg != "" {
				out.reason = errMsg
				return out
			}
			out.dirChanges = append(out.dirChanges, dirChange{Path: args[i+1].value, Physical: true})
			i += 2
		case strings.HasPrefix(val, "-C") && len(val) > 2:
			dir := val[2:]
			if errMsg := validateLiteralDirString(dir, "git -C"); errMsg != "" {
				out.reason = errMsg
				return out
			}
			out.dirChanges = append(out.dirChanges, dirChange{Path: dir, Physical: true})
			i++
		case val == "--config-env" || strings.HasPrefix(val, "--config-env="):
			out.reason = "git --config-env ist im Modus enforce blockiert"
			return out
		case val == "--exec-path" || strings.HasPrefix(val, "--exec-path="):
			out.reason = "git --exec-path ist im Modus enforce blockiert"
			return out
		case val == "-c":
			if i+1 >= len(args) {
				out.reason = "git-Option \"-c\" ohne Wert"
				return out
			}
			if args[i+1].isDynamic() {
				out.reason = "dynamische git -c Option ist im Modus enforce blockiert"
				return out
			}
			aliasName, aliasVal, isAlias, immErr, delivErr := inspectGitInlineConfigOpt(args[i+1].value)
			if immErr != "" {
				out.reason = immErr
				return out
			}
			if isAlias {
				if inlineAliases == nil {
					inlineAliases = make(map[string]string)
				}
				inlineAliases[aliasName] = aliasVal
			}
			if delivErr != "" && out.forbiddenOptReason == "" {
				out.forbiddenOptReason = delivErr
			}
			i += 2
		case strings.HasPrefix(val, "-c") && len(val) > 2:
			if w.isDynamic() {
				out.reason = "dynamische git -c Option ist im Modus enforce blockiert"
				return out
			}
			aliasName, aliasVal, isAlias, immErr, delivErr := inspectGitInlineConfigOpt(val[2:])
			if immErr != "" {
				out.reason = immErr
				return out
			}
			if isAlias {
				if inlineAliases == nil {
					inlineAliases = make(map[string]string)
				}
				inlineAliases[aliasName] = aliasVal
			}
			if delivErr != "" && out.forbiddenOptReason == "" {
				out.forbiddenOptReason = delivErr
			}
			i++
		case val == "--namespace":
			if i+1 >= len(args) {
				out.reason = "git-Option \"--namespace\" ohne Wert"
				return out
			}
			if args[i+1].isDynamic() {
				out.reason = "dynamischer Wert für git-Option \"--namespace\" ist im Modus enforce blockiert"
				return out
			}
			out.forbiddenOptReason = "--namespace ist im Modus enforce bei Delivery-Kommandos blockiert"
			i += 2
		case strings.HasPrefix(val, "--namespace="):
			out.forbiddenOptReason = "--namespace ist im Modus enforce bei Delivery-Kommandos blockiert"
			i++
		case val == "--super-prefix" || val == "--attr-source" || val == "--shallow-file":
			if i+1 >= len(args) {
				out.reason = fmt.Sprintf("git-Option %q ohne Wert", val)
				return out
			}
			if args[i+1].isDynamic() {
				out.reason = fmt.Sprintf("dynamischer Wert für git-Option %q ist im Modus enforce blockiert", val)
				return out
			}
			i += 2
		case strings.HasPrefix(val, "--super-prefix=") || strings.HasPrefix(val, "--attr-source=") ||
			strings.HasPrefix(val, "--shallow-file=") || strings.HasPrefix(val, "--list-cmds="):
			i++
		case val == "--version" || val == "-v" || val == "--help" || val == "-h" ||
			val == "--html-path" || val == "--man-path" || val == "--info-path" ||
			val == "--paginate" || val == "-p" || val == "--no-pager" || val == "-P" ||
			val == "--no-replace-objects" ||
			val == "--literal-pathspecs" || val == "--glob-pathspecs" || val == "--noglob-pathspecs" ||
			val == "--icase-pathspecs" || val == "--no-optional-locks" || val == "--no-lazy-fetch" ||
			val == "--no-advice":
			i++
		default:
			out.reason = fmt.Sprintf("unbekannte globale git-Option %q ist im Modus enforce blockiert", val)
			return out
		}
	}

	if i >= len(args) {
		return out
	}
	sub := args[i]
	if sub.isDynamic() {
		out.reason = "dynamisches git-Subkommando ist im Modus enforce blockiert"
		return out
	}

	if strings.TrimSpace(sub.value) == "" {
		out.reason = "leeres git-Subkommando ist im Modus enforce blockiert"
		return out
	}
	out.hasSubcommand = true

	switch sub.value {
	case "push":
		out.isDelivery = true
		if envErr := hasForbiddenGitEnv(assigns); envErr != "" {
			out.reason = envErr
			return out
		}
		if out.forbiddenOptReason != "" {
			out.reason = out.forbiddenOptReason
			return out
		}
		pushRes := parseGitPushArgs(args[i+1:])
		if pushRes.errMsg != "" {
			out.reason = pushRes.errMsg
			return out
		}
		out.targetRef = pushRes.targetRef
		out.implicitPushRefspec = pushRes.implicitRefspec
		out.pushRemote = pushRes.remote
		out.pushSafeRecurse = pushRes.safeRecurse
		out.pushNoFollowTags = pushRes.noFollowTags
		out.pushNoVerify = pushRes.noVerify
		return out

	case "config":
		if cfgErr := checkGitConfigMutation(args[i+1:]); cfgErr != "" {
			out.reason = cfgErr
		}
		return out

	default:
		if isBlockedGitDeliverySubcommand(sub.value) {
			out.reason = fmt.Sprintf("git %s ist im Modus enforce blockiert", sub.value)
			return out
		}
		if isKnownNonDeliveryGitBuiltin(sub.value) {
			if builtinErr := checkNonDeliveryGitBuiltinArgs(sub.value, args[i+1:]); builtinErr != "" {
				out.reason = builtinErr
			}
			return out
		}
		if dashed {
			out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q (git-%s) ist im Modus enforce blockiert", sub.value, sub.value)
			return out
		}
		if binPath, ok := findGitSubcommandBinary(context.Background(), "", sub.value); ok {
			out.reason = fmt.Sprintf("externes Git-Subkommando %q (%s) ist im Modus enforce blockiert", "git "+sub.value, binPath)
			return out
		}
		if isGitBuiltinSubcommand(context.Background(), "", sub.value) {
			out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q (nicht freigegebenes Builtin) ist im Modus enforce blockiert", sub.value)
			return out
		}
		subKey := strings.ToLower(sub.value)
		if aliasVal, hasInline := inlineAliases[subKey]; hasInline && !gitSubcommandSearchDependsOnDir(context.Background()) {
			if visited[subKey] {
				out.reason = fmt.Sprintf("zyklischer Git-Alias alias.%s ist im Modus enforce blockiert", sub.value)
				return out
			}
			if aliasDepth >= maxGitAliasDepth {
				out.reason = fmt.Sprintf("Git-Alias alias.%s überschreitet die maximale Rekursionstiefe im Modus enforce", sub.value)
				return out
			}
			aliasWords, parseReason := parseGitAliasWords(sub.value, aliasVal)
			if parseReason != "" {
				out.reason = parseReason
				return out
			}
			nextVisited := maps.Clone(visited)
			if nextVisited == nil {
				nextVisited = make(map[string]bool)
			}
			nextVisited[subKey] = true
			expandedArgs := make([]shellWord, 0, len(aliasWords)+len(args[i+1:]))
			expandedArgs = append(expandedArgs, aliasWords...)
			expandedArgs = append(expandedArgs, args[i+1:]...)

			inner := analyzeGitCommandWithAliases(assigns, nil, expandedArgs, false, inlineAliases, nextVisited, aliasDepth+1)
			inner.dirChanges = append(out.dirChanges, inner.dirChanges...)
			if out.forbiddenOptReason != "" {
				if inner.forbiddenOptReason == "" {
					inner.forbiddenOptReason = out.forbiddenOptReason
				}
				if inner.isDelivery && inner.reason == "" {
					inner.reason = out.forbiddenOptReason
				}
			}
			return inner
		}
		if !isValidGitAliasConfigKey(sub.value) {
			out.reason = fmt.Sprintf("unbekanntes Git-Subkommando %q ohne aufgelösten Alias ist im Modus enforce blockiert", sub.value)
			return out
		}
		out.pendingAlias = true
		out.gitSubcommand = sub.value
		out.gitSubArgs = args[i+1:]
		out.inlineAliases = inlineAliases
		out.aliasVisited = visited
		out.aliasDepth = aliasDepth
		return out
	}
}

func checkGitConfigMutation(args []shellWord) string {
	var pos []shellWord
	afterEnd := false
	isReadOnly := false
	isWriteFlag := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !w.isDynamic() && strings.HasPrefix(val, "-") && val != "-" {
			switch {
			case val == "--edit" || val == "-e":
				return "git config --edit ist im Modus enforce blockiert"
			case val == "--get" || val == "--get-all" || val == "--get-regexp" || val == "--get-urlmatch" ||
				val == "--list" || val == "-l" || val == "--get-color" || val == "--get-colorbool" ||
				val == "--help" || val == "-h":
				isReadOnly = true
			case val == "--add" || val == "--replace-all" || val == "--unset" || val == "--unset-all" ||
				val == "--rename-section" || val == "--remove-section":
				isWriteFlag = true
			case val == "-f" || val == "--file" || val == "--blob" || val == "--type" ||
				val == "--default" || val == "--comment" || val == "--value":
				i++
			}
			continue
		}
		pos = append(pos, w)
	}

	if isReadOnly && !isWriteFlag {
		return ""
	}
	if len(pos) > 0 && !pos[0].isDynamic() {
		switch pos[0].value {
		case "list", "get":
			return ""
		case "edit":
			return "git config edit ist im Modus enforce blockiert"
		case "set", "unset":
			isWriteFlag = true
			pos = pos[1:]
		}
	}
	if !isWriteFlag && len(pos) < 2 {
		return ""
	}
	if len(pos) == 0 {
		return ""
	}
	if pos[0].isDynamic() {
		return "dynamischer Schlüssel bei git config ist im Modus enforce blockiert"
	}
	keyLower := strings.ToLower(strings.TrimSpace(pos[0].value))
	if isForbiddenGitConfigKey(keyLower) {
		return fmt.Sprintf("git config Änderung an %q ist im Modus enforce blockiert", pos[0].value)
	}
	return ""
}

// isKnownNonDeliveryGitBuiltin enthält die explizite Allowlist bekannter, nicht
// ausliefernder Git-Builtins für den Modus enforce. Nicht gelistete Builtins (z. B.
// annotate, credential, fast-export, hook) sowie externe git-*-Werkzeuge (z. B.
// git-lfs, git-crypt, git-filter-repo) werden fail-closed blockiert; diese Liste
// muss bei neuen Git-Versionen entsprechend gepflegt werden.
func isKnownNonDeliveryGitBuiltin(sub string) bool {
	switch sub {
	case "add", "am", "apply", "archive", "backfill", "bisect", "blame", "branch",
		"bugreport", "bundle", "cat-file", "check-attr", "check-ignore", "check-mailmap",
		"check-ref-format", "checkout", "cherry", "cherry-pick", "clean", "clone",
		"column", "commit", "commit-graph", "commit-tree", "count-objects", "describe",
		"diagnose", "diff", "diff-files", "diff-index", "diff-tree", "difftool",
		"fetch", "fmt-merge-msg", "for-each-ref", "format-patch", "fsck", "gc",
		"grep", "hash-object", "help", "init", "interpret-trailers", "log",
		"ls-files", "ls-remote", "ls-tree", "maintenance", "merge", "merge-base",
		"merge-file", "merge-index", "merge-tree", "mergetool", "mktree", "multi-pack-index",
		"mv", "name-rev", "notes", "pack-objects", "pack-refs", "patch-id", "prune",
		"pull", "range-diff", "read-tree", "rebase", "reflog", "remote", "repack",
		"replace", "replay", "rerere", "reset", "restore", "rev-list", "rev-parse",
		"revert", "rm", "shortlog", "show", "show-branch", "show-index", "show-ref",
		"sparse-checkout", "stage", "stash", "status", "stripspace", "submodule",
		"switch", "symbolic-ref", "tag", "unpack-file", "update-index", "update-ref",
		"var", "verify-commit", "verify-pack", "verify-tag", "version", "whatchanged",
		"worktree", "write-tree":
		return true
	default:
		return false
	}
}

func isDangerousGitTransportURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "ext::") || strings.HasPrefix(lower, "fd::")
}

func checkNonDeliveryGitBuiltinArgs(sub string, args []shellWord) string {
	switch sub {
	case "difftool", "mergetool":
		return fmt.Sprintf("git %s ist im Modus enforce blockiert", sub)
	case "grep":
		return checkGitGrepArgs(args)
	case "rebase":
		return checkGitRebaseArgs(args)
	case "submodule":
		return checkGitSubmoduleArgs(args)
	case "bisect":
		return checkGitBisectArgs(args)
	case "remote":
		return checkGitRemoteArgs(args)
	case "clone", "fetch", "pull", "ls-remote", "archive":
		return checkGitTransportBuiltinArgs(sub, args)
	default:
		return ""
	}
}

func isGitLongOptAbbrev(arg, fullOpt string) bool {
	if !strings.HasPrefix(arg, "--") {
		return false
	}
	name, _, _ := strings.Cut(arg, "=")
	if len(name) <= 2 {
		return false
	}
	return strings.HasPrefix(fullOpt, name)
}

func checkGitGrepArgs(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei git grep ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case isGitLongOptAbbrev(val, "--open-files-in-pager"):
			return fmt.Sprintf("git grep %s (--open-files-in-pager) ist im Modus enforce blockiert", val)
		case val == "-e" || val == "-f" || val == "-A" || val == "-B" || val == "-C" || val == "-m":
			i++
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'O':
					return fmt.Sprintf("git grep %s (-O/--open-files-in-pager) ist im Modus enforce blockiert", val)
				case 'e', 'f', 'A', 'B', 'C', 'm':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
		}
	}
	return ""
}

func checkGitRemoteArgs(args []shellWord) string {
	for _, w := range args {
		if isDangerousGitTransportURL(w.value) {
			return fmt.Sprintf("git remote mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", strings.TrimSpace(w.value))
		}
	}
	return ""
}

func checkGitRebaseArgs(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei git rebase ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case val == "-x" || isGitLongOptAbbrev(val, "--exec"):
			if strings.ContainsRune(val, '=') {
				_, cmdStr, _ := strings.Cut(val, "=")
				if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
					return reason
				} else if subIntent != nil {
					return fmt.Sprintf("Delivery-Konstrukt über git rebase --exec (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
				}
				continue
			}
			if i+1 >= len(args) {
				return fmt.Sprintf("git rebase %s ohne Kommando ist im Modus enforce blockiert", val)
			}
			next := args[i+1]
			if next.isDynamic() {
				return fmt.Sprintf("dynamisches Kommando bei git rebase %s ist im Modus enforce blockiert", val)
			}
			if subIntent, reason := analyzeShellScript(next.value, true); reason != "" {
				return reason
			} else if subIntent != nil {
				return fmt.Sprintf("Delivery-Konstrukt über git rebase %s (%s) ist im Modus enforce blockiert", val, subIntent.CommandLabel)
			}
			i++
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				switch flags[j] {
				case 'x':
					var cmdStr string
					if j+1 < len(flags) {
						cmdStr = flags[j+1:]
					} else {
						if i+1 >= len(args) {
							return "git rebase -x ohne Kommando ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamisches Kommando bei git rebase -x ist im Modus enforce blockiert"
						}
						cmdStr = args[i+1].value
						i++
					}
					if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
						return reason
					} else if subIntent != nil {
						return fmt.Sprintf("Delivery-Konstrukt über git rebase -x (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
					}
					j = len(flags)
				case 's', 'X', 'S', 'C':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
		}
	}
	return ""
}

func checkGitSubmoduleArgs(args []shellWord) string {
	for _, w := range args {
		if isDangerousGitTransportURL(w.value) {
			return fmt.Sprintf("git submodule mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", strings.TrimSpace(w.value))
		}
	}
	i := 0
	for i < len(args) {
		w := args[i]
		if !w.isDynamic() && w.value == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(w.value, "-") {
			return "dynamische Option bei git submodule ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(w.value, "-") || w.value == "-" {
			break
		}
		i++
	}
	if i >= len(args) {
		return ""
	}
	sub := args[i]
	if sub.isDynamic() {
		return "dynamisches Subkommando bei git submodule ist im Modus enforce blockiert"
	}
	if sub.value != "foreach" {
		return ""
	}
	j := i + 1
	for j < len(args) {
		w := args[j]
		if !w.isDynamic() && w.value == "--" {
			j++
			break
		}
		if w.isDynamic() && strings.HasPrefix(w.value, "-") {
			return "dynamische Option bei git submodule foreach ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(w.value, "-") || w.value == "-" {
			break
		}
		j++
	}
	if j >= len(args) {
		return ""
	}
	parts := make([]string, 0, len(args)-j)
	for _, w := range args[j:] {
		if w.isDynamic() {
			return "dynamisches Kommando bei git submodule foreach ist im Modus enforce blockiert"
		}
		parts = append(parts, w.value)
	}
	if subIntent, reason := analyzeShellScript(strings.Join(parts, " "), true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über git submodule foreach (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
	}
	return ""
}

func checkGitBisectArgs(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	if args[0].isDynamic() {
		return "dynamisches Subkommando bei git bisect ist im Modus enforce blockiert"
	}
	if args[0].value != "run" {
		return ""
	}
	if len(args) < 2 {
		return ""
	}
	return checkNestedCommandWords("git bisect run", nil, args[1:], 0)
}

func checkGitTransportBuiltinArgs(sub string, args []shellWord) string {
	for _, w := range args {
		val := strings.TrimSpace(w.value)
		if isDangerousGitTransportURL(val) {
			return fmt.Sprintf("git %s mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", sub, val)
		}
		if strings.HasPrefix(val, "--remote=") && isDangerousGitTransportURL(strings.TrimPrefix(val, "--remote=")) {
			return fmt.Sprintf("git %s mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", sub, val)
		}
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return fmt.Sprintf("dynamische Option bei git %s ist im Modus enforce blockiert", sub)
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch sub {
		case "archive":
			if isGitLongOptAbbrev(val, "--exec") {
				return fmt.Sprintf("git archive %s (--exec) ist im Modus enforce blockiert", val)
			}
		case "clone", "fetch", "pull", "ls-remote":
			if isGitLongOptAbbrev(val, "--upload-pack") {
				return fmt.Sprintf("git %s %s (--upload-pack) ist im Modus enforce blockiert", sub, val)
			}
			if sub == "ls-remote" && isGitLongOptAbbrev(val, "--exec") {
				return fmt.Sprintf("git ls-remote %s (--exec) ist im Modus enforce blockiert", val)
			}
			if sub == "ls-remote" && !strings.HasPrefix(val, "--") && len(val) > 1 {
				flags := val[1:]
				for j := 0; j < len(flags); j++ {
					switch flags[j] {
					case 'u':
						return fmt.Sprintf("git ls-remote %s (--upload-pack) ist im Modus enforce blockiert", val)
					case 'o':
						if j+1 >= len(flags) && i+1 < len(args) {
							i++
						}
						j = len(flags)
					}
				}
			}
			if sub == "clone" {
				if isGitLongOptAbbrev(val, "--config") {
					var rawKV string
					if strings.ContainsRune(val, '=') {
						_, rawKV, _ = strings.Cut(val, "=")
					} else {
						if i+1 >= len(args) {
							return "git clone --config ohne Wert ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamischer Wert bei git clone --config ist im Modus enforce blockiert"
						}
						rawKV = args[i+1].value
						i++
					}
					key, _, _ := strings.Cut(strings.TrimSpace(rawKV), "=")
					keyLower := strings.ToLower(strings.TrimSpace(key))
					if isForbiddenGitConfigKey(keyLower) {
						return fmt.Sprintf("git clone --config %s ist im Modus enforce blockiert", keyLower)
					}
				} else if !strings.HasPrefix(val, "--") && len(val) > 1 {
					flags := val[1:]
					for j := 0; j < len(flags); j++ {
						switch flags[j] {
						case 'u':
							return fmt.Sprintf("git clone %s (--upload-pack) ist im Modus enforce blockiert", val)
						case 'c':
							var rawKV string
							if j+1 < len(flags) {
								rawKV = flags[j+1:]
							} else {
								if i+1 >= len(args) {
									return "git clone -c ohne Wert ist im Modus enforce blockiert"
								}
								if args[i+1].isDynamic() {
									return "dynamischer Wert bei git clone -c ist im Modus enforce blockiert"
								}
								rawKV = args[i+1].value
								i++
							}
							key, _, _ := strings.Cut(strings.TrimSpace(rawKV), "=")
							keyLower := strings.ToLower(strings.TrimSpace(key))
							if isForbiddenGitConfigKey(keyLower) {
								return fmt.Sprintf("git clone -c %s ist im Modus enforce blockiert", keyLower)
							}
							j = len(flags)
						case 'b', 'o', 'j':
							if j+1 >= len(flags) && i+1 < len(args) {
								i++
							}
							j = len(flags)
						}
					}
				}
			}
		}
	}
	return ""
}

type gitPushArgsResult struct {
	targetRef       string
	implicitRefspec bool
	remote          string
	safeRecurse     bool
	noFollowTags    bool
	noVerify        bool
	errMsg          string
}

func parseGitPushArgs(args []shellWord) gitPushArgsResult {
	var pos []shellWord
	afterEnd := false
	hasRepoFlag := false
	repoFlagVal := ""
	safeRecurse := false
	noFollowTags := false
	noVerify := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.isDynamic() {
			return gitPushArgsResult{errMsg: "dynamisches Argument bei git push ist im Modus enforce blockiert"}
		}
		val := w.value
		if !afterEnd && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && strings.HasPrefix(val, "-") && val != "-" {
			switch {
			case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
				return gitPushArgsResult{errMsg: "--git-dir ist bei git push im Modus enforce blockiert"}
			case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
				return gitPushArgsResult{errMsg: "--work-tree ist bei git push im Modus enforce blockiert"}
			case val == "--all":
				return gitPushArgsResult{errMsg: "git push --all ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"}
			case val == "--mirror":
				return gitPushArgsResult{errMsg: "git push --mirror ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"}
			case val == "--tags":
				return gitPushArgsResult{errMsg: "git push --tags ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"}
			case val == "--follow-tags":
				return gitPushArgsResult{errMsg: "git push --follow-tags ist im Modus enforce wegen zusätzlicher Tag-Refs blockiert"}
			case val == "--no-follow-tags":
				noFollowTags = true
			case val == "--recurse-submodules":
				return gitPushArgsResult{errMsg: "git push --recurse-submodules ohne sicheren Modus (=no/=check) ist im Modus enforce blockiert"}
			case val == "--no-recurse-submodules":
				safeRecurse = true
			case strings.HasPrefix(val, "--recurse-submodules="):
				subMode := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(val, "--recurse-submodules=")))
				if subMode != "no" && subMode != "check" {
					return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s ist im Modus enforce wegen unverifizierter Submodul-Pushes blockiert", val)}
				}
				safeRecurse = true
			case val == "--delete" || val == "-d":
				return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s ist im Modus enforce blockiert", val)}
			case !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'd'):
				return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s (delete) ist im Modus enforce blockiert", val)}
			case val == "--repo":
				if i+1 >= len(args) {
					return gitPushArgsResult{errMsg: "git push --repo ohne Wert"}
				}
				if args[i+1].isDynamic() {
					return gitPushArgsResult{errMsg: "dynamisches --repo bei git push ist im Modus enforce blockiert"}
				}
				hasRepoFlag = true
				repoFlagVal = strings.TrimSpace(args[i+1].value)
				i++
			case strings.HasPrefix(val, "--repo="):
				hasRepoFlag = true
				repoFlagVal = strings.TrimSpace(strings.TrimPrefix(val, "--repo="))
			case val == "--receive-pack" || strings.HasPrefix(val, "--receive-pack=") ||
				val == "--exec" || strings.HasPrefix(val, "--exec="):
				return gitPushArgsResult{errMsg: fmt.Sprintf("git push %s ist im Modus enforce blockiert", val)}
			case val == "-o" || val == "--push-option":
				if i+1 >= len(args) {
					return gitPushArgsResult{errMsg: fmt.Sprintf("git push Option %q ohne Wert", val)}
				}
				if args[i+1].isDynamic() {
					return gitPushArgsResult{errMsg: fmt.Sprintf("dynamischer Wert für git push %s ist im Modus enforce blockiert", val)}
				}
				i++
			case val == "--no-verify":
				noVerify = true
			case val == "--verify":
				noVerify = false
			case strings.HasPrefix(val, "-o") && len(val) > 2:
			case strings.HasPrefix(val, "--push-option=") || strings.HasPrefix(val, "--signed=") ||
				strings.HasPrefix(val, "--force-with-lease="):
			case val == "-f" || val == "--force" || val == "--force-with-lease" || val == "--force-if-includes" ||
				val == "-u" || val == "--set-upstream" || val == "-n" || val == "--dry-run" ||
				val == "-v" || val == "--verbose" || val == "-q" || val == "--quiet" ||
				val == "--porcelain" || val == "--progress" || val == "--no-progress" ||
				val == "--atomic" || val == "--no-atomic" ||
				val == "--signed" || val == "--no-signed" || val == "--thin" || val == "--no-thin" ||
				val == "--ipv4" || val == "-4" || val == "--ipv6" || val == "-6":
			case !strings.HasPrefix(val, "--") && len(val) > 2 && isValidPushShortFlagCluster(val[1:]):
			default:
				return gitPushArgsResult{errMsg: fmt.Sprintf("unbekannte Option %q bei git push ist im Modus enforce blockiert", val)}
			}
			continue
		}
		pos = append(pos, w)
	}

	if hasRepoFlag && len(pos) > 0 {
		return gitPushArgsResult{errMsg: "Kombination aus --repo und Positionsargumenten bei git push ist nicht eindeutig"}
	}

	switch len(pos) {
	case 0:
		if hasRepoFlag && isDangerousGitTransportURL(repoFlagVal) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("git push mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", repoFlagVal)}
		}
		if hasRepoFlag && (repoFlagVal == "" || strings.ContainsAny(repoFlagVal, "*?[")) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Ziel-Repository %q bei git push --repo ist nicht eindeutig", repoFlagVal)}
		}
		return gitPushArgsResult{
			targetRef:       "HEAD",
			implicitRefspec: true,
			remote:          repoFlagVal,
			safeRecurse:     safeRecurse,
			noFollowTags:    noFollowTags,
			noVerify:        noVerify,
		}
	case 1:
		repo := strings.TrimSpace(pos[0].value)
		if isDangerousGitTransportURL(repo) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("git push mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", repo)}
		}
		if repo == "" || pos[0].hasWildcard || strings.ContainsAny(repo, "*?[") {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Ziel-Repository %q bei git push ist nicht eindeutig", pos[0].value)}
		}
		if strings.HasPrefix(repo, ":") || strings.HasPrefix(repo, "+:") {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", repo)}
		}
		if strings.Contains(repo, ":") && !looksLikeRemoteURL(repo) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Zielargument %q bei git push ist ohne explizites Remote nicht eindeutig", repo)}
		}
		return gitPushArgsResult{
			targetRef:       "HEAD",
			implicitRefspec: true,
			remote:          repo,
			safeRecurse:     safeRecurse,
			noFollowTags:    noFollowTags,
			noVerify:        noVerify,
		}
	case 2:
		repo := strings.TrimSpace(pos[0].value)
		if isDangerousGitTransportURL(repo) {
			return gitPushArgsResult{errMsg: fmt.Sprintf("git push mit gefährlichem Transport-Präfix (%s) ist im Modus enforce blockiert", repo)}
		}
		if repo == "" || pos[0].hasWildcard || strings.ContainsAny(repo, "*?[") {
			return gitPushArgsResult{errMsg: fmt.Sprintf("Ziel-Repository %q bei git push ist nicht eindeutig", pos[0].value)}
		}
		ref, refErr := parseGitPushRefspec(pos[1])
		return gitPushArgsResult{
			targetRef:       ref,
			implicitRefspec: false,
			remote:          repo,
			safeRecurse:     safeRecurse,
			noFollowTags:    noFollowTags,
			noVerify:        noVerify,
			errMsg:          refErr,
		}
	default:
		return gitPushArgsResult{errMsg: "mehrere Ziel-Refs bei git push sind im Modus enforce nicht eindeutig"}
	}
}

func isValidPushShortFlagCluster(cluster string) bool {
	for i := 0; i < len(cluster); i++ {
		switch cluster[i] {
		case 'f', 'u', 'n', 'v', 'q', '4', '6':
		default:
			return false
		}
	}
	return true
}

func looksLikeRemoteURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	if at := strings.IndexByte(s, '@'); at > 0 {
		if colon := strings.IndexByte(s[at+1:], ':'); colon > 0 {
			return true
		}
	}
	return false
}

func parseGitPushRefspec(w shellWord) (string, string) {
	if w.hasWildcard || strings.ContainsAny(w.value, "*?[") {
		return "", fmt.Sprintf("Wildcard in Push-Refspec %q ist im Modus enforce blockiert", w.value)
	}
	spec := strings.TrimSpace(w.value)
	spec = strings.TrimPrefix(spec, "+")
	if spec == "" {
		return "", "leere Push-Refspec ist im Modus enforce blockiert"
	}
	if strings.HasPrefix(spec, ":") {
		return "", fmt.Sprintf("Push-Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", w.value)
	}
	if src, dst, hasColon := strings.Cut(spec, ":"); hasColon {
		if strings.TrimSpace(src) == "" {
			return "", fmt.Sprintf("Push-Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", w.value)
		}
		if strings.TrimSpace(dst) == "" || strings.Contains(dst, ":") {
			return "", fmt.Sprintf("ungültige oder mehrdeutige Push-Refspec %q", w.value)
		}
		spec = strings.TrimSpace(src)
	}
	if _, err := validateDeliveryTargetRef(spec); err != nil {
		return "", err.Error()
	}
	return spec, ""
}

func validateDeliveryTargetRef(ref string) (string, error) {
	clean, err := validateGitRef("Ziel-Ref", ref)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(clean, "*?[:") || strings.Contains(clean, "..") || strings.Contains(clean, "@{") {
		return "", fmt.Errorf("Ziel-Ref %q enthält nicht eindeutige Muster oder Bereichsoperatoren", ref)
	}
	return clean, nil
}

func isKnownGhBuiltin(group string) bool {
	switch group {
	case "alias", "api", "attestation", "auth", "browse", "cache", "codespace",
		"completion", "config", "copilot", "extension", "gist", "gpg-key",
		"help", "issue", "label", "org", "pr", "project", "release", "repo",
		"ruleset", "run", "search", "secret", "ssh-key", "status", "variable",
		"version", "workflow":
		return true
	default:
		return false
	}
}

func ghFlagTakesValue(label, flag string) bool {
	switch label {
	case "gh pr create", "gh pr new":
		switch flag {
		case "-t", "--title", "-b", "--body", "-F", "--body-file", "-B", "--base",
			"-a", "--assignee", "-l", "--label", "-m", "--milestone", "-p", "--project",
			"-r", "--reviewer", "-T", "--template", "--recover":
			return true
		}
	case "gh pr merge":
		switch flag {
		case "-b", "--body", "-F", "--body-file", "-t", "--subject",
			"--match-head-commit", "--author-email":
			return true
		}
	case "gh release create", "gh release new":
		switch flag {
		case "-t", "--title", "-n", "--notes", "-F", "--notes-file",
			"--notes-start-tag", "--discussion-category":
			return true
		}
	}
	return false
}

func analyzeGhCommand(assigns []envAssign, _ []dirChange, args []shellWord) (isDelivery bool, label string, targetRef string, releaseTag string, reason string) {
	hasRepoFlag := false
	repoFlagName := ""

	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return false, "", "", "", "dynamische Option bei gh ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		switch {
		case val == "-R" || val == "--repo":
			if i+1 >= len(args) {
				return false, "", "", "", fmt.Sprintf("gh-Option %q ohne Wert", val)
			}
			if args[i+1].isDynamic() {
				return false, "", "", "", "dynamisches --repo bei gh ist im Modus enforce blockiert"
			}
			hasRepoFlag = true
			repoFlagName = val
			i += 2
			continue
		case strings.HasPrefix(val, "--repo=") || strings.HasPrefix(val, "-R=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
			hasRepoFlag = true
			repoFlagName = val
			i++
			continue
		}
		i++
	}

	if i >= len(args) {
		return false, "", "", "", ""
	}
	group := args[i]
	if group.isDynamic() {
		return false, "", "", "", "dynamisches gh-Subkommando ist im Modus enforce blockiert"
	}
	if group.value == "alias" {
		if i+1 < len(args) {
			act := args[i+1]
			if act.isDynamic() || act.value == "set" || act.value == "import" {
				return false, "", "", "", fmt.Sprintf("gh alias %s ist im Modus enforce blockiert", act.value)
			}
		}
		return false, "", "", "", ""
	}
	if !isKnownGhBuiltin(group.value) {
		return false, "", "", "", fmt.Sprintf("unbekanntes gh-Subkommando oder gh-Alias %q ist im Modus enforce blockiert", group.value)
	}
	if group.value == "api" {
		if apiErr := checkGhApiInvocation(args[i+1:]); apiErr != "" {
			return false, "gh api", "", "", apiErr
		}
		return false, "", "", "", ""
	}
	if group.value == "workflow" {
		if i+1 < len(args) {
			act := args[i+1]
			if act.isDynamic() {
				return false, "", "", "", "dynamische gh-workflow-Aktion ist im Modus enforce blockiert"
			}
			if act.value == "run" {
				return false, "gh workflow run", "", "", "gh workflow run ist im Modus enforce blockiert"
			}
		}
		return false, "", "", "", ""
	}
	if group.value == "repo" {
		if i+1 < len(args) {
			act := args[i+1]
			if act.isDynamic() {
				return false, "", "", "", "dynamische gh-repo-Aktion ist im Modus enforce blockiert"
			}
			switch act.value {
			case "sync":
				return false, "gh repo sync", "", "", "gh repo sync ist im Modus enforce blockiert"
			case "create", "new":
				if pushErr := checkGhRepoCreatePush(args[i+2:]); pushErr != "" {
					return false, "gh repo " + act.value, "", "", pushErr
				}
			}
		}
		return false, "", "", "", ""
	}
	if group.value != "pr" && group.value != "release" {
		return false, "", "", "", ""
	}
	if i+1 >= len(args) {
		return false, "", "", "", ""
	}
	action := args[i+1]
	if action.isDynamic() {
		return false, "", "", "", fmt.Sprintf("dynamische gh-%s-Aktion ist im Modus enforce blockiert", group.value)
	}
	if group.value == "release" && action.value == "edit" {
		if editErr := checkGhReleaseEditInvocation(args[i+2:]); editErr != "" {
			return false, "gh release edit", "", "", editErr
		}
		return false, "", "", "", ""
	}
	if group.value == "pr" && action.value == "ready" {
		if isUndo, readyErr := checkGhPrReadyUndo(args[i+2:]); readyErr != "" {
			return false, "gh pr ready", "", "", readyErr
		} else if isUndo {
			return false, "", "", "", ""
		}
	}

	isDeliv := (group.value == "pr" && (action.value == "create" || action.value == "new" || action.value == "merge" || action.value == "ready")) ||
		(group.value == "release" && (action.value == "create" || action.value == "new" || action.value == "upload"))
	if !isDeliv {
		return false, "", "", "", ""
	}

	label = "gh " + group.value + " " + action.value
	if envErr := hasForbiddenGhEnv(assigns); envErr != "" {
		return true, label, "", "", envErr
	}
	if hasRepoFlag {
		return true, label, "", "", fmt.Sprintf("%s: explizites Ziel-Repository (%s) ist im Modus enforce wegen nicht eindeutiger Repo-Bindung blockiert", label, repoFlagName)
	}

	ref, relTag, errMsg := parseGhDeliveryRefArgs(label, args[i+2:])
	if errMsg != "" {
		return true, label, "", "", errMsg
	}
	return true, label, ref, relTag, ""
}

func parseGhDeliveryRefArgs(label string, args []shellWord) (string, string, string) {
	var headRef string
	var targetRef string
	var positionalArgs []string
	afterEnd := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "", "", fmt.Sprintf("dynamische Substitution bei %s ist im Modus enforce blockiert", label)
		}
		val := w.value
		if !afterEnd && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd {
			switch {
			case val == "--head" || val == "-H":
				if i+1 >= len(args) {
					return "", "", fmt.Sprintf("%s: Option %s ohne Ref-Wert", label, val)
				}
				next := args[i+1]
				if next.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei %s ist im Modus enforce blockiert", label, val)
				}
				if errMsg := assignUniqueRef(&headRef, next, label, val); errMsg != "" {
					return "", "", errMsg
				}
				i++
				continue

			case strings.HasPrefix(val, "--head=") || strings.HasPrefix(val, "-H="):
				if w.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --head ist im Modus enforce blockiert", label)
				}
				_, rawRef, _ := strings.Cut(val, "=")
				if errMsg := assignUniqueRef(&headRef, shellWord{value: rawRef, hasWildcard: w.hasWildcard}, label, "--head"); errMsg != "" {
					return "", "", errMsg
				}
				continue

			case strings.HasPrefix(val, "-H") && len(val) > 2:
				if w.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei -H ist im Modus enforce blockiert", label)
				}
				if errMsg := assignUniqueRef(&headRef, shellWord{value: val[2:], hasWildcard: w.hasWildcard}, label, "-H"); errMsg != "" {
					return "", "", errMsg
				}
				continue

			case val == "--target":
				if i+1 >= len(args) {
					return "", "", fmt.Sprintf("%s: Option --target ohne Ref-Wert", label)
				}
				next := args[i+1]
				if next.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --target ist im Modus enforce blockiert", label)
				}
				if errMsg := assignUniqueRef(&targetRef, next, label, "--target"); errMsg != "" {
					return "", "", errMsg
				}
				i++
				continue

			case strings.HasPrefix(val, "--target="):
				if w.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --target ist im Modus enforce blockiert", label)
				}
				rawRef := strings.TrimPrefix(val, "--target=")
				if errMsg := assignUniqueRef(&targetRef, shellWord{value: rawRef, hasWildcard: w.hasWildcard}, label, "--target"); errMsg != "" {
					return "", "", errMsg
				}
				continue

			case val == "--repo" || val == "-R" || strings.HasPrefix(val, "--repo=") || strings.HasPrefix(val, "-R=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
				return "", "", fmt.Sprintf("%s: explizites Ziel-Repository (%s) ist im Modus enforce wegen nicht eindeutiger Repo-Bindung blockiert", label, val)

			case ghFlagTakesValue(label, val):
				if i+1 >= len(args) {
					return "", "", fmt.Sprintf("%s: Option %s ohne Wert", label, val)
				}
				next := args[i+1]
				if next.hasCmdSub || next.hasANSI {
					return "", "", fmt.Sprintf("dynamische Substitution bei %s %s ist im Modus enforce blockiert", label, val)
				}
				if val == "--match-head-commit" && next.isDynamic() {
					return "", "", fmt.Sprintf("%s: dynamischer Wert bei --match-head-commit ist im Modus enforce blockiert", label)
				}
				i++
				continue

			case strings.HasPrefix(val, "-") && val != "-":
				continue
			}
		}

		// Positionsargument: bei variabler Expansion oder Wildcards in Ref/Tag blockieren.
		if w.isDynamic() {
			return "", "", fmt.Sprintf("%s: dynamisches Positionsargument ist im Modus enforce blockiert", label)
		}
		if w.hasWildcard || strings.ContainsAny(val, "*?[") {
			return "", "", fmt.Sprintf("%s: Wildcards in Zielargument %q sind im Modus enforce blockiert", label, val)
		}
		positionalArgs = append(positionalArgs, val)
	}

	if headRef != "" && targetRef != "" && headRef != targetRef {
		return "", "", fmt.Sprintf("%s: widersprüchliche Ziel-Refs (--head=%q, --target=%q)", label, headRef, targetRef)
	}
	switch label {
	case "gh pr merge", "gh pr ready":
		if len(positionalArgs) > 0 {
			return "", "", fmt.Sprintf("%s mit explizitem PR-Ziel %q ist im Modus enforce wegen nicht eindeutig verifizierbarer PR-Head-Ref blockiert", label, positionalArgs[0])
		}
	case "gh release create", "gh release new", "gh release upload":
		releaseTag := ""
		if len(positionalArgs) > 0 {
			cleanTag, tagErr := validateDeliveryTargetRef(positionalArgs[0])
			if tagErr != nil {
				return "", "", fmt.Sprintf("%s: ungültiger Tag %q: %v", label, positionalArgs[0], tagErr)
			}
			releaseTag = cleanTag
		}
		if targetRef != "" {
			return targetRef, releaseTag, ""
		}
		if headRef != "" {
			return headRef, releaseTag, ""
		}
		return "", releaseTag, ""
	}
	if headRef != "" {
		return headRef, "", ""
	}
	if targetRef != "" {
		return targetRef, "", ""
	}
	return "HEAD", "", ""
}

func checkGhApiInvocation(args []shellWord) string {
	afterEnd := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "dynamische Substitution bei gh api ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if afterEnd {
			continue
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return "dynamische Option bei gh api ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		switch {
		case val == "-X" || val == "--method":
			if i+1 >= len(args) {
				return fmt.Sprintf("gh api %s ohne HTTP-Methode ist im Modus enforce blockiert", val)
			}
			next := args[i+1]
			if next.isDynamic() {
				return fmt.Sprintf("dynamische HTTP-Methode bei gh api %s ist im Modus enforce blockiert", val)
			}
			if !strings.EqualFold(strings.TrimSpace(next.value), "GET") {
				return fmt.Sprintf("gh api mit nicht lesender HTTP-Methode %q ist im Modus enforce blockiert", next.value)
			}
			i++
		case strings.HasPrefix(val, "--method=") || strings.HasPrefix(val, "-X="):
			_, method, _ := strings.Cut(val, "=")
			if !strings.EqualFold(strings.TrimSpace(method), "GET") {
				return fmt.Sprintf("gh api mit nicht lesender HTTP-Methode %q ist im Modus enforce blockiert", method)
			}
		case val == "-f" || val == "-F" || val == "--field" || val == "--raw-field" ||
			strings.HasPrefix(val, "--field=") || strings.HasPrefix(val, "--raw-field="):
			return fmt.Sprintf("gh api mit Schreibfeld (%s) ist im Modus enforce blockiert", val)
		case val == "--input" || strings.HasPrefix(val, "--input="):
			return fmt.Sprintf("gh api mit Eingabedaten (%s) ist im Modus enforce blockiert", val)
		case val == "--header" || val == "--jq" || val == "--template" || val == "--hostname" ||
			val == "--cache" || val == "--preview":
			if i+1 < len(args) {
				i++
			}
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			flags := val[1:]
			for j := 0; j < len(flags); j++ {
				ch := flags[j]
				switch ch {
				case 'f', 'F':
					return fmt.Sprintf("gh api mit Schreibfeld (%s) ist im Modus enforce blockiert", val)
				case 'X':
					var method string
					if j+1 < len(flags) {
						method = flags[j+1:]
					} else {
						if i+1 >= len(args) {
							return "gh api -X ohne HTTP-Methode ist im Modus enforce blockiert"
						}
						if args[i+1].isDynamic() {
							return "dynamische HTTP-Methode bei gh api -X ist im Modus enforce blockiert"
						}
						method = args[i+1].value
						i++
					}
					if !strings.EqualFold(strings.TrimSpace(method), "GET") {
						return fmt.Sprintf("gh api mit nicht lesender HTTP-Methode %q ist im Modus enforce blockiert", method)
					}
					j = len(flags)
				case 'H', 'q', 't', 'p':
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					j = len(flags)
				}
			}
		}
	}
	return ""
}

func checkGhReleaseEditInvocation(args []shellWord) string {
	afterEnd := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "dynamische Substitution bei gh release edit ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if afterEnd {
			continue
		}
		if w.isDynamic() {
			return "dynamisches Argument bei gh release edit ist im Modus enforce blockiert"
		}
		switch {
		case strings.HasPrefix(val, "--draft="):
			raw := strings.TrimSpace(strings.TrimPrefix(val, "--draft="))
			if b, err := strconv.ParseBool(raw); err != nil || !b {
				return "gh release edit --draft=false (Veröffentlichen eines Draft-Releases) ist im Modus enforce blockiert"
			}
		case val == "--draft":
			if i+1 < len(args) {
				next := args[i+1]
				if next.isDynamic() {
					return "gh release edit --draft=false (Veröffentlichen eines Draft-Releases) ist im Modus enforce blockiert"
				}
				if b, err := strconv.ParseBool(strings.TrimSpace(next.value)); err == nil && !b {
					return "gh release edit --draft=false (Veröffentlichen eines Draft-Releases) ist im Modus enforce blockiert"
				}
			}
		case val == "-t" || val == "--title" || val == "-n" || val == "--notes" || val == "-F" || val == "--notes-file" ||
			val == "--tag" || val == "--target" || val == "--discussion-category" || val == "-R" || val == "--repo":
			if i+1 < len(args) {
				if args[i+1].hasCmdSub || args[i+1].hasANSI {
					return "dynamische Substitution bei gh release edit ist im Modus enforce blockiert"
				}
				i++
			}
		}
	}
	return ""
}

func checkGhRepoCreatePush(args []shellWord) string {
	afterEnd := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "dynamische Substitution bei gh repo create ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && !w.isDynamic() && val == "--" {
			afterEnd = true
			continue
		}
		if afterEnd {
			continue
		}
		if w.isDynamic() {
			return "dynamisches Argument bei gh repo create ist im Modus enforce blockiert"
		}
		switch {
		case val == "--push":
			return "gh repo create --push ist im Modus enforce blockiert"
		case strings.HasPrefix(val, "--push="):
			raw := strings.TrimSpace(strings.TrimPrefix(val, "--push="))
			if b, err := strconv.ParseBool(raw); err != nil || b {
				return fmt.Sprintf("gh repo create %s ist im Modus enforce blockiert", val)
			}
		case val == "-d" || val == "--description" || val == "-g" || val == "--gitignore" ||
			val == "-h" || val == "--homepage" || val == "-l" || val == "--license" ||
			val == "-p" || val == "--template" || val == "-r" || val == "--remote" ||
			val == "-s" || val == "--source" || val == "-t" || val == "--team":
			if i+1 < len(args) {
				if args[i+1].hasCmdSub || args[i+1].hasANSI {
					return "dynamische Substitution bei gh repo create ist im Modus enforce blockiert"
				}
				i++
			}
		}
	}
	return ""
}

func checkGhPrReadyUndo(args []shellWord) (bool, string) {
	hasUndo := false
	for _, w := range args {
		if w.hasCmdSub || w.hasANSI {
			return false, "dynamische Substitution bei gh pr ready ist im Modus enforce blockiert"
		}
		if !w.isDynamic() && w.value == "--" {
			break
		}
		if w.isDynamic() && strings.HasPrefix(w.value, "-") {
			return false, "dynamische Option bei gh pr ready ist im Modus enforce blockiert"
		}
		if w.value == "--undo" || strings.EqualFold(w.value, "--undo=true") || w.value == "--undo=1" {
			hasUndo = true
		}
	}
	return hasUndo, ""
}

func assignUniqueRef(dst *string, w shellWord, label, flag string) string {
	if w.hasWildcard || strings.ContainsAny(w.value, "*?[") {
		return fmt.Sprintf("%s: Wildcards in %s %q sind im Modus enforce blockiert", label, flag, w.value)
	}
	clean, err := validateDeliveryTargetRef(w.value)
	if err != nil {
		return fmt.Sprintf("%s: ungültige Ref bei %s: %v", label, flag, err)
	}
	if *dst != "" && *dst != clean {
		return fmt.Sprintf("%s: mehrfache widersprüchliche %s-Angaben (%q vs %q)", label, flag, *dst, clean)
	}
	*dst = clean
	return ""
}

func parseShellStatements(src string) ([]shellStmt, error) {
	type pendingHeredoc struct {
		delim     string
		stripTabs bool
		quoted    bool
		stmtIdx   int
	}
	var stmts []shellStmt
	var cur shellStmt
	var pending []pendingHeredoc
	expectRedirTarget := false
	expectHereString := false
	inSubshellDepth := 0
	inBraceGroup := false
	lastWordEnd := -1

	flushStmt := func(sep string) {
		if sep == "&" || len(cur.words) > 0 || len(cur.cmdSubs) > 0 || len(cur.arithExprs) > 0 || len(cur.blockReasons) > 0 || len(cur.condExprs) > 0 || len(cur.heredocBodies) > 0 || len(cur.hereStrings) > 0 || cur.hasInputRedir || cur.hasSubshell || cur.hasCompound {
			cur.sepAfter = sep
			stmts = append(stmts, cur)
		}
		nextPipe := sep == "|" || sep == "|&"
		cur = shellStmt{
			pipeFromPrev: nextPipe,
			hasSubshell:  inSubshellDepth > 0,
			hasCompound:  inBraceGroup,
		}
		expectRedirTarget = false
		expectHereString = false
		lastWordEnd = -1
	}

	n := len(src)
	i := 0
	for i < n {
		// Whitespace (außer \n).
		if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' {
			i++
			continue
		}
		// Zeilenfortsetzung \<newline>.
		if src[i] == '\\' && i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n')) {
			if src[i+1] == '\r' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		// Kommentar am Wortanfang.
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		// Newline-Trenner + ggf. Heredoc-Bodies einlesen.
		if src[i] == '\n' {
			flushStmt("\n")
			i++
			for _, hd := range pending {
				nextPos, body, err := readHeredocBody(src, i, hd.delim, hd.stripTabs)
				if err != nil {
					return nil, err
				}
				i = nextPos
				if hd.stmtIdx >= 0 && hd.stmtIdx < len(stmts) {
					stmts[hd.stmtIdx].heredocBodies = append(stmts[hd.stmtIdx].heredocBodies, body)
					if !hd.quoted {
						subWord, hdErr := scanUnquotedHeredoc(body)
						if hdErr != nil {
							return nil, hdErr
						}
						stmts[hd.stmtIdx].cmdSubs = append(stmts[hd.stmtIdx].cmdSubs, subWord.cmdSubs...)
						stmts[hd.stmtIdx].arithExprs = append(stmts[hd.stmtIdx].arithExprs, subWord.arithExprs...)
						stmts[hd.stmtIdx].blockReasons = append(stmts[hd.stmtIdx].blockReasons, subWord.blockReasons...)
					}
				}
			}
			pending = nil
			continue
		}
		// Zwei-Zeichen-Operatoren.
		if i+1 < n {
			two := src[i : i+2]
			switch two {
			case "&&", "||", "|&":
				flushStmt(two)
				i += 2
				continue
			case ";;":
				flushStmt(";")
				i += 2
				continue
			case "&>", "<<":
				if two == "<<" {
					if i+2 < n && src[i+2] == '<' {
						// Here-String <<<
						cur.hasInputRedir = true
						i += 3
						expectRedirTarget = true
						expectHereString = true
						continue
					}
					cur.hasInputRedir = true
					nextPos, hdDelim, hdStrip, hdQuoted, err := parseHeredocSpec(src, i+2)
					if err != nil {
						return nil, err
					}
					if hdDelim != "" {
						pending = append(pending, pendingHeredoc{
							delim:     hdDelim,
							stripTabs: hdStrip,
							quoted:    hdQuoted,
							stmtIdx:   len(stmts),
						})
					}
					i = nextPos
					continue
				}
				if i+2 < n && src[i+2] == '>' {
					i += 3
				} else {
					i += 2
				}
				expectRedirTarget = true
				continue
			case ">>", "<>", ">&", "<&":
				if two == "<>" || two == "<&" {
					cur.hasInputRedir = true
					cur.hasFileInputRedir = true
				}
				i += 2
				if (two == ">&" || two == "<&") && i < n && (src[i] == '-' || (src[i] >= '0' && src[i] <= '9')) {
					for i < n && (src[i] == '-' || (src[i] >= '0' && src[i] <= '9')) {
						i++
					}
					continue
				}
				expectRedirTarget = true
				continue
			}
		}

		// Arithmetische Kommandos ((...)) und C-Stil for ((...)).
		if src[i] == '(' && i+1 < n && src[i+1] == '(' {
			isForArith := wordsEndWithKeyword(cur.words, "for") ||
				(len(cur.words) == 0 && len(stmts) > 0 && stmts[len(stmts)-1].sepAfter == "\n" && wordsEndWithKeyword(stmts[len(stmts)-1].words, "for"))
			arithExpr, nextPos, ok, arithErr := tryScanDoubleParenArith(src, i, isForArith)
			if arithErr != nil {
				return nil, arithErr
			}
			if ok {
				label := "((...))"
				if isForArith {
					label = "for ((...))"
				}
				cur.arithExprs = append(cur.arithExprs, shellArithExpr{expr: arithExpr, label: label})
				cur.hasCompound = true
				i = nextPos
				continue
			}
		}

		// Einzelzeichen-Operatoren.
		switch src[i] {
		case ';', '|', '&':
			op := src[i : i+1]
			flushStmt(op)
			i++
			continue
		case '(':
			if lastWordEnd == i && len(cur.words) > 0 {
				prev := cur.words[len(cur.words)-1]
				if prev.isEnvAssign && prev.envRHS == "" && strings.HasSuffix(prev.value, "=") {
					nextPos, arrErr := scanArrayLiteral(src, i+1, &cur)
					if arrErr != nil {
						return nil, arrErr
					}
					i = nextPos
					lastWordEnd = -1
					continue
				}
			}
			inSubshellDepth++
			cur.hasSubshell = true
			flushStmt("(")
			i++
			continue
		case ')':
			flushStmt(")")
			if inSubshellDepth > 0 {
				inSubshellDepth--
			}
			cur.hasSubshell = inSubshellDepth > 0
			i++
			continue
		case '>', '<':
			if src[i] == '<' {
				cur.hasInputRedir = true
				cur.hasFileInputRedir = true
			}
			if src[i] == '>' && i+1 < n && src[i+1] == '|' {
				i += 2
			} else {
				i++
			}
			expectRedirTarget = true
			continue
		}

		// Numerisches FD-Redirection-Präfix (z. B. 2>&1, 2>/dev/null).
		if src[i] >= '0' && src[i] <= '9' {
			j := i
			for j < n && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			if j < n && (src[j] == '>' || src[j] == '<') {
				i = j
				continue
			}
		}

		// Reguläres Wort parsen.
		w, nextPos, err := parseShellWord(src, i)
		if err != nil {
			return nil, err
		}
		i = nextPos
		if !w.anyQuoted && !w.isDynamic() && w.value == "{" {
			inBraceGroup = true
			cur.hasCompound = true
		}
		if !w.anyQuoted && !w.isDynamic() && w.value == "}" {
			inBraceGroup = false
		}

		if expectRedirTarget {
			expectRedirTarget = false
			if expectHereString {
				expectHereString = false
				cur.hereStrings = append(cur.hereStrings, w)
			}
			lastWordEnd = -1
			cur.cmdSubs = append(cur.cmdSubs, w.cmdSubs...)
			cur.arithExprs = append(cur.arithExprs, w.arithExprs...)
			cur.blockReasons = append(cur.blockReasons, w.blockReasons...)
			continue
		}
		if !w.anyQuoted && !w.isDynamic() && w.value == "[[" && isDoubleBracketCommandStart(cur.words) {
			condWords, condEnd, condErr := scanDoubleBracketCond(src, i)
			if condErr != nil {
				return nil, condErr
			}
			cur.hasCompound = true
			cur.words = append(cur.words, w)
			for _, cw := range condWords {
				cur.cmdSubs = append(cur.cmdSubs, cw.cmdSubs...)
				cur.arithExprs = append(cur.arithExprs, cw.arithExprs...)
				cur.blockReasons = append(cur.blockReasons, cw.blockReasons...)
			}
			cur.condExprs = append(cur.condExprs, condWords)
			i = condEnd
			lastWordEnd = -1
			continue
		}
		cur.words = append(cur.words, w)
		lastWordEnd = i
	}

	if len(cur.words) > 0 || len(cur.cmdSubs) > 0 || len(cur.arithExprs) > 0 || len(cur.blockReasons) > 0 || len(cur.condExprs) > 0 || len(cur.heredocBodies) > 0 || len(cur.hereStrings) > 0 || cur.hasInputRedir {
		stmts = append(stmts, cur)
	}
	if len(pending) > 0 {
		return nil, fmt.Errorf("ungeschlossenes Heredoc (%q)", pending[0].delim)
	}
	return stmts, nil
}

func isDoubleBracketCommandStart(words []shellWord) bool {
	if len(words) == 0 {
		return true
	}
	i := 0
	for i < len(words) {
		w := words[i]
		if w.anyQuoted || w.isDynamic() {
			return false
		}
		switch w.value {
		case "if", "then", "elif", "else", "do", "while", "until", "!", "{", "time", "-p":
			i++
		case "coproc":
			i++
			if i < len(words) && !words[i].anyQuoted && !words[i].isDynamic() && !isCoprocCompoundStart(words[i]) {
				i++
			}
		default:
			return false
		}
	}
	return true
}

func scanDoubleBracketCond(src string, start int) ([]shellWord, int, error) {
	var words []shellWord
	n := len(src)
	i := start
	expectRegex := false

	for i < n {
		if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n' {
			i++
			continue
		}
		if src[i] == '\\' && i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n')) {
			if src[i+1] == '\r' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		if expectRegex {
			expectRegex = false
			w, nextPos, err := parseDoubleBracketRegexWord(src, i)
			if err != nil {
				return nil, 0, err
			}
			if !w.anyQuoted && !w.isDynamic() && w.value == "]]" {
				return nil, 0, errors.New("fehlender Regex-Operand vor ]] in [[ ... ]]")
			}
			words = append(words, w)
			i = nextPos
			continue
		}

		if i+1 < n {
			two := src[i : i+2]
			if two == "&&" || two == "||" {
				words = append(words, shellWord{value: two})
				i += 2
				continue
			}
		}
		switch src[i] {
		case '(', ')', '<', '>':
			words = append(words, shellWord{value: src[i : i+1]})
			i++
			continue
		case ';', '&', '|':
			return nil, 0, fmt.Errorf("unerwarteter Operator %q in [[ ... ]]", string(src[i]))
		}

		w, nextPos, err := parseShellWord(src, i)
		if err != nil {
			return nil, 0, err
		}
		i = nextPos
		if !w.anyQuoted && !w.isDynamic() && w.value == "]]" {
			return words, i, nil
		}
		if !w.anyQuoted && !w.isDynamic() && w.value == "=~" {
			expectRegex = true
		}
		words = append(words, w)
	}
	return nil, 0, errors.New("ungeschlossener bedingter Ausdruck [[ ... ]]")
}

func parseDoubleBracketRegexWord(src string, start int) (shellWord, int, error) {
	var w shellWord
	var val strings.Builder
	n := len(src)
	i := start
	parenDepth := 0

	for i < n {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ';' {
			break
		}
		if ch == '&' {
			break
		}
		if ch == '|' && i+1 < n && src[i+1] == '|' && parenDepth == 0 {
			break
		}
		if ch == ')' && parenDepth == 0 {
			break
		}
		switch ch {
		case '\'':
			w.anyQuoted = true
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return w, 0, errors.New("ungeschlossenes einfaches Anführungszeichen in [[ ... ]]")
			}
			chunkEnd := i + end
			val.WriteString(src[i:chunkEnd])
			i = chunkEnd + 1
		case '"':
			w.anyQuoted = true
			i++
			closed := false
			for i < n {
				dc := src[i]
				if dc == '"' {
					i++
					closed = true
					break
				}
				if dc == '\\' && i+1 < n {
					next := src[i+1]
					if next == '\n' {
						i += 2
						continue
					}
					if next == '\r' && i+2 < n && src[i+2] == '\n' {
						i += 3
						continue
					}
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						val.WriteByte(next)
						i += 2
						continue
					}
					val.WriteByte('\\')
					val.WriteByte(next)
					i += 2
					continue
				}
				if dc == '$' {
					nextPos, consumed, err := consumeDollarInWord(src, i, &w, &val)
					if err != nil {
						return w, 0, err
					}
					if consumed {
						i = nextPos
						continue
					}
				}
				if dc == '`' {
					inner, nextPos, err := scanBacktick(src, i+1)
					if err != nil {
						return w, 0, err
					}
					w.hasCmdSub = true
					w.cmdSubs = append(w.cmdSubs, inner)
					i = nextPos
					continue
				}
				val.WriteByte(dc)
				i++
			}
			if !closed {
				return w, 0, errors.New("ungeschlossenes doppeltes Anführungszeichen in [[ ... ]]")
			}
		case '\\':
			w.anyQuoted = true
			if i+1 >= n {
				i++
				break
			}
			next := src[i+1]
			if next == '\n' {
				i += 2
				continue
			}
			if next == '\r' && i+2 < n && src[i+2] == '\n' {
				i += 3
				continue
			}
			val.WriteByte(next)
			i += 2
		case '$':
			nextPos, consumed, err := consumeDollarInWord(src, i, &w, &val)
			if err != nil {
				return w, 0, err
			}
			if consumed {
				i = nextPos
				continue
			}
			val.WriteByte('$')
			i++
		case '`':
			inner, nextPos, err := scanBacktick(src, i+1)
			if err != nil {
				return w, 0, err
			}
			w.hasCmdSub = true
			w.cmdSubs = append(w.cmdSubs, inner)
			i = nextPos
		case '(':
			parenDepth++
			val.WriteByte(ch)
			i++
		case ')':
			parenDepth--
			val.WriteByte(ch)
			i++
		default:
			val.WriteByte(ch)
			i++
		}
	}
	w.value = val.String()
	return w, i, nil
}

func scanArrayLiteral(src string, start int, cur *shellStmt) (int, error) {
	n := len(src)
	i := start
	for i < n {
		if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n' {
			i++
			continue
		}
		if src[i] == '\\' && i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n')) {
			if src[i+1] == '\r' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if src[i] == ')' {
			return i + 1, nil
		}
		if src[i] == ';' || src[i] == '&' || src[i] == '|' || src[i] == '(' || src[i] == '<' || src[i] == '>' {
			return 0, fmt.Errorf("unerwartetes Token %q in Array-Literal (...)", string(src[i]))
		}
		elemStart := i
		w, nextPos, err := parseShellWord(src, i)
		if err != nil {
			return 0, err
		}
		cur.cmdSubs = append(cur.cmdSubs, w.cmdSubs...)
		cur.arithExprs = append(cur.arithExprs, w.arithExprs...)
		cur.blockReasons = append(cur.blockReasons, w.blockReasons...)
		if w.hasANSI {
			cur.blockReasons = append(cur.blockReasons, "ANSI-C-Zeichenkette in Array-Literal ist im Modus enforce blockiert")
		}

		rawElem := src[elemStart:nextPos]
		if strings.HasPrefix(rawElem, "[") {
			if sub, afterBracket, ok := scanBalancedBracketSubscript(rawElem, 0); ok {
				rest := rawElem[afterBracket:]
				if strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "+=") {
					cur.arithExprs = append(cur.arithExprs, shellArithExpr{expr: sub, label: "Array-Subskript"})
					rhs := strings.TrimPrefix(strings.TrimPrefix(rest, "+"), "=")
					if reason := checkArithMutationStatic(rhs, "Array-Literal"); reason != "" {
						cur.blockReasons = append(cur.blockReasons, reason)
					}
					if _, wAfter, wOK := scanBalancedBracketSubscript(w.value, 0); wOK {
						wRest := strings.TrimPrefix(strings.TrimPrefix(w.value[wAfter:], "+"), "=")
						if wRest != "" && wRest != rhs {
							if reason := checkArithMutationStatic(wRest, "Array-Literal"); reason != "" {
								cur.blockReasons = append(cur.blockReasons, reason)
							}
						}
					}
					i = nextPos
					continue
				}
			}
		}
		if w.value != "" {
			if reason := checkArithMutationStatic(w.value, "Array-Literal"); reason != "" {
				cur.blockReasons = append(cur.blockReasons, reason)
			}
		}
		i = nextPos
	}
	return 0, errors.New("ungeschlossenes Array-Literal (...)")
}

func wordsEndWithKeyword(words []shellWord, kw string) bool {
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	return !last.anyQuoted && !last.isDynamic() && last.value == kw
}

func tryScanDoubleParenArith(src string, start int, allowSemicolon bool) (string, int, bool, error) {
	n := len(src)
	j := start + 2
	innerDepth := 0
	var dummyWord shellWord
	for j < n {
		switch src[j] {
		case '\\':
			if j+1 < n {
				j += 2
			} else {
				j++
			}
		case '\'':
			if innerDepth > 0 {
				end := strings.IndexByte(src[j+1:], '\'')
				if end < 0 {
					return "", 0, false, nil
				}
				j += end + 2
				continue
			}
			j++
		case '"':
			if innerDepth > 0 {
				j++
				closed := false
				for j < n {
					if src[j] == '\\' && j+1 < n {
						j += 2
						continue
					}
					if src[j] == '"' {
						j++
						closed = true
						break
					}
					j++
				}
				if !closed {
					return "", 0, false, nil
				}
				continue
			}
			j++
		case '$':
			if j+1 < n && src[j+1] == '(' {
				if j+2 < n && src[j+2] == '(' {
					endPos, err := scanArithExpansion(src, j+3)
					if err != nil {
						return "", 0, false, err
					}
					j = endPos
					continue
				}
				_, endPos, err := scanCmdSubParen(src, j+2)
				if err != nil {
					return "", 0, false, err
				}
				j = endPos
				continue
			}
			if j+1 < n && src[j+1] == '{' {
				endPos, err := scanBraceExpansion(src, j+2, &dummyWord)
				if err != nil {
					return "", 0, false, err
				}
				j = endPos
				continue
			}
			if j+1 < n && src[j+1] == '[' {
				endPos, err := scanLegacyArithExpansion(src, j+2)
				if err != nil {
					return "", 0, false, err
				}
				j = endPos
				continue
			}
			j++
		case '`':
			_, endPos, err := scanBacktick(src, j+1)
			if err != nil {
				return "", 0, false, err
			}
			j = endPos
		case ';':
			if !allowSemicolon && innerDepth == 0 {
				return "", 0, false, nil
			}
			j++
		case '(':
			innerDepth++
			j++
		case ')':
			if innerDepth > 0 {
				innerDepth--
				j++
				continue
			}
			if j+1 < n && src[j+1] == ')' {
				return src[start+2 : j], j + 2, true, nil
			}
			return "", 0, false, nil
		default:
			j++
		}
	}
	return "", 0, false, errors.New("ungeschlossener arithmetischer Ausdruck ((...))")
}

func parseShellWord(src string, start int) (shellWord, int, error) {
	var w shellWord
	var val strings.Builder
	var subBuf strings.Builder
	var rhsBuf strings.Builder
	n := len(src)
	i := start
	// assignStage: 0=Name, 1=Subskript [...], 2=nach ], 3=RHS nach =, -1=keine Zuweisung.
	assignStage := 0
	bracketDepth := 0
	subDynamic := false

	for i < n {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
			ch == ';' || ch == '&' || ch == '|' || ch == '(' || ch == ')' || ch == '<' || ch == '>' {
			break
		}

		switch ch {
		case '\'':
			w.anyQuoted = true
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			}
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return w, 0, errors.New("ungeschlossenes einfaches Anführungszeichen")
			}
			chunkEnd := i + end
			chunk := src[i:chunkEnd]
			val.WriteString(chunk)
			if assignStage == 1 {
				subBuf.WriteString(chunk)
			} else if assignStage == 3 {
				rhsBuf.WriteString(chunk)
			}
			i = chunkEnd + 1

		case '"':
			w.anyQuoted = true
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			}
			i++
			closed := false
			for i < n {
				dc := src[i]
				if dc == '"' {
					i++
					closed = true
					break
				}
				if dc == '\\' && i+1 < n {
					next := src[i+1]
					if next == '\n' {
						i += 2
						continue
					}
					if next == '\r' && i+2 < n && src[i+2] == '\n' {
						i += 3
						continue
					}
					if next == '"' || next == '\\' || next == '$' || next == '`' {
						val.WriteByte(next)
						if assignStage == 1 {
							subBuf.WriteByte(next)
						} else if assignStage == 3 {
							rhsBuf.WriteByte(next)
						}
						i += 2
						continue
					}
					val.WriteByte('\\')
					val.WriteByte(next)
					if assignStage == 1 {
						subBuf.WriteByte('\\')
						subBuf.WriteByte(next)
					} else if assignStage == 3 {
						rhsBuf.WriteByte('\\')
						rhsBuf.WriteByte(next)
					}
					i += 2
					continue
				}
				if dc == '$' {
					valBefore := val.Len()
					nextPos, consumed, err := consumeDollarInWord(src, i, &w, &val)
					if err != nil {
						return w, 0, err
					}
					if consumed {
						if assignStage == 1 {
							subDynamic = true
							subBuf.WriteString(val.String()[valBefore:])
						} else if assignStage == 3 {
							rhsBuf.WriteString(val.String()[valBefore:])
						}
						i = nextPos
						continue
					}
				}
				if dc == '`' {
					inner, nextPos, err := scanBacktick(src, i+1)
					if err != nil {
						return w, 0, err
					}
					w.hasCmdSub = true
					w.cmdSubs = append(w.cmdSubs, inner)
					if assignStage == 1 {
						subDynamic = true
					}
					if w.isEnvAssign {
						w.envValDynamic = true
					}
					i = nextPos
					continue
				}
				val.WriteByte(dc)
				if assignStage == 1 {
					subBuf.WriteByte(dc)
				} else if assignStage == 3 {
					rhsBuf.WriteByte(dc)
				}
				i++
			}
			if !closed {
				return w, 0, errors.New("ungeschlossenes doppeltes Anführungszeichen")
			}

		case '\\':
			w.anyQuoted = true
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			}
			if i+1 >= n {
				i++
				break
			}
			next := src[i+1]
			if next == '\n' {
				i += 2
				continue
			}
			if next == '\r' && i+2 < n && src[i+2] == '\n' {
				i += 3
				continue
			}
			val.WriteByte(next)
			if assignStage == 1 {
				subBuf.WriteByte(next)
			} else if assignStage == 3 {
				rhsBuf.WriteByte(next)
			}
			i += 2

		case '$':
			if i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
				quote := src[i+1]
				w.anyQuoted = true
				w.hasANSI = true
				if assignStage == 0 || assignStage == 2 {
					assignStage = -1
				} else if assignStage == 1 {
					subDynamic = true
				}
				if w.isEnvAssign {
					w.envValDynamic = true
				}
				i += 2
				closed := false
				for i < n {
					if src[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if src[i] == quote {
						i++
						closed = true
						break
					}
					i++
				}
				if !closed {
					return w, 0, errors.New("ungeschlossene ANSI-C-Zeichenkette")
				}
				continue
			}
			valBefore := val.Len()
			nextPos, consumed, err := consumeDollarInWord(src, i, &w, &val)
			if err != nil {
				return w, 0, err
			}
			if consumed {
				if assignStage == 0 || assignStage == 2 {
					assignStage = -1
				} else if assignStage == 1 {
					subDynamic = true
					subBuf.WriteString(val.String()[valBefore:])
				} else if assignStage == 3 {
					rhsBuf.WriteString(val.String()[valBefore:])
				}
				i = nextPos
				continue
			}
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			} else if assignStage == 1 {
				subBuf.WriteByte('$')
			} else if assignStage == 3 {
				rhsBuf.WriteByte('$')
			}
			val.WriteByte('$')
			i++

		case '`':
			inner, nextPos, err := scanBacktick(src, i+1)
			if err != nil {
				return w, 0, err
			}
			w.hasCmdSub = true
			w.cmdSubs = append(w.cmdSubs, inner)
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			} else if assignStage == 1 {
				subDynamic = true
			}
			if w.isEnvAssign {
				w.envValDynamic = true
			}
			i = nextPos

		default:
			switch assignStage {
			case 0:
				if ch == '=' {
					prefix := strings.TrimSuffix(val.String(), "+")
					if isValidShellVarName(prefix) {
						w.isEnvAssign = true
						w.envName = prefix
						assignStage = 3
					} else {
						assignStage = -1
					}
				} else if ch == '[' {
					if isValidShellVarName(val.String()) {
						w.envName = val.String()
						assignStage = 1
						bracketDepth = 1
					} else {
						assignStage = -1
					}
				} else if ch == '+' {
					if !(isValidShellVarName(val.String()) && i+1 < n && src[i+1] == '=') {
						assignStage = -1
					}
				} else if (val.Len() == 0 && !isShellVarStart(ch)) || (val.Len() > 0 && !isShellVarCont(ch)) {
					assignStage = -1
				}
			case 1:
				if ch == '[' {
					bracketDepth++
					subBuf.WriteByte(ch)
				} else if ch == ']' {
					bracketDepth--
					if bracketDepth == 0 {
						assignStage = 2
					} else {
						subBuf.WriteByte(ch)
					}
				} else {
					subBuf.WriteByte(ch)
				}
			case 2:
				if ch == '=' {
					w.isEnvAssign = true
					w.envHasSubscript = true
					w.envSubscript = subBuf.String()
					w.envSubscriptDynamic = subDynamic
					assignStage = 3
				} else if !(ch == '+' && i+1 < n && src[i+1] == '=') {
					w.envName = ""
					assignStage = -1
				}
			case 3:
				rhsBuf.WriteByte(ch)
			}
			if ch == '*' || ch == '?' || ch == '[' {
				w.hasWildcard = true
			}
			val.WriteByte(ch)
			i++
		}
	}

	w.value = val.String()
	if w.isEnvAssign {
		w.envRHS = rhsBuf.String()
	} else {
		w.envName = ""
	}
	return w, i, nil
}

func consumeDollarInWord(src string, idx int, w *shellWord, val *strings.Builder) (int, bool, error) {
	n := len(src)
	if idx+1 >= n {
		return idx, false, nil
	}
	next := src[idx+1]
	if next == '(' {
		if idx+2 < n && src[idx+2] == '(' {
			// Arithmetische Expansion $((...)).
			exprStart := idx + 3
			endPos, err := scanArithExpansion(src, exprStart)
			if err != nil {
				return 0, true, err
			}
			exprEnd := endPos - 2
			if exprEnd < exprStart {
				exprEnd = exprStart
			}
			w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$((...))"})
			w.hasVar = true
			if w.isEnvAssign {
				w.envValDynamic = true
			}
			return endPos, true, nil
		}
		inner, endPos, err := scanCmdSubParen(src, idx+2)
		if err != nil {
			return 0, true, err
		}
		w.hasCmdSub = true
		w.cmdSubs = append(w.cmdSubs, inner)
		if w.isEnvAssign {
			w.envValDynamic = true
		}
		return endPos, true, nil
	}
	if next == '[' {
		// Veraltete Bash-Arithmetik-Expansion $[...].
		exprStart := idx + 2
		endPos, err := scanLegacyArithExpansion(src, exprStart)
		if err != nil {
			return 0, true, err
		}
		exprEnd := endPos - 1
		if exprEnd < exprStart {
			exprEnd = exprStart
		}
		w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$[...]"})
		w.hasVar = true
		if w.isEnvAssign {
			w.envValDynamic = true
		}
		return endPos, true, nil
	}
	if next == '{' {
		endPos, err := scanBraceExpansion(src, idx+2, w)
		if err != nil {
			return 0, true, err
		}
		w.hasVar = true
		if w.isEnvAssign {
			w.envValDynamic = true
		}
		return endPos, true, nil
	}
	if isShellVarStart(next) || isSpecialShellParam(next) {
		w.hasVar = true
		if w.isEnvAssign {
			w.envValDynamic = true
		}
		j := idx + 2
		if isShellVarStart(next) {
			for j < n && isShellVarCont(src[j]) {
				j++
			}
		}
		val.WriteString(src[idx:j])
		return j, true, nil
	}
	return idx, false, nil
}

func scanCmdSubParen(src string, start int) (string, int, error) {
	depth := 1
	n := len(src)
	i := start
	for i < n {
		switch src[i] {
		case '\\':
			if i+1 < n {
				i += 2
			} else {
				i++
			}
		case '\'':
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return "", 0, errors.New("ungeschlossenes einfaches Anführungszeichen in $(...)")
			}
			i += end + 1
		case '"':
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '"' {
					i++
					closed = true
					break
				}
				if src[i] == '$' && i+1 < n && src[i+1] == '(' {
					if i+2 < n && src[i+2] == '(' {
						endPos, err := scanArithExpansion(src, i+3)
						if err != nil {
							return "", 0, err
						}
						i = endPos
						continue
					}
					_, endPos, err := scanCmdSubParen(src, i+2)
					if err != nil {
						return "", 0, err
					}
					i = endPos
					continue
				}
				if src[i] == '`' {
					_, endPos, err := scanBacktick(src, i+1)
					if err != nil {
						return "", 0, err
					}
					i = endPos
					continue
				}
				i++
			}
			if !closed {
				return "", 0, errors.New("ungeschlossenes doppeltes Anführungszeichen in $(...)")
			}
		case '`':
			_, endPos, err := scanBacktick(src, i+1)
			if err != nil {
				return "", 0, err
			}
			i = endPos
		case '#':
			if i == start || src[i-1] == ' ' || src[i-1] == '\t' || src[i-1] == '\n' || src[i-1] == ';' {
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			i++
		case '(':
			depth++
			i++
		case ')':
			depth--
			if depth == 0 {
				return src[start:i], i + 1, nil
			}
			i++
		default:
			i++
		}
	}
	return "", 0, errors.New("ungeschlossene Kommando-Substitution $(...)")
}

func scanBacktick(src string, start int) (string, int, error) {
	var b strings.Builder
	n := len(src)
	i := start
	for i < n {
		if src[i] == '`' {
			return b.String(), i + 1, nil
		}
		if src[i] == '\\' && i+1 < n {
			next := src[i+1]
			if next == '`' || next == '\\' || next == '$' {
				b.WriteByte(next)
				i += 2
				continue
			}
			if next == '\n' {
				i += 2
				continue
			}
		}
		b.WriteByte(src[i])
		i++
	}
	return "", 0, errors.New("ungeschlossene Backtick-Substitution")
}

func scanArithExpansion(src string, start int) (int, error) {
	depth := 2
	n := len(src)
	i := start
	for i < n {
		if src[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if src[i] == '(' {
			depth++
		} else if src[i] == ')' {
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
		i++
	}
	return 0, errors.New("ungeschlossene arithmetische Expansion $((...))")
}

func scanLegacyArithExpansion(src string, start int) (int, error) {
	depth := 1
	n := len(src)
	i := start
	for i < n {
		if src[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if src[i] == '[' {
			depth++
		} else if src[i] == ']' {
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
		i++
	}
	return 0, errors.New("ungeschlossene arithmetische Expansion $[...]")
}

func scanBraceExpansion(src string, start int, w *shellWord) (int, error) {
	depth := 1
	n := len(src)
	i := start
	for i < n {
		switch src[i] {
		case '\\':
			if i+1 < n {
				i += 2
			} else {
				i++
			}
		case '\'':
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return 0, errors.New("ungeschlossenes Zitat in ${...}")
			}
			i += end + 1
		case '"':
			i++
			closed := false
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if src[i] == '"' {
					i++
					closed = true
					break
				}
				if src[i] == '$' && i+1 < n {
					if src[i+1] == '(' {
						if i+2 < n && src[i+2] == '(' {
							exprStart := i + 3
							endPos, err := scanArithExpansion(src, exprStart)
							if err != nil {
								return 0, err
							}
							exprEnd := endPos - 2
							if exprEnd < exprStart {
								exprEnd = exprStart
							}
							w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$((...))"})
							i = endPos
							continue
						}
						inner, endPos, err := scanCmdSubParen(src, i+2)
						if err != nil {
							return 0, err
						}
						w.hasCmdSub = true
						w.cmdSubs = append(w.cmdSubs, inner)
						i = endPos
						continue
					}
					if src[i+1] == '[' {
						exprStart := i + 2
						endPos, err := scanLegacyArithExpansion(src, exprStart)
						if err != nil {
							return 0, err
						}
						exprEnd := endPos - 1
						if exprEnd < exprStart {
							exprEnd = exprStart
						}
						w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$[...]"})
						i = endPos
						continue
					}
					if src[i+1] == '{' {
						endPos, err := scanBraceExpansion(src, i+2, w)
						if err != nil {
							return 0, err
						}
						i = endPos
						continue
					}
				}
				if src[i] == '`' {
					inner, endPos, err := scanBacktick(src, i+1)
					if err != nil {
						return 0, err
					}
					w.hasCmdSub = true
					w.cmdSubs = append(w.cmdSubs, inner)
					i = endPos
					continue
				}
				i++
			}
			if !closed {
				return 0, errors.New("ungeschlossenes Zitat in ${...}")
			}
		case '$':
			if i+1 < n {
				if src[i+1] == '(' {
					if i+2 < n && src[i+2] == '(' {
						exprStart := i + 3
						endPos, err := scanArithExpansion(src, exprStart)
						if err != nil {
							return 0, err
						}
						exprEnd := endPos - 2
						if exprEnd < exprStart {
							exprEnd = exprStart
						}
						w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$((...))"})
						i = endPos
						continue
					}
					inner, endPos, err := scanCmdSubParen(src, i+2)
					if err != nil {
						return 0, err
					}
					w.hasCmdSub = true
					w.cmdSubs = append(w.cmdSubs, inner)
					i = endPos
					continue
				}
				if src[i+1] == '[' {
					exprStart := i + 2
					endPos, err := scanLegacyArithExpansion(src, exprStart)
					if err != nil {
						return 0, err
					}
					exprEnd := endPos - 1
					if exprEnd < exprStart {
						exprEnd = exprStart
					}
					w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$[...]"})
					i = endPos
					continue
				}
				if src[i+1] == '{' {
					endPos, err := scanBraceExpansion(src, i+2, w)
					if err != nil {
						return 0, err
					}
					i = endPos
					continue
				}
			}
			i++
		case '`':
			inner, endPos, err := scanBacktick(src, i+1)
			if err != nil {
				return 0, err
			}
			w.hasCmdSub = true
			w.cmdSubs = append(w.cmdSubs, inner)
			i = endPos
		case '{':
			depth++
			i++
		case '}':
			depth--
			if depth == 0 {
				analyzeBraceExpansionBody(src[start:i], w)
				return i + 1, nil
			}
			i++
		default:
			i++
		}
	}
	return 0, errors.New("ungeschlossene Variablenexpansion ${...}")
}

func analyzeBraceExpansionBody(body string, w *shellWord) {
	if body == "" || w == nil {
		return
	}
	i := 0
	n := len(body)
	hasPrefixOp := false
	isIndirect := false
	if body[i] == '!' {
		isIndirect = true
		hasPrefixOp = true
		i++
	} else if body[i] == '#' {
		if n > 1 && (isShellVarStart(body[1]) || isSpecialShellParam(body[1])) {
			hasPrefixOp = true
			i++
		}
	}

	varName := ""
	if i < n && isShellVarStart(body[i]) {
		nameStart := i
		i++
		for i < n && isShellVarCont(body[i]) {
			i++
		}
		varName = body[nameStart:i]
	} else if i < n && isSpecialShellParam(body[i]) {
		nameStart := i
		if body[i] >= '0' && body[i] <= '9' {
			for i < n && body[i] >= '0' && body[i] <= '9' {
				i++
			}
		} else {
			i++
		}
		varName = body[nameStart:i]
	} else {
		if isIndirect {
			w.blockReasons = append(w.blockReasons, "indirekte Variablenexpansion ${!...} ist im Modus enforce blockiert")
		}
		return
	}

	if i < n && body[i] == '[' {
		sub, nextIdx, ok := scanBalancedBracketSubscript(body, i)
		if !ok {
			w.blockReasons = append(w.blockReasons, "ungeschlossenes Array-Subskript in ${...} ist im Modus enforce blockiert")
			return
		}
		trimmedSub := strings.TrimSpace(sub)
		if trimmedSub != "@" && trimmedSub != "*" {
			if isIndirect {
				if reason := checkArithExpr(sub, "${...[...]}"); reason != "" {
					w.blockReasons = append(w.blockReasons, reason)
				}
			} else {
				w.arithExprs = append(w.arithExprs, shellArithExpr{expr: sub, label: "${...[...]}"})
			}
		}
		i = nextIdx
	}

	if isIndirect {
		w.blockReasons = append(w.blockReasons, "indirekte Variablenexpansion ${!...} ist im Modus enforce blockiert")
		return
	}
	if i >= n || hasPrefixOp {
		return
	}
	rest := body[i:]
	switch {
	case strings.HasPrefix(rest, ":=") || strings.HasPrefix(rest, "="):
		if isProtectedShellEnvVar(varName) {
			w.blockReasons = append(w.blockReasons, fmt.Sprintf("Änderung der geschützten Variable %s über ${...=...} ist im Modus enforce blockiert", varName))
			return
		}
		rhs := strings.TrimPrefix(strings.TrimPrefix(rest, ":"), "=")
		if strings.Contains(rhs, "$'") || strings.Contains(rhs, `$"`) {
			w.blockReasons = append(w.blockReasons, "ANSI-C-Zeichenkette in ${...=...} ist im Modus enforce blockiert")
			return
		}
		if reason := checkArithMutationStatic(rhs, "${...=...}"); reason != "" {
			w.blockReasons = append(w.blockReasons, reason)
		}
	case rest[0] == ':':
		if len(rest) >= 2 && (rest[1] == '-' || rest[1] == '?' || rest[1] == '+') {
			return
		}
		w.arithExprs = append(w.arithExprs, shellArithExpr{expr: rest[1:], label: "${...:...}"})
	case rest[0] == '@':
		if rest != "@Q" {
			w.blockReasons = append(w.blockReasons, fmt.Sprintf("Parameter-Transformation ${...%s} ist im Modus enforce blockiert", rest))
		}
	}
}

func scanUnquotedHeredoc(body string) (shellWord, error) {
	var w shellWord
	var val strings.Builder
	n := len(body)
	i := 0
	for i < n {
		switch body[i] {
		case '\\':
			if i+1 < n {
				next := body[i+1]
				if next == '\n' {
					i += 2
					continue
				}
				if next == '\r' && i+2 < n && body[i+2] == '\n' {
					i += 3
					continue
				}
				if next == '$' || next == '`' || next == '\\' {
					i += 2
					continue
				}
			}
			i++
		case '$':
			nextPos, consumed, err := consumeDollarInWord(body, i, &w, &val)
			if err != nil {
				return w, err
			}
			if consumed {
				i = nextPos
				continue
			}
			i++
		case '`':
			inner, nextPos, err := scanBacktick(body, i+1)
			if err != nil {
				return w, err
			}
			w.hasCmdSub = true
			w.cmdSubs = append(w.cmdSubs, inner)
			i = nextPos
		default:
			i++
		}
	}
	return w, nil
}

func parseHeredocSpec(src string, start int) (nextPos int, delim string, stripTabs bool, quoted bool, err error) {
	n := len(src)
	i := start
	if i < n && src[i] == '-' {
		stripTabs = true
		i++
	}
	for i < n && (src[i] == ' ' || src[i] == '\t') {
		i++
	}
	delimWord, nextPos, err := parseShellWord(src, i)
	if err != nil {
		return 0, "", false, false, err
	}
	return nextPos, delimWord.value, stripTabs, delimWord.anyQuoted, nil
}

func readHeredocBody(src string, start int, delim string, stripTabs bool) (int, string, error) {
	n := len(src)
	pos := start
	var body strings.Builder
	foundDelim := false
	for pos < n {
		nl := strings.IndexByte(src[pos:], '\n')
		var line string
		var nextLine int
		if nl < 0 {
			line = src[pos:]
			nextLine = n
		} else {
			line = src[pos : pos+nl]
			nextLine = pos + nl + 1
		}
		checkLine := strings.TrimSuffix(line, "\r")
		if stripTabs {
			checkLine = strings.TrimLeft(checkLine, "\t")
		}
		if checkLine == delim {
			foundDelim = true
			pos = nextLine
			break
		}
		body.WriteString(line)
		body.WriteByte('\n')
		pos = nextLine
	}
	if !foundDelim {
		return 0, "", fmt.Errorf("ungeschlossenes Heredoc (%q)", delim)
	}
	return pos, body.String(), nil
}

func isValidShellVarName(s string) bool {
	if s == "" || !isShellVarStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isShellVarCont(s[i]) {
			return false
		}
	}
	return true
}

func isShellVarStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isShellVarCont(b byte) bool {
	return isShellVarStart(b) || (b >= '0' && b <= '9')
}

func isSpecialShellParam(b byte) bool {
	switch b {
	case '@', '*', '#', '?', '$', '!', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	default:
		return false
	}
}
