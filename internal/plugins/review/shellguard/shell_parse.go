package shellguard

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

func AnalyzeTerminalCommand(script string) (*DeliveryIntent, string) {
	return analyzeShellScript(script, false)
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
	dirChanges          []DirChange
}

const coprocBlockReason = "asynchrone Shell-Coprozesse (coproc) sind im Modus enforce wegen möglicher TOCTOU-Manipulation blockiert (bitte background=true verwenden)"

func analyzeShellScript(script string, insideNested bool) (*DeliveryIntent, string) {
	stmts, err := parseShellStatements(script)
	if err != nil {
		return nil, fmt.Sprintf("Shell-Befehl konnte im Modus enforce nicht sicher analysiert werden: %v", err)
	}
	if len(stmts) == 0 {
		return nil, ""
	}
	if reason := precheckShellStatements(stmts); reason != "" {
		return nil, reason
	}

	state := shellScriptAnalyzer{
		stmts:    stmts,
		analyzed: make([]analyzedStmt, 0, len(stmts)),
		delivIdx: -1,
	}
	if reason := state.analyzeAll(); reason != "" {
		return nil, reason
	}
	return state.buildIntent(insideNested)
}

func precheckShellStatements(stmts []shellStmt) string {
	// Alle Kommando-Substitutionen ($(...) / Backticks), bedingten Ausdrücke ([[ ... ]])
	// sowie arithmetischen Ausdrücke (((...)), for ((...)), $((...)), $[...], Subskripte/Offsets)
	// prüfen, auch innerhalb von Nicht-Delivery-Befehlen wie echo "$(git push)" oder echo "${a[HOME=0]}".
	for _, st := range stmts {
		if st.sepAfter == "&" {
			return "Shell-Hintergrundjobs (&) sind im Modus enforce wegen möglicher TOCTOU-Manipulation blockiert (bitte background=true verwenden)"
		}
		if reason := precheckStatementEmbeds(st); reason != "" {
			return reason
		}
		for _, w := range st.words {
			if reason := precheckWordEmbeds(w); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func precheckStatementEmbeds(st shellStmt) string {
	for _, reason := range st.blockReasons {
		if reason != "" {
			return reason
		}
	}
	for _, sub := range st.cmdSubs {
		if subIntent, reason := analyzeShellScript(sub, true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("dynamische Delivery-Konstruktion in Kommando-Substitution (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
		}
	}
	for _, ae := range st.arithExprs {
		if reason := checkArithExpr(ae.expr, ae.label); reason != "" {
			return reason
		}
	}
	for _, cond := range st.condExprs {
		if reason := checkDoubleBracketCond(cond); reason != "" {
			return reason
		}
	}
	return ""
}

func precheckWordEmbeds(w shellWord) string {
	for _, reason := range w.blockReasons {
		if reason != "" {
			return reason
		}
	}
	for _, sub := range w.cmdSubs {
		if subIntent, reason := analyzeShellScript(sub, true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("dynamische Delivery-Konstruktion in Kommando-Substitution (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
		}
	}
	for _, ae := range w.arithExprs {
		if reason := checkArithExpr(ae.expr, ae.label); reason != "" {
			return reason
		}
	}
	return ""
}

type shellScriptAnalyzer struct {
	stmts               []shellStmt
	analyzed            []analyzedStmt
	deliveryCount       int
	delivIdx            int
	pendingAliasIdxs    []int
	compoundScopes      []compoundScope
	pendingSubshellRead bool
	sawCoproc           bool
}

func (a *shellScriptAnalyzer) analyzeAll() string {
	for idx, st := range a.stmts {
		if reason := a.analyzeOne(idx, st); reason != "" {
			return reason
		}
	}
	return ""
}

func (a *shellScriptAnalyzer) analyzeOne(idx int, st shellStmt) string {
	if a.pendingSubshellRead {
		if len(st.words) == 0 && st.hasFileInputRedir {
			return "Datei- oder FD-Eingabeumleitung an Block/Schleife mit read/mapfile ist im Modus enforce blockiert"
		}
		a.pendingSubshellRead = false
	}
	var scopeErr string
	a.compoundScopes, scopeErr = applyCompoundScopePrefixes(a.compoundScopes, st)
	if scopeErr != "" {
		return scopeErr
	}
	defer func() {
		a.compoundScopes, a.pendingSubshellRead = updateCompoundScopesAfterStmt(a.compoundScopes, st)
	}()

	assigns, unwrapped, envDirs, queryOnly, sawExec, errMsg := a.unwrapStmtPrefixes(&st)
	if errMsg != "" {
		return errMsg
	}
	if queryOnly {
		if reason := checkBareEnvAndExecRedir(assigns, sawExec, st.hasInputRedir); reason != "" {
			return reason
		}
		a.analyzed = append(a.analyzed, analyzedStmt{stmt: st, isQueryOnly: true})
		return ""
	}
	if len(unwrapped) == 0 {
		if reason := checkBareEnvAndExecRedir(assigns, sawExec, st.hasInputRedir); reason != "" {
			return reason
		}
		isEmptyStmt := !stmtHasSubstitutions(st) && len(st.arithExprs) == 0 && len(st.condExprs) == 0 && len(st.blockReasons) == 0 && !st.hasCompound && !st.hasSubshell
		a.analyzed = append(a.analyzed, analyzedStmt{stmt: st, isEmpty: isEmptyStmt})
		return ""
	}

	if st.sepAfter == "(" && len(unwrapped) == 1 && !unwrapped[0].isEnvAssign &&
		idx+1 < len(a.stmts) && len(a.stmts[idx+1].words) == 0 && a.stmts[idx+1].sepAfter == ")" {
		return fmt.Sprintf("Definieren der Shell-Funktion %q ist im Modus enforce blockiert", unwrapped[0].value)
	}

	cmdWord := unwrapped[0]
	if cmdWord.isDynamic() {
		return "dynamische Kommando-Ausführung über Variable oder Substitution ist im Modus enforce blockiert"
	}
	cmdBase := filepath.Base(cmdWord.value)
	if st.pipeFromPrev && isShellExecutorName(cmdBase) {
		return fmt.Sprintf("Pipe in Shell-Interpreter (%s) ist im Modus enforce blockiert", cmdBase)
	}

	handled, reason := a.checkBuiltinOrDirCommand(st, cmdBase, assigns, unwrapped[1:], envDirs)
	if reason != "" || handled {
		return reason
	}

	if dashedSub, isDashedGit := gitDashSubcommand(cmdBase); isDashedGit || cmdBase == "git" {
		return a.analyzeGitStmt(st, cmdWord, dashedSub, isDashedGit, assigns, envDirs, unwrapped[1:])
	}
	if cmdBase == "gh" {
		return a.analyzeGhStmt(st, assigns, envDirs, unwrapped[1:])
	}
	if reason := checkBareEnvAssignments(assigns); reason != "" {
		return reason
	}
	a.analyzed = append(a.analyzed, analyzedStmt{stmt: st})
	return ""
}

func checkBareEnvAndExecRedir(assigns []envAssign, sawExec, hasInputRedir bool) string {
	if reason := checkBareEnvAssignments(assigns); reason != "" {
		return reason
	}
	if sawExec && hasInputRedir {
		return "Eingabeumleitung über exec ist im Modus enforce blockiert"
	}
	return ""
}

func (a *shellScriptAnalyzer) unwrapStmtPrefixes(st *shellStmt) (assigns []envAssign, words []shellWord, envDirs []DirChange, queryOnly bool, sawExec bool, blockErr string) {
	// Führende Shell-Schlüsselwörter (for, select, coproc, if, ...) und
	// Kommando-Präfixe (time, env, command, ...) bis zum Fixpunkt entpacken,
	// damit z. B. "time for HOME in ..." oder "time coproc HOME ..." geprüft wird.
	words = st.words
	for len(words) > 0 {
		prevLen := len(words)
		var kwCompound, kwCoproc bool
		var kwErr string
		words, kwCompound, kwCoproc, kwErr = stripLeadingShellKeywords(words, st.sepAfter, len(st.arithExprs) > 0)
		if kwErr != "" {
			return nil, nil, nil, false, false, kwErr
		}
		if kwCompound {
			st.hasCompound = true
		}
		if kwCoproc {
			a.sawCoproc = true
		}
		if len(words) == 0 {
			break
		}
		stepAssigns, nextWords, stepDirs, stepQuery, stepSawExec, unwrapErr := unwrapCommandPrefix(words)
		if unwrapErr != "" {
			return nil, nil, nil, false, false, unwrapErr
		}
		assigns = append(assigns, stepAssigns...)
		envDirs = append(envDirs, stepDirs...)
		if stepSawExec {
			sawExec = true
		}
		if stepQuery {
			return assigns, nil, envDirs, true, sawExec, ""
		}
		words = nextWords
		if len(words) >= prevLen {
			break
		}
	}
	return assigns, words, envDirs, false, sawExec, ""
}

func (a *shellScriptAnalyzer) checkBuiltinOrDirCommand(st shellStmt, cmdBase string, assigns []envAssign, args []shellWord, envDirs []DirChange) (bool, string) {
	switch cmdBase {
	case "cd":
		if len(assigns) == 0 && len(envDirs) == 0 {
			cdDir, cdPhysical, cdErr := parseLiteralCdDir(args)
			if cdErr == "" {
				a.analyzed = append(a.analyzed, analyzedStmt{stmt: st, isCD: true, cdDir: cdDir, cdPhysical: cdPhysical})
				return true, ""
			}
			a.analyzed = append(a.analyzed, analyzedStmt{stmt: st, cdErr: cdErr})
			return true, ""
		}
		if reason := checkBareEnvAssignments(assigns); reason != "" {
			return true, reason
		}
		a.analyzed = append(a.analyzed, analyzedStmt{stmt: st, changesDirUnknown: true})
		return true, ""
	case "pushd", "popd":
		if reason := checkBareEnvAssignments(assigns); reason != "" {
			return true, reason
		}
		a.analyzed = append(a.analyzed, analyzedStmt{stmt: st, changesDirUnknown: true})
		return true, ""
	case "read":
		if len(a.compoundScopes) > 0 {
			a.compoundScopes[len(a.compoundScopes)-1].hasReadOrMapfile = true
		}
		return false, checkReadInvocation(args, st)
	case "mapfile", "readarray":
		if len(a.compoundScopes) > 0 {
			a.compoundScopes[len(a.compoundScopes)-1].hasReadOrMapfile = true
		}
		return false, checkMapfileInvocation(cmdBase, args, st)
	default:
		return false, checkShellBuiltinCommand(cmdBase, assigns, args, st)
	}
}

func checkShellBuiltinCommand(cmdBase string, assigns []envAssign, args []shellWord, st shellStmt) string {
	switch cmdBase {
	case "eval":
		return checkEvalInvocation(assigns, args)
	case "bash", "sh", "dash", "zsh", "ksh", "ash":
		return checkSubShellInvocation(cmdBase, assigns, args, st)
	case "xargs":
		return checkXargsInvocation(assigns, args)
	case "function":
		return "Definieren von Shell-Funktionen (function) ist im Modus enforce blockiert"
	case "alias":
		return checkAliasInvocation(args)
	case "enable":
		return checkEnableInvocation(args)
	case "hash":
		return checkHashInvocation(args)
	case "trap":
		return checkTrapInvocation(args)
	case "export":
		return checkExportInvocation(args)
	case "declare", "typeset", "readonly", "local":
		return checkDeclareInvocation(cmdBase, args)
	case "unset":
		return checkUnsetInvocation(args)
	case "printf":
		return checkPrintfInvocation(args)
	case "getopts":
		return checkGetoptsInvocation(args)
	case "let":
		return checkLetInvocation(args)
	case "wait":
		return checkWaitInvocation(args)
	case "set":
		return checkSetInvocation(args)
	case "test", "[":
		return checkTestInvocation(cmdBase, args)
	case "source", ".":
		return fmt.Sprintf("Einbinden externer Shell-Skripte (%s) ist im Modus enforce blockiert", cmdBase)
	default:
		return checkExtendedExecutorInvocation(cmdBase, assigns, args, st, 0)
	}
}

func (a *shellScriptAnalyzer) analyzeGitStmt(st shellStmt, cmdWord shellWord, dashedSub string, isDashedGit bool, assigns []envAssign, envDirs []DirChange, gitArgs []shellWord) string {
	if isDashedGit {
		gitArgs = prependShellWord(dashedSub, gitArgs)
	}
	gitRes := analyzeGitCommand(assigns, envDirs, gitArgs, isDashedGit)
	if gitRes.reason != "" {
		return gitRes.reason
	}
	if isDashedGit && strings.ContainsAny(cmdWord.value, "/\\") && !isTrustedGitExecPathBinary(context.Background(), cmdWord.value) {
		return fmt.Sprintf("Dashed-Git-Aufruf %q außerhalb von git --exec-path ist im Modus enforce blockiert", cmdWord.value)
	}
	if gitRes.isDelivery {
		if reason := checkBareEnvAssignments(assigns); reason != "" {
			return reason
		}
		a.deliveryCount++
		a.delivIdx = len(a.analyzed)
		label := "git push"
		if isDashedGit {
			label = "git-push"
		}
		a.analyzed = append(a.analyzed, analyzedStmt{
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
		return ""
	}
	if gitRes.pendingAlias {
		if stmtHasSubstitutions(st) || st.sepAfter == "(" {
			return fmt.Sprintf("Kommando- oder Prozess-Substitution bei Git-Alias %q ist im Modus enforce blockiert", "git "+gitRes.gitSubcommand)
		}
		if reason := checkBareEnvAssignments(assigns); reason != "" {
			return reason
		}
		a.pendingAliasIdxs = append(a.pendingAliasIdxs, len(a.analyzed))
		a.analyzed = append(a.analyzed, analyzedStmt{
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
		return ""
	}
	if reason := checkBareEnvAssignments(assigns); reason != "" {
		return reason
	}
	a.analyzed = append(a.analyzed, analyzedStmt{stmt: st})
	return ""
}

func (a *shellScriptAnalyzer) analyzeGhStmt(st shellStmt, assigns []envAssign, envDirs []DirChange, args []shellWord) string {
	isDeliv, label, ref, releaseTag, reason := analyzeGhCommand(assigns, envDirs, args)
	if reason != "" {
		return reason
	}
	if isDeliv {
		if reason := checkBareEnvAssignments(assigns); reason != "" {
			return reason
		}
		a.deliveryCount++
		a.delivIdx = len(a.analyzed)
		a.analyzed = append(a.analyzed, analyzedStmt{
			stmt:          st,
			isDelivery:    true,
			isGhDelivery:  true,
			ghReleaseTag:  releaseTag,
			deliveryLabel: label,
			targetRef:     ref,
			dirChanges:    envDirs,
		})
		return ""
	}
	if reason := checkBareEnvAssignments(assigns); reason != "" {
		return reason
	}
	a.analyzed = append(a.analyzed, analyzedStmt{stmt: st})
	return ""
}

func (a *shellScriptAnalyzer) validateDeliveryChain(targetIdx int) ([]DirChange, string) {
	deliv := a.analyzed[targetIdx]
	if deliv.stmt.hasSubshell || deliv.stmt.hasCompound || deliv.stmt.pipeFromPrev {
		return nil, fmt.Sprintf("Delivery-Kommando %q in Subshell, Block oder Pipeline ist im Modus enforce blockiert", deliv.deliveryLabel)
	}
	for i := targetIdx + 1; i < len(a.analyzed); i++ {
		if !a.analyzed[i].isEmpty {
			return nil, fmt.Sprintf("nachgelagerter Befehl nach Delivery-Kommando %q ist im Modus enforce blockiert", deliv.deliveryLabel)
		}
	}
	switch deliv.stmt.sepAfter {
	case "", ";", "\n":
	default:
		return nil, fmt.Sprintf("verkettetes Delivery-Kommando %q (%s) ist im Modus enforce blockiert", deliv.deliveryLabel, deliv.stmt.sepAfter)
	}

	var dirs []DirChange
	for i := range targetIdx {
		prev := a.analyzed[i]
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
		dirs = append(dirs, DirChange{Path: prev.cdDir, IsCd: true, Physical: prev.cdPhysical})
	}
	dirs = append(dirs, deliv.dirChanges...)
	return dirs, ""
}

func deliveryIntentFromAnalyzed(deliv analyzedStmt, dirChanges []DirChange) *DeliveryIntent {
	return &DeliveryIntent{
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
	}
}

func (a *shellScriptAnalyzer) buildIntent(insideNested bool) (*DeliveryIntent, string) {
	if insideNested {
		return a.buildNestedIntent()
	}
	if a.deliveryCount > 1 {
		return nil, "mehrere verkettete Delivery-Kommandos sind im Modus enforce blockiert"
	}
	if a.deliveryCount == 1 {
		deliv := a.analyzed[a.delivIdx]
		dirChanges, chainErr := a.validateDeliveryChain(a.delivIdx)
		if chainErr != "" {
			return nil, chainErr
		}
		if a.sawCoproc {
			return nil, coprocBlockReason
		}
		return deliveryIntentFromAnalyzed(deliv, dirChanges), ""
	}
	if a.sawCoproc {
		return nil, coprocBlockReason
	}
	if len(a.pendingAliasIdxs) == 0 {
		return nil, ""
	}
	return a.buildPendingAliasIntent(), ""
}

func (a *shellScriptAnalyzer) buildNestedIntent() (*DeliveryIntent, string) {
	if a.deliveryCount > 0 {
		deliv := a.analyzed[a.delivIdx]
		return deliveryIntentFromAnalyzed(deliv, deliv.dirChanges), ""
	}
	if len(a.pendingAliasIdxs) > 0 {
		deliv := a.analyzed[a.pendingAliasIdxs[0]]
		return &DeliveryIntent{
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
	if a.sawCoproc {
		return nil, coprocBlockReason
	}
	return nil, ""
}

func (a *shellScriptAnalyzer) buildPendingAliasIntent() *DeliveryIntent {
	// Keine direkten Delivery-Kommandos, aber ein oder mehrere unbekannte Git-Subkommandos
	// (mögliche Aliase): erst nach Alias-Auflösung gegen git config entscheiden, sodass
	// harmlose Aliase mit nachgelagerten Befehlen (z. B. "git co && git status") erlaubt
	// bleiben, während vorgelagerte Nicht-cd-Befehle (TOCTOU-Schutz gegen Alias-/Verzeichnis-
	// änderungen), Delivery-Aliase und unbekannte Subkommandos fail-closed blockiert werden.
	pendingRefs := make([]pendingGitAliasRef, 0, len(a.pendingAliasIdxs))
	for _, pIdx := range a.pendingAliasIdxs {
		stItem := a.analyzed[pIdx]
		_, chainErr := a.validateDeliveryChain(pIdx)
		aliasDirs, dirErr, preCmdErr := a.collectPendingAliasPrefix(pIdx, stItem)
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
	return &DeliveryIntent{
		CommandLabel:   a.analyzed[a.pendingAliasIdxs[0]].deliveryLabel,
		PendingAliases: pendingRefs,
	}
}

func (a *shellScriptAnalyzer) collectPendingAliasPrefix(pIdx int, stItem analyzedStmt) ([]DirChange, string, string) {
	var aliasDirs []DirChange
	dirErr := ""
	preCmdErr := ""
	for k := range pIdx {
		prev := a.analyzed[k]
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
			aliasDirs = append(aliasDirs, DirChange{Path: prev.cdDir, IsCd: true, Physical: prev.cdPhysical})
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
	return aliasDirs, dirErr, preCmdErr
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
	for idx, scope := range slices.Backward(scopes) {
		if scope.kind != kind {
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
			nextWords, blockReason := consumeCoprocKeyword(words, sepAfter, hasArith)
			if blockReason != "" {
				return nil, sawCompound, sawCoproc, blockReason
			}
			words = nextWords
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

func consumeCoprocKeyword(words []shellWord, sepAfter string, hasArith bool) ([]shellWord, string) {
	if len(words) <= 1 {
		return words[1:], ""
	}
	next := words[1]
	if next.isDynamic() {
		return nil, "dynamischer coproc-Aufruf ist im Modus enforce blockiert"
	}
	if isCoprocCompoundStart(next) {
		return words[1:], ""
	}
	if next.isEnvAssign && isProtectedShellEnvVar(next.envName) {
		return nil, fmt.Sprintf("Änderung der geschützten Variable %s über coproc ist im Modus enforce blockiert", next.envName)
	}
	if name := extractShellVarName(next.value); isProtectedShellEnvVar(name) {
		return nil, fmt.Sprintf("Änderung der geschützten Variable %s über coproc ist im Modus enforce blockiert", name)
	}
	if (len(words) > 2 && isCoprocCompoundStart(words[2])) || (len(words) == 2 && (sepAfter == "(" || hasArith)) {
		return words[2:], ""
	}
	return words[1:], ""
}
