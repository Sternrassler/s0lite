package review

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/redact"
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
		Text: redact.Scan(msg).Text,
		OK:   new(false),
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
