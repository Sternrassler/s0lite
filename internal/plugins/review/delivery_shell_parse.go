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
