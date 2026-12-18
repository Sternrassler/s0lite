package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type deliveryIntent struct {
	CommandLabel string
	DirChanges   []string
	TargetRef    string
}

type shellWord struct {
	value         string
	anyQuoted     bool
	hasVar        bool
	hasCmdSub     bool
	hasANSI       bool
	hasWildcard   bool
	isEnvAssign   bool
	envName       string
	envValDynamic bool
	cmdSubs       []string
}

func (w shellWord) isDynamic() bool {
	return w.hasVar || w.hasCmdSub || w.hasANSI
}

type shellStmt struct {
	words         []shellWord
	cmdSubs       []string // aus Redirections / unquoted Heredocs
	heredocBodies []string // rohe Heredoc-Bodys dieser Anweisung
	hasInputRedir bool
	sepAfter      string // "", ";", "\n", "&&", "||", "|", "|&", "&"
	pipeFromPrev  bool
	hasSubshell   bool
	hasCompound   bool
}

type envAssign struct {
	name    string
	dynamic bool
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

	var args map[string]any
	if len(call.Args) > 1 && call.Args[1] != nil {
		var mapOK bool
		args, mapOK = call.Args[1].(map[string]any)
		if !mapOK {
			return nil
		}
	}

	rc, _, cfgErr := e.effectiveConfig()
	if cfgErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("Review-Konfiguration ungültig: %v", cfgErr))
		return nil
	}
	if rc.Mode != ModeEnforce {
		return nil
	}

	if rawInput, exists := args["input"]; exists && rawInput != nil {
		inputStr, isStr := rawInput.(string)
		if !isStr {
			e.blockTerminalCall(call, fmt.Sprintf("ungültig typisiertes \"input\"-Argument (%T) im Modus enforce nicht erlaubt", rawInput))
			return nil
		}
		if inputStr != "" {
			e.blockTerminalCall(call, "Senden von \"input\" an einen laufenden Prozess ist im Modus enforce blockiert")
			return nil
		}
	}

	session, err := parseTerminalSessionArg(args["session"])
	if err != nil {
		e.blockTerminalCall(call, fmt.Sprintf("ungültige Session-ID: %v", err))
		return nil
	}

	resetFlag, err := parseTerminalBoolArg(args["reset"])
	if err != nil {
		e.blockTerminalCall(call, fmt.Sprintf("ungültiges \"reset\"-Argument: %v", err))
		return nil
	}

	var cmdStr string
	if rawCmd, exists := args["command"]; exists && rawCmd != nil {
		s, isStr := rawCmd.(string)
		if !isStr {
			e.blockTerminalCall(call, fmt.Sprintf("ungültig typisiertes \"command\"-Argument (%T)", rawCmd))
			return nil
		}
		cmdStr = s
	}
	if strings.TrimSpace(cmdStr) == "" {
		return nil
	}

	intent, blockReason := analyzeTerminalCommand(cmdStr)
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
	if resetFlag {
		e.blockTerminalCall(call, fmt.Sprintf("%s mit reset=true ist im Modus enforce blockiert, da der Reset das Shell-Arbeitsverzeichnis zurücksetzt", intent.CommandLabel))
		return nil
	}
	e.verifyDeliveryIntent(ctx, call, rc, session, intent)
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
	cwdRes, cwdErr := e.hooks().InvokeContext(ctx, "terminal.cwd", nil, session)
	if cwdErr != nil {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Shell-Arbeitsverzeichnis für Session %d nicht ermittelbar: %v", intent.CommandLabel, session, cwdErr))
		return
	}
	cwdStr, ok := cwdRes.(string)
	if !ok || strings.TrimSpace(cwdStr) == "" {
		e.blockTerminalCall(call, fmt.Sprintf("%s: aktuelles Shell-Arbeitsverzeichnis für Session %d fehlt", intent.CommandLabel, session))
		return
	}
	effectiveCwd := filepath.Clean(strings.TrimSpace(cwdStr))
	if info, statErr := os.Stat(effectiveCwd); statErr != nil || !info.IsDir() {
		e.blockTerminalCall(call, fmt.Sprintf("%s: Shell-Arbeitsverzeichnis %q ist kein erreichbares Verzeichnis", intent.CommandLabel, effectiveCwd))
		return
	}

	for _, dirChange := range intent.DirChanges {
		nextDir := dirChange
		if !filepath.IsAbs(nextDir) {
			nextDir = filepath.Join(effectiveCwd, nextDir)
		}
		effectiveCwd = filepath.Clean(nextDir)
		info, statErr := os.Stat(effectiveCwd)
		if statErr != nil || !info.IsDir() {
			e.blockTerminalCall(call, fmt.Sprintf("%s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", intent.CommandLabel, effectiveCwd))
			return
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
	if vErr != nil || !vRes.Passed {
		detail := ""
		if len(vRes.Violations) > 0 {
			detail = strings.Join(vRes.Violations, "; ")
		} else if vErr != nil {
			detail = vErr.Error()
		} else {
			detail = "Verify-Gate nicht bestanden"
		}
		e.blockTerminalCall(call, fmt.Sprintf("%s im Repository %q (Ref %q, Run %q) abgelehnt: %s",
			intent.CommandLabel, repoRoot, cleanRef, runID, detail))
		return
	}
}

func parseTerminalBoolArg(v any) (bool, error) {
	if v == nil {
		return false, nil
	}
	switch val := v.(type) {
	case bool:
		return val, nil
	case string:
		trimmed := strings.TrimSpace(val)
		if strings.EqualFold(trimmed, "true") {
			return true, nil
		}
		if trimmed == "" || strings.EqualFold(trimmed, "false") {
			return false, nil
		}
		return false, fmt.Errorf("ungültiger boolescher Wert %q", val)
	default:
		return false, fmt.Errorf("ungültiger boolescher Typ %T", v)
	}
}

func parseTerminalSessionArg(v any) (int, error) {
	if v == nil {
		return 0, nil
	}
	switch val := v.(type) {
	case int:
		return val, nil
	case int64:
		return int(val), nil
	case float64:
		if val != float64(int(val)) {
			return 0, fmt.Errorf("session muss ganzzahlig sein: %v", val)
		}
		return int(val), nil
	case json.Number:
		n, err := strconv.Atoi(strings.TrimSpace(string(val)))
		if err != nil {
			return 0, fmt.Errorf("ungültige session %q: %w", string(val), err)
		}
		return n, nil
	case string:
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, fmt.Errorf("ungültige session %q: %w", val, err)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("ungültiger session-Typ %T", v)
	}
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

	// Alle Kommando-Substitutionen ($(...) / Backticks) rekursiv prüfen,
	// auch innerhalb von Nicht-Delivery-Befehlen wie echo "$(git push)".
	for _, st := range stmts {
		for _, sub := range st.cmdSubs {
			if subIntent, reason := analyzeShellScript(sub, true); reason != "" {
				return nil, reason
			} else if subIntent != nil {
				return nil, fmt.Sprintf("dynamische Delivery-Konstruktion in Kommando-Substitution (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
			}
		}
		for _, w := range st.words {
			for _, sub := range w.cmdSubs {
				if subIntent, reason := analyzeShellScript(sub, true); reason != "" {
					return nil, reason
				} else if subIntent != nil {
					return nil, fmt.Sprintf("dynamische Delivery-Konstruktion in Kommando-Substitution (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
				}
			}
		}
	}

	type analyzedStmt struct {
		stmt          shellStmt
		isEmpty       bool
		isQueryOnly   bool
		isCD          bool
		cdDir         string
		cdErr         string
		isDelivery    bool
		deliveryLabel string
		targetRef     string
		dirChanges    []string
	}

	analyzed := make([]analyzedStmt, 0, len(stmts))
	deliveryCount := 0
	deliveryIdx := -1

	for idx, st := range stmts {
		words := stripLeadingShellKeywords(st.words)
		if len(words) == 0 {
			analyzed = append(analyzed, analyzedStmt{stmt: st, isEmpty: true})
			continue
		}

		// Pipe in eine Shell oder Eval-Konstrukte blockieren.
		assigns, unwrapped, envDirs, queryOnly, unwrapErr := unwrapCommandPrefix(words)
		if unwrapErr != "" {
			return nil, unwrapErr
		}
		if queryOnly {
			analyzed = append(analyzed, analyzedStmt{stmt: st, isQueryOnly: true})
			continue
		}
		if len(unwrapped) == 0 {
			analyzed = append(analyzed, analyzedStmt{stmt: st, isEmpty: true})
			continue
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
			if reason := checkEvalInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "bash", "sh", "dash", "zsh", "ksh", "ash":
			if reason := checkSubShellInvocation(cmdBase, unwrapped[1:], st); reason != "" {
				return nil, reason
			}
		case "xargs":
			if reason := checkXargsInvocation(unwrapped[1:]); reason != "" {
				return nil, reason
			}
		case "cd":
			if len(assigns) == 0 && len(envDirs) == 0 {
				cdDir, cdErr := parseLiteralCdDir(unwrapped[1:])
				if cdErr == "" {
					analyzed = append(analyzed, analyzedStmt{
						stmt:  st,
						isCD:  true,
						cdDir: cdDir,
					})
					continue
				}
				analyzed = append(analyzed, analyzedStmt{
					stmt:  st,
					cdErr: cdErr,
				})
				continue
			}
		}

		switch cmdBase {
		case "git":
			isDeliv, dirChanges, ref, reason := analyzeGitCommand(assigns, envDirs, unwrapped[1:])
			if reason != "" {
				return nil, reason
			}
			if isDeliv {
				deliveryCount++
				deliveryIdx = len(analyzed)
				analyzed = append(analyzed, analyzedStmt{
					stmt:          st,
					isDelivery:    true,
					deliveryLabel: "git push",
					targetRef:     ref,
					dirChanges:    dirChanges,
				})
				continue
			}
		case "gh":
			isDeliv, label, ref, reason := analyzeGhCommand(assigns, envDirs, unwrapped[1:])
			if reason != "" {
				return nil, reason
			}
			if isDeliv {
				deliveryCount++
				deliveryIdx = len(analyzed)
				analyzed = append(analyzed, analyzedStmt{
					stmt:          st,
					isDelivery:    true,
					deliveryLabel: label,
					targetRef:     ref,
					dirChanges:    envDirs,
				})
				continue
			}
		}

		analyzed = append(analyzed, analyzedStmt{stmt: st})
		_ = idx
	}

	if deliveryCount == 0 {
		return nil, ""
	}
	if insideNested {
		deliv := analyzed[deliveryIdx]
		return &deliveryIntent{
			CommandLabel: deliv.deliveryLabel,
			DirChanges:   deliv.dirChanges,
			TargetRef:    deliv.targetRef,
		}, ""
	}
	if deliveryCount > 1 {
		return nil, "mehrere verkettete Delivery-Kommandos sind im Modus enforce blockiert"
	}

	deliv := analyzed[deliveryIdx]
	if deliv.stmt.hasSubshell || deliv.stmt.hasCompound || deliv.stmt.pipeFromPrev {
		return nil, fmt.Sprintf("Delivery-Kommando %q in Subshell, Block oder Pipeline ist im Modus enforce blockiert", deliv.deliveryLabel)
	}
	for i := deliveryIdx + 1; i < len(analyzed); i++ {
		if !analyzed[i].isEmpty {
			return nil, fmt.Sprintf("nachgelagerter Befehl nach Delivery-Kommando %q ist im Modus enforce blockiert", deliv.deliveryLabel)
		}
	}
	switch deliv.stmt.sepAfter {
	case "", ";", "\n":
	default:
		return nil, fmt.Sprintf("verkettetes Delivery-Kommando %q (%s) ist im Modus enforce blockiert", deliv.deliveryLabel, deliv.stmt.sepAfter)
	}

	var dirChanges []string
	for i := 0; i < deliveryIdx; i++ {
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
		switch prev.stmt.sepAfter {
		case "&&", ";", "\n":
		default:
			return nil, fmt.Sprintf("ungültige Verkettung (%s) nach cd vor %q", prev.stmt.sepAfter, deliv.deliveryLabel)
		}
		dirChanges = append(dirChanges, prev.cdDir)
	}

	dirChanges = append(dirChanges, deliv.dirChanges...)
	return &deliveryIntent{
		CommandLabel: deliv.deliveryLabel,
		DirChanges:   dirChanges,
		TargetRef:    deliv.targetRef,
	}, ""
}

func stripLeadingShellKeywords(words []shellWord) []shellWord {
	for len(words) > 0 && !words[0].anyQuoted && !words[0].isDynamic() {
		switch words[0].value {
		case "if", "then", "elif", "else", "fi", "do", "done", "while", "until", "for", "case", "esac", "!", "{", "}":
			words = words[1:]
		default:
			return words
		}
	}
	return words
}

func isShellExecutorName(name string) bool {
	switch name {
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "fish", "eval", "source", ".":
		return true
	default:
		return false
	}
}

func unwrapCommandPrefix(words []shellWord) (assigns []envAssign, rest []shellWord, dirChanges []string, queryOnly bool, blockErr string) {
	i := 0
	for i < len(words) {
		w := words[i]
		if w.isEnvAssign {
			assigns = append(assigns, envAssign{name: w.envName, dynamic: w.envValDynamic || w.isDynamic()})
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
					assigns = append(assigns, envAssign{name: cur.envName, dynamic: cur.envValDynamic || cur.isDynamic()})
					i++
					continue
				}
				if cur.isDynamic() {
					return assigns, nil, dirChanges, false, "dynamisches Argument bei env ist im Modus enforce blockiert"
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
				case val == "-i" || val == "--ignore-environment" || val == "-0" || val == "--null" || val == "-v" || val == "--debug":
					i++
				case val == "-u" || val == "--unset" || val == "-C" || val == "--chdir" || val == "-S" || val == "--split-string":
					if i+1 >= len(words) {
						return assigns, nil, dirChanges, false, fmt.Sprintf("env-Option %q ohne Wert", val)
					}
					next := words[i+1]
					if val == "-C" || val == "--chdir" {
						if errMsg := validateLiteralDirWord(next, "env -C"); errMsg != "" {
							return assigns, nil, dirChanges, false, errMsg
						}
						dirChanges = append(dirChanges, next.value)
					}
					if val == "-S" || val == "--split-string" {
						if next.isDynamic() {
							return assigns, nil, dirChanges, false, "dynamisches env -S ist im Modus enforce blockiert"
						}
						if subIntent, reason := analyzeShellScript(next.value, true); reason != "" {
							return assigns, nil, dirChanges, false, reason
						} else if subIntent != nil {
							return assigns, nil, dirChanges, false, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
						}
					}
					i += 2
				case strings.HasPrefix(val, "--unset="):
					i++
				case strings.HasPrefix(val, "--chdir="):
					dir := strings.TrimPrefix(val, "--chdir=")
					if errMsg := validateLiteralDirString(dir, "env --chdir"); errMsg != "" {
						return assigns, nil, dirChanges, false, errMsg
					}
					dirChanges = append(dirChanges, dir)
					i++
				case strings.HasPrefix(val, "-C") && len(val) > 2:
					dir := val[2:]
					if errMsg := validateLiteralDirString(dir, "env -C"); errMsg != "" {
						return assigns, nil, dirChanges, false, errMsg
					}
					dirChanges = append(dirChanges, dir)
					i++
				case strings.HasPrefix(val, "--split-string=") || (strings.HasPrefix(val, "-S") && len(val) > 2):
					script := strings.TrimPrefix(val, "--split-string=")
					if strings.HasPrefix(val, "-S") {
						script = val[2:]
					}
					if subIntent, reason := analyzeShellScript(script, true); reason != "" {
						return assigns, nil, dirChanges, false, reason
					} else if subIntent != nil {
						return assigns, nil, dirChanges, false, fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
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
					return assigns, nil, dirChanges, false, "dynamisches Argument bei command ist im Modus enforce blockiert"
				}
				val := cur.value
				if val == "--" {
					i++
					break
				}
				if !strings.HasPrefix(val, "-") || val == "-" {
					break
				}
				if val == "-v" || val == "-V" {
					return assigns, nil, dirChanges, true, ""
				}
				i++
			}
			continue

		case "exec", "nohup", "builtin":
			i++
			for i < len(words) && !words[i].isDynamic() && words[i].value == "--" {
				i++
				break
			}
			continue

		case "time":
			i++
			for i < len(words) && !words[i].isDynamic() && (words[i].value == "-p" || words[i].value == "--") {
				isEnd := words[i].value == "--"
				i++
				if isEnd {
					break
				}
			}
			continue
		}
		break
	}
	return assigns, words[i:], dirChanges, false, ""
}

func checkEvalInvocation(args []shellWord) string {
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

func checkSubShellInvocation(shellName string, args []shellWord, st shellStmt) string {
	for _, body := range st.heredocBodies {
		if subIntent, reason := analyzeShellScript(body, true); reason != "" {
			return reason
		} else if subIntent != nil {
			return fmt.Sprintf("Delivery-Konstrukt über %s-Heredoc (%s) ist im Modus enforce blockiert", shellName, subIntent.CommandLabel)
		}
	}
	if st.hasInputRedir && len(st.heredocBodies) == 0 {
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

func checkXargsInvocation(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.isDynamic() {
			continue
		}
		base := filepath.Base(w.value)
		if isShellExecutorName(base) {
			return fmt.Sprintf("xargs mit Shell-Ausführung (%s) ist im Modus enforce blockiert", base)
		}
		if base == "git" && i+1 < len(args) && !args[i+1].isDynamic() && args[i+1].value == "push" {
			return "Delivery-Konstrukt über xargs git push ist im Modus enforce blockiert"
		}
		if base == "gh" && i+2 < len(args) && !args[i+1].isDynamic() && !args[i+2].isDynamic() {
			if (args[i+1].value == "pr" && (args[i+2].value == "create" || args[i+2].value == "merge")) ||
				(args[i+1].value == "release" && (args[i+2].value == "create" || args[i+2].value == "upload")) {
				return fmt.Sprintf("Delivery-Konstrukt über xargs gh %s %s ist im Modus enforce blockiert", args[i+1].value, args[i+2].value)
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
	if trimmed == "" || trimmed == "-" || trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		return fmt.Sprintf("nicht eindeutiges Zielverzeichnis %q bei %s im Modus enforce blockiert", dir, label)
	}
	if strings.ContainsAny(dir, "*?[") {
		return fmt.Sprintf("Wildcards im Zielverzeichnis %q bei %s im Modus enforce blockiert", dir, label)
	}
	return ""
}

func parseLiteralCdDir(args []shellWord) (string, string) {
	var pos []shellWord
	afterEnd := false
	for _, w := range args {
		if w.isDynamic() {
			return "", "dynamisches Ziel bei cd ist im Modus enforce blockiert"
		}
		if !afterEnd && w.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && (w.value == "-L" || w.value == "-P" || w.value == "-e") {
			continue
		}
		if !afterEnd && strings.HasPrefix(w.value, "-") {
			return "", fmt.Sprintf("nicht eindeutige cd-Option %q", w.value)
		}
		pos = append(pos, w)
	}
	if len(pos) != 1 {
		return "", "cd erfordert genau ein literales Zielverzeichnis"
	}
	if errMsg := validateLiteralDirWord(pos[0], "cd"); errMsg != "" {
		return "", errMsg
	}
	return pos[0].value, ""
}

func hasForbiddenGitEnv(assigns []envAssign) string {
	for _, a := range assigns {
		if a.name == "GIT_DIR" || a.name == "GIT_WORK_TREE" {
			return fmt.Sprintf("Umgebungsvariable %s ist im Modus enforce für Delivery-Kommandos blockiert", a.name)
		}
		if a.dynamic && (a.name == "PATH" || strings.HasPrefix(a.name, "GIT_") || strings.HasPrefix(a.name, "GH_")) {
			return fmt.Sprintf("dynamische Zuweisung an %s ist im Modus enforce blockiert", a.name)
		}
	}
	return ""
}

func analyzeGitCommand(assigns []envAssign, envDirs []string, args []shellWord) (isDelivery bool, dirChanges []string, targetRef string, reason string) {
	dirChanges = append(dirChanges, envDirs...)
	forbiddenGitOpt := false
	var forbiddenOptReason string

	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value

		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && (strings.HasPrefix(val, "-") || i == 0) {
			return false, nil, "", "dynamische Option oder Subkommando bei git ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}

		switch {
		case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
			forbiddenGitOpt = true
			forbiddenOptReason = "--git-dir ist im Modus enforce bei Delivery-Kommandos blockiert"
			if val == "--git-dir" {
				i += 2
			} else {
				i++
			}
		case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
			forbiddenGitOpt = true
			forbiddenOptReason = "--work-tree ist im Modus enforce bei Delivery-Kommandos blockiert"
			if val == "--work-tree" {
				i += 2
			} else {
				i++
			}
		case val == "-C":
			if i+1 >= len(args) {
				return false, nil, "", "git -C ohne Verzeichnisangabe"
			}
			if errMsg := validateLiteralDirWord(args[i+1], "git -C"); errMsg != "" {
				return false, nil, "", errMsg
			}
			dirChanges = append(dirChanges, args[i+1].value)
			i += 2
		case strings.HasPrefix(val, "-C") && len(val) > 2:
			dir := val[2:]
			if errMsg := validateLiteralDirString(dir, "git -C"); errMsg != "" {
				return false, nil, "", errMsg
			}
			dirChanges = append(dirChanges, dir)
			i++
		case val == "-c" || val == "--namespace" || val == "--super-prefix" || val == "--exec-path" || val == "--config-env" || val == "--attr-source":
			if i+1 >= len(args) {
				return false, nil, "", fmt.Sprintf("git-Option %q ohne Wert", val)
			}
			if val == "-c" && !args[i+1].isDynamic() {
				kvLower := strings.ToLower(strings.TrimSpace(args[i+1].value))
				if strings.HasPrefix(kvLower, "core.worktree=") {
					forbiddenGitOpt = true
					forbiddenOptReason = "-c core.worktree ist im Modus enforce bei Delivery-Kommandos blockiert"
				}
			}
			i += 2
		case strings.HasPrefix(val, "-c") && len(val) > 2:
			kvLower := strings.ToLower(strings.TrimSpace(val[2:]))
			if strings.HasPrefix(kvLower, "core.worktree=") {
				forbiddenGitOpt = true
				forbiddenOptReason = "-c core.worktree ist im Modus enforce bei Delivery-Kommandos blockiert"
			}
			i++
		case strings.HasPrefix(val, "--namespace=") || strings.HasPrefix(val, "--super-prefix=") ||
			strings.HasPrefix(val, "--exec-path=") || strings.HasPrefix(val, "--config-env=") ||
			strings.HasPrefix(val, "--attr-source=") || strings.HasPrefix(val, "--list-cmds="):
			i++
		case val == "--version" || val == "--help" || val == "-h" || val == "--paginate" || val == "-p" ||
			val == "--no-pager" || val == "-P" || val == "--no-replace-objects" || val == "--bare" ||
			val == "--literal-pathspecs" || val == "--glob-pathspecs" || val == "--noglob-pathspecs" ||
			val == "--icase-pathspecs" || val == "--no-optional-locks" || val == "--no-lazy-fetch" ||
			val == "--no-advice":
			i++
		default:
			i++
		}
	}

	if i >= len(args) {
		return false, nil, "", ""
	}
	sub := args[i]
	if sub.isDynamic() {
		return false, nil, "", "dynamisches git-Subkommando ist im Modus enforce blockiert"
	}
	if sub.value != "push" {
		return false, nil, "", ""
	}

	if envErr := hasForbiddenGitEnv(assigns); envErr != "" {
		return true, nil, "", envErr
	}
	if forbiddenGitOpt {
		return true, nil, "", forbiddenOptReason
	}

	ref, pushErr := parseGitPushArgs(args[i+1:])
	if pushErr != "" {
		return true, nil, "", pushErr
	}
	return true, dirChanges, ref, ""
}

func parseGitPushArgs(args []shellWord) (string, string) {
	var pos []shellWord
	afterEnd := false
	hasRepoFlag := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.isDynamic() {
			return "", "dynamisches Argument bei git push ist im Modus enforce blockiert"
		}
		val := w.value
		if !afterEnd && val == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && strings.HasPrefix(val, "-") && val != "-" {
			switch {
			case val == "--git-dir" || strings.HasPrefix(val, "--git-dir="):
				return "", "--git-dir ist bei git push im Modus enforce blockiert"
			case val == "--work-tree" || strings.HasPrefix(val, "--work-tree="):
				return "", "--work-tree ist bei git push im Modus enforce blockiert"
			case val == "--all":
				return "", "git push --all ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"
			case val == "--mirror":
				return "", "git push --mirror ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"
			case val == "--tags":
				return "", "git push --tags ist im Modus enforce wegen nicht eindeutiger Ziel-Ref blockiert"
			case val == "--delete" || val == "-d":
				return "", fmt.Sprintf("git push %s ist im Modus enforce blockiert", val)
			case !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'd'):
				return "", fmt.Sprintf("git push %s (delete) ist im Modus enforce blockiert", val)
			case val == "--repo":
				if i+1 >= len(args) {
					return "", "git push --repo ohne Wert"
				}
				if args[i+1].isDynamic() {
					return "", "dynamisches --repo bei git push ist im Modus enforce blockiert"
				}
				hasRepoFlag = true
				i++
			case strings.HasPrefix(val, "--repo="):
				hasRepoFlag = true
			case val == "-o" || val == "--push-option" || val == "--receive-pack" || val == "--exec":
				if i+1 >= len(args) {
					return "", fmt.Sprintf("git push Option %q ohne Wert", val)
				}
				if args[i+1].isDynamic() {
					return "", fmt.Sprintf("dynamischer Wert für git push %s ist im Modus enforce blockiert", val)
				}
				i++
			case strings.HasPrefix(val, "-o") && len(val) > 2:
			case strings.HasPrefix(val, "--push-option=") || strings.HasPrefix(val, "--receive-pack=") ||
				strings.HasPrefix(val, "--exec=") || strings.HasPrefix(val, "--signed=") ||
				strings.HasPrefix(val, "--force-with-lease=") || strings.HasPrefix(val, "--recurse-submodules="):
			case val == "-f" || val == "--force" || val == "--force-with-lease" || val == "--force-if-includes" ||
				val == "-u" || val == "--set-upstream" || val == "-n" || val == "--dry-run" ||
				val == "-v" || val == "--verbose" || val == "-q" || val == "--quiet" ||
				val == "--porcelain" || val == "--progress" || val == "--no-progress" ||
				val == "--verify" || val == "--no-verify" || val == "--atomic" || val == "--no-atomic" ||
				val == "--signed" || val == "--no-signed" || val == "--thin" || val == "--no-thin" ||
				val == "--follow-tags" || val == "--ipv4" || val == "-4" || val == "--ipv6" || val == "-6":
			case !strings.HasPrefix(val, "--") && len(val) > 2 && isValidPushShortFlagCluster(val[1:]):
			default:
				return "", fmt.Sprintf("unbekannte Option %q bei git push ist im Modus enforce blockiert", val)
			}
			continue
		}
		pos = append(pos, w)
	}

	if hasRepoFlag && len(pos) > 0 {
		return "", "Kombination aus --repo und Positionsargumenten bei git push ist nicht eindeutig"
	}

	switch len(pos) {
	case 0:
		return "HEAD", ""
	case 1:
		repo := strings.TrimSpace(pos[0].value)
		if repo == "" || pos[0].hasWildcard || strings.ContainsAny(repo, "*?[") {
			return "", fmt.Sprintf("Ziel-Repository %q bei git push ist nicht eindeutig", pos[0].value)
		}
		if strings.HasPrefix(repo, ":") || strings.HasPrefix(repo, "+:") {
			return "", fmt.Sprintf("Refspec %q (:dst) ohne Quell-Ref ist im Modus enforce blockiert", repo)
		}
		if strings.Contains(repo, ":") && !looksLikeRemoteURL(repo) {
			return "", fmt.Sprintf("Zielargument %q bei git push ist ohne explizites Remote nicht eindeutig", repo)
		}
		return "HEAD", ""
	case 2:
		repo := strings.TrimSpace(pos[0].value)
		if repo == "" || pos[0].hasWildcard || strings.ContainsAny(repo, "*?[") {
			return "", fmt.Sprintf("Ziel-Repository %q bei git push ist nicht eindeutig", pos[0].value)
		}
		return parseGitPushRefspec(pos[1])
	default:
		return "", "mehrere Ziel-Refs bei git push sind im Modus enforce nicht eindeutig"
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

func analyzeGhCommand(assigns []envAssign, _ []string, args []shellWord) (isDelivery bool, label string, targetRef string, reason string) {
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if w.isDynamic() && strings.HasPrefix(val, "-") {
			return false, "", "", "dynamische Option bei gh ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		if val == "-R" || val == "--repo" {
			if i+1 >= len(args) {
				return false, "", "", fmt.Sprintf("gh-Option %q ohne Wert", val)
			}
			if args[i+1].isDynamic() {
				return false, "", "", "dynamisches --repo bei gh ist im Modus enforce blockiert"
			}
			i += 2
			continue
		}
		i++
	}

	if i >= len(args) {
		return false, "", "", ""
	}
	group := args[i]
	if group.isDynamic() {
		return false, "", "", "dynamisches gh-Subkommando ist im Modus enforce blockiert"
	}
	if group.value != "pr" && group.value != "release" {
		return false, "", "", ""
	}
	if i+1 >= len(args) {
		return false, "", "", ""
	}
	action := args[i+1]
	if action.isDynamic() {
		return false, "", "", fmt.Sprintf("dynamische gh-%s-Aktion ist im Modus enforce blockiert", group.value)
	}

	isDeliv := (group.value == "pr" && (action.value == "create" || action.value == "merge")) ||
		(group.value == "release" && (action.value == "create" || action.value == "upload"))
	if !isDeliv {
		return false, "", "", ""
	}

	label = "gh " + group.value + " " + action.value
	if envErr := hasForbiddenGitEnv(assigns); envErr != "" {
		return true, label, "", envErr
	}

	ref, errMsg := parseGhDeliveryRefArgs(label, args[i+2:])
	if errMsg != "" {
		return true, label, "", errMsg
	}
	return true, label, ref, ""
}

func parseGhDeliveryRefArgs(label string, args []shellWord) (string, string) {
	var headRef string
	var targetRef string
	afterEnd := false

	for i := 0; i < len(args); i++ {
		w := args[i]
		if w.hasCmdSub || w.hasANSI {
			return "", fmt.Sprintf("dynamische Substitution bei %s ist im Modus enforce blockiert", label)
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
					return "", fmt.Sprintf("%s: Option %s ohne Ref-Wert", label, val)
				}
				next := args[i+1]
				if next.isDynamic() {
					return "", fmt.Sprintf("%s: dynamische Ziel-Ref bei %s ist im Modus enforce blockiert", label, val)
				}
				if errMsg := assignUniqueRef(&headRef, next, label, val); errMsg != "" {
					return "", errMsg
				}
				i++
				continue

			case strings.HasPrefix(val, "--head=") || strings.HasPrefix(val, "-H="):
				if w.isDynamic() {
					return "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --head ist im Modus enforce blockiert", label)
				}
				_, rawRef, _ := strings.Cut(val, "=")
				if errMsg := assignUniqueRef(&headRef, shellWord{value: rawRef, hasWildcard: w.hasWildcard}, label, "--head"); errMsg != "" {
					return "", errMsg
				}
				continue

			case strings.HasPrefix(val, "-H") && len(val) > 2:
				if w.isDynamic() {
					return "", fmt.Sprintf("%s: dynamische Ziel-Ref bei -H ist im Modus enforce blockiert", label)
				}
				if errMsg := assignUniqueRef(&headRef, shellWord{value: val[2:], hasWildcard: w.hasWildcard}, label, "-H"); errMsg != "" {
					return "", errMsg
				}
				continue

			case val == "--target":
				if i+1 >= len(args) {
					return "", fmt.Sprintf("%s: Option --target ohne Ref-Wert", label)
				}
				next := args[i+1]
				if next.isDynamic() {
					return "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --target ist im Modus enforce blockiert", label)
				}
				if errMsg := assignUniqueRef(&targetRef, next, label, "--target"); errMsg != "" {
					return "", errMsg
				}
				i++
				continue

			case strings.HasPrefix(val, "--target="):
				if w.isDynamic() {
					return "", fmt.Sprintf("%s: dynamische Ziel-Ref bei --target ist im Modus enforce blockiert", label)
				}
				rawRef := strings.TrimPrefix(val, "--target=")
				if errMsg := assignUniqueRef(&targetRef, shellWord{value: rawRef, hasWildcard: w.hasWildcard}, label, "--target"); errMsg != "" {
					return "", errMsg
				}
				continue

			case val == "--repo" || val == "-R":
				if i+1 >= len(args) {
					return "", fmt.Sprintf("%s: Option %s ohne Wert", label, val)
				}
				if args[i+1].isDynamic() {
					return "", fmt.Sprintf("%s: dynamisches Ziel-Repository bei %s ist im Modus enforce blockiert", label, val)
				}
				i++
				continue

			case strings.HasPrefix(val, "--repo=") || strings.HasPrefix(val, "-R="):
				if w.isDynamic() {
					return "", fmt.Sprintf("%s: dynamisches Ziel-Repository ist im Modus enforce blockiert", label)
				}
				continue

			case strings.HasPrefix(val, "-") && val != "-":
				continue
			}
		}

		// Positionsargument: bei variabler Expansion oder Wildcards in Ref/Tag blockieren.
		if w.isDynamic() {
			return "", fmt.Sprintf("%s: dynamisches Positionsargument ist im Modus enforce blockiert", label)
		}
		if w.hasWildcard || strings.ContainsAny(val, "*?[") {
			return "", fmt.Sprintf("%s: Wildcards in Zielargument %q sind im Modus enforce blockiert", label, val)
		}
	}

	if headRef != "" && targetRef != "" && headRef != targetRef {
		return "", fmt.Sprintf("%s: widersprüchliche Ziel-Refs (--head=%q, --target=%q)", label, headRef, targetRef)
	}
	if headRef != "" {
		return headRef, ""
	}
	if targetRef != "" {
		return targetRef, ""
	}
	return "HEAD", ""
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
	inSubshellDepth := 0
	inBraceGroup := false

	flushStmt := func(sep string) {
		if len(cur.words) > 0 || len(cur.cmdSubs) > 0 || len(cur.heredocBodies) > 0 || cur.hasInputRedir || cur.hasSubshell || cur.hasCompound {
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
						subWord, _, _ := parseShellWord(`"`+strings.ReplaceAll(body, `"`, `\"`)+`"`, 0)
						stmts[hd.stmtIdx].cmdSubs = append(stmts[hd.stmtIdx].cmdSubs, subWord.cmdSubs...)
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

		// Einzelzeichen-Operatoren.
		switch src[i] {
		case ';', '|', '&':
			op := src[i : i+1]
			flushStmt(op)
			i++
			continue
		case '(':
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
			cur.cmdSubs = append(cur.cmdSubs, w.cmdSubs...)
			continue
		}
		cur.words = append(cur.words, w)
	}

	if len(cur.words) > 0 || len(cur.cmdSubs) > 0 || len(cur.heredocBodies) > 0 || cur.hasInputRedir {
		stmts = append(stmts, cur)
	}
	if len(pending) > 0 {
		return nil, fmt.Errorf("ungeschlossenes Heredoc (%q)", pending[0].delim)
	}
	return stmts, nil
}

func parseShellWord(src string, start int) (shellWord, int, error) {
	var w shellWord
	var val strings.Builder
	n := len(src)
	i := start
	seenQuoted := false
	eqChecked := false

	for i < n {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
			ch == ';' || ch == '&' || ch == '|' || ch == '(' || ch == ')' || ch == '<' || ch == '>' {
			break
		}

		switch ch {
		case '\'':
			w.anyQuoted = true
			seenQuoted = true
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return w, 0, errors.New("ungeschlossenes einfaches Anführungszeichen")
			}
			val.WriteString(src[i : i+end])
			i += end + 1

		case '"':
			w.anyQuoted = true
			seenQuoted = true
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
					if w.isEnvAssign {
						w.envValDynamic = true
					}
					i = nextPos
					continue
				}
				val.WriteByte(dc)
				i++
			}
			if !closed {
				return w, 0, errors.New("ungeschlossenes doppeltes Anführungszeichen")
			}

		case '\\':
			w.anyQuoted = true
			seenQuoted = true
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
			if i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
				quote := src[i+1]
				w.anyQuoted = true
				w.hasANSI = true
				seenQuoted = true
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
			if w.isEnvAssign {
				w.envValDynamic = true
			}
			i = nextPos

		default:
			if ch == '=' && !eqChecked && !seenQuoted {
				eqChecked = true
				prefix := val.String()
				if isValidShellVarName(prefix) {
					w.isEnvAssign = true
					w.envName = prefix
				}
			}
			if ch == '*' || ch == '?' || ch == '[' {
				w.hasWildcard = true
			}
			val.WriteByte(ch)
			i++
		}
	}

	w.value = val.String()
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
			endPos, err := scanArithExpansion(src, idx+3)
			if err != nil {
				return 0, true, err
			}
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
				if src[i] == '$' && i+1 < n && src[i+1] == '(' {
					if i+2 < n && src[i+2] == '(' {
						endPos, err := scanArithExpansion(src, i+3)
						if err != nil {
							return 0, err
						}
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
			if i+1 < n && src[i+1] == '(' {
				inner, endPos, err := scanCmdSubParen(src, i+2)
				if err != nil {
					return 0, err
				}
				w.hasCmdSub = true
				w.cmdSubs = append(w.cmdSubs, inner)
				i = endPos
				continue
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
				return i + 1, nil
			}
			i++
		default:
			i++
		}
	}
	return 0, errors.New("ungeschlossene Variablenexpansion ${...}")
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
