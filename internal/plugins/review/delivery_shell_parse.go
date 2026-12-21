package review

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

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
