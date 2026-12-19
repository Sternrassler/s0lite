package review

import (
	"context"
	"errors"
	"fmt"
	"os"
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
