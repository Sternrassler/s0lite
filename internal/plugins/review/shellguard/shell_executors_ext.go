package shellguard

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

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
					if reason := checkFlagInlineScript(flags, j, args, &i, "script -c"); reason != "" {
						return reason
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

func analyzeFlockCmdString(cmdStr string) string {
	if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über flock -c (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
	}
	return ""
}

func skipFlockFlags(args []shellWord) (int, string) {
	analyzeFlockCmd := analyzeFlockCmdString
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return 0, "dynamische Option bei flock ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		switch {
		case val == "-c" || val == "--command":
			if i+1 >= len(args) {
				return 0, fmt.Sprintf("flock %s ohne Kommando ist im Modus enforce blockiert", val)
			}
			if args[i+1].isDynamic() {
				return 0, fmt.Sprintf("dynamisches Kommando bei flock %s ist im Modus enforce blockiert", val)
			}
			if reason := analyzeFlockCmd(args[i+1].value); reason != "" {
				return 0, reason
			}
			i += 2
		case strings.HasPrefix(val, "--command="):
			if reason := analyzeFlockCmd(strings.TrimPrefix(val, "--command=")); reason != "" {
				return 0, reason
			}
			i++
		case val == "-w" || val == "--wait" || val == "--timeout" || val == "-E" || val == "--conflict-exit-code":
			if i+1 < len(args) {
				i += 2
			} else {
				i++
			}
		case !strings.HasPrefix(val, "--") && len(val) > 1:
			if reason := scanFlockShortFlags(val[1:], args, &i); reason != "" {
				return 0, reason
			}
			i++
		default:
			i++
		}
	}
	return i, ""
}

func scanFlockShortFlags(flags string, args []shellWord, i *int) string {
	for j := 0; j < len(flags); j++ {
		switch flags[j] {
		case 'c':
			var cmdStr string
			if j+1 < len(flags) {
				cmdStr = flags[j+1:]
			} else {
				if *i+1 >= len(args) {
					return "flock -c ohne Kommando ist im Modus enforce blockiert"
				}
				if args[*i+1].isDynamic() {
					return "dynamisches Kommando bei flock -c ist im Modus enforce blockiert"
				}
				cmdStr = args[*i+1].value
				*i++
			}
			return analyzeFlockCmdString(cmdStr)
		case 'w', 'E':
			if j+1 >= len(flags) && *i+1 < len(args) {
				*i++
			}
			return ""
		}
	}
	return ""
}

func checkFlockInvocation(assigns []envAssign, args []shellWord, depth int) string {
	if reason := checkGitConfigOverrideAssigns(assigns, "flock"); reason != "" {
		return reason
	}
	i, errReason := skipFlockFlags(args)
	if errReason != "" {
		return errReason
	}
	analyzeFlockCmd := analyzeFlockCmdString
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
			if reason := scanSshShortFlags(w, val[1:], args, &i); reason != "" {
				return reason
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
					return cmdBase + " -c ohne Kommando ist im Modus enforce blockiert"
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
	for j := range args {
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

func checkFlagInlineScript(flags string, j int, args []shellWord, i *int, label string) string {
	var cmdStr string
	if j+1 < len(flags) {
		cmdStr = flags[j+1:]
	} else {
		if *i+1 >= len(args) {
			return label + " ohne Kommando ist im Modus enforce blockiert"
		}
		if args[*i+1].isDynamic() {
			return fmt.Sprintf("dynamisches Kommando bei %s ist im Modus enforce blockiert", label)
		}
		cmdStr = args[*i+1].value
		*i++
	}
	if subIntent, reason := analyzeShellScript(cmdStr, true); reason != "" {
		return reason
	} else if subIntent != nil {
		return fmt.Sprintf("Delivery-Konstrukt über %s (%s) ist im Modus enforce blockiert", label, subIntent.CommandLabel)
	}
	return ""
}

func scanSshShortFlags(w shellWord, flags string, args []shellWord, i *int) string {
	for j := 0; j < len(flags); j++ {
		ch := flags[j]
		if !strings.ContainsRune("BbcDEeFIiJLlmOopQRSWw", rune(ch)) {
			continue
		}
		var optVal string
		optDyn := false
		if j+1 < len(flags) {
			optVal = flags[j+1:]
			optDyn = w.isDynamic()
		} else if *i+1 < len(args) {
			optVal = args[*i+1].value
			optDyn = args[*i+1].isDynamic()
			*i++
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
		return ""
	}
	return ""
}
