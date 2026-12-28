package shellguard

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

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
	for i := range len(rest) {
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
		return shellName + " -c ohne literales Skript ist im Modus enforce blockiert"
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
	cmdIdx, errMsg := skipXargsFlags(args)
	if errMsg != "" {
		return errMsg
	}
	if cmdIdx < len(args) {
		if reason := checkXargsTargetCommand(assigns, args[cmdIdx:]); reason != "" {
			return reason
		}
	}
	return scanLiteralDeliveryWords("xargs", args)
}

func skipXargsFlags(args []shellWord) (int, string) {
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return 0, "dynamische Option bei xargs ist im Modus enforce blockiert"
		}
		val := w.value
		if val == "--" {
			return i + 1, ""
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			return i, ""
		}
		switch val {
		case "-I", "-L", "-n", "-P", "-d", "-s", "-a", "-E",
			"--replace", "--max-lines", "--max-args", "--max-procs",
			"--delimiter", "--max-chars", "--arg-file", "--eof":
			i += 2
		default:
			i++
		}
	}
	return i, ""
}

func checkXargsTargetCommand(assigns []envAssign, targetArgs []shellWord) string {
	innerAssigns, unwrapped, envDirs, queryOnly, _, unwrapErr := unwrapCommandPrefix(targetArgs)
	if unwrapErr != "" {
		return unwrapErr
	}
	allAssigns := make([]envAssign, 0, len(assigns)+len(innerAssigns))
	allAssigns = append(allAssigns, assigns...)
	allAssigns = append(allAssigns, innerAssigns...)
	if queryOnly || len(unwrapped) == 0 {
		return ""
	}
	if unwrapped[0].isDynamic() {
		return "dynamisches Kommando bei xargs ist im Modus enforce blockiert"
	}
	base := filepath.Base(unwrapped[0].value)
	if isShellExecutorName(base) {
		return fmt.Sprintf("xargs mit Shell-Ausführung (%s) ist im Modus enforce blockiert", base)
	}
	if dashedSub, isDashedGit := gitDashSubcommand(base); isDashedGit || base == "git" {
		if reason := checkXargsGitCommand(base, unwrapped[0].value, dashedSub, isDashedGit, allAssigns, envDirs, unwrapped[1:]); reason != "" {
			return reason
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
	return checkBareEnvAssignments(allAssigns)
}

func checkXargsGitCommand(base, rawCmd, dashedSub string, isDashedGit bool, assigns []envAssign, envDirs []DirChange, gitArgs []shellWord) string {
	if isDashedGit {
		gitArgs = prependShellWord(dashedSub, gitArgs)
	}
	gitRes := analyzeGitCommand(assigns, envDirs, gitArgs, isDashedGit)
	if gitRes.reason != "" {
		return "xargs " + gitRes.reason
	}
	if gitRes.isDelivery {
		if isDashedGit {
			return fmt.Sprintf("Delivery-Konstrukt über xargs %s ist im Modus enforce blockiert", base)
		}
		return "Delivery-Konstrukt über xargs git push ist im Modus enforce blockiert"
	}
	if isDashedGit && strings.ContainsAny(rawCmd, "/\\") && !isTrustedGitExecPathBinary(context.Background(), rawCmd) {
		return fmt.Sprintf("Dashed-Git-Aufruf %q über xargs außerhalb von git --exec-path ist im Modus enforce blockiert", rawCmd)
	}
	if gitRes.pendingAlias {
		return fmt.Sprintf("Delivery- oder Alias-Konstrukt über xargs git %s ist im Modus enforce blockiert", gitRes.gitSubcommand)
	}
	if !gitRes.hasSubcommand {
		return "xargs git ohne eindeutiges Subkommando ist im Modus enforce blockiert"
	}
	return ""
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
		if reason := checkNestedGitCommand(label, base, dashedSub, isDashedGit, allAssigns, envDirs, unwrapped); reason != "" {
			return reason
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

func checkNestedGitCommand(label, base, dashedSub string, isDashedGit bool, allAssigns []envAssign, envDirs []DirChange, unwrapped []shellWord) string {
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
	return ""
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
