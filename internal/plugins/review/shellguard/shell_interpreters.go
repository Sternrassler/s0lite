package shellguard

import (
	"fmt"
	"path/filepath"
	"strings"
)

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

type scriptInterpreterCheck struct {
	cmdBase       string
	kind          string
	hasInlineCode bool
	hasScriptFile bool
	hasModuleFlag bool
}

func (c *scriptInterpreterCheck) checkCodeWord(w shellWord) string {
	c.hasInlineCode = true
	if isBareDynamicCodeWord(w) {
		return fmt.Sprintf("dynamischer Code bei %s ist im Modus enforce blockiert", c.cmdBase)
	}
	return checkInlineCodeForDelivery(c.cmdBase, w.value, true)
}

func (c *scriptInterpreterCheck) checkDerivedWord(w shellWord, value string) string {
	return c.checkCodeWord(shellWord{
		value:     value,
		hasVar:    w.hasVar,
		hasCmdSub: w.hasCmdSub,
		hasANSI:   w.hasANSI,
	})
}

func checkScriptInterpreterInvocation(cmdBase, kind string, assigns []envAssign, args []shellWord, st shellStmt) string {
	if reason := checkGitConfigOverrideAssigns(assigns, cmdBase); reason != "" {
		return reason
	}
	c := scriptInterpreterCheck{cmdBase: cmdBase, kind: kind}
	var reason string
	switch kind {
	case "python":
		reason = c.scanPython(args)
	case "perl", "ruby", "lua", "rscript":
		reason = c.scanShortEvalInterpreter(args)
	case "node", "julia":
		reason = c.scanNodeOrJulia(args)
	case "deno":
		reason = c.scanDeno(args)
	case "php":
		reason = c.scanPHP(args)
	case "pwsh":
		reason = c.scanPwsh(args)
	case "awk":
		return c.scanAwk(args)
	}
	if reason != "" {
		return reason
	}
	return c.checkStdinInputs(st)
}

func (c *scriptInterpreterCheck) checkStdinInputs(st shellStmt) string {
	if c.hasInlineCode || c.hasScriptFile || c.hasModuleFlag {
		return ""
	}
	if st.pipeFromPrev {
		return fmt.Sprintf("Pipe in Skript-Interpreter (%s) ist im Modus enforce blockiert", c.cmdBase)
	}
	for _, body := range st.heredocBodies {
		if reason := checkInlineCodeForDelivery(c.cmdBase, body, true); reason != "" {
			return reason
		}
	}
	for _, hs := range st.hereStrings {
		if reason := checkInlineCodeForDelivery(c.cmdBase, hs.value, true); reason != "" {
			return reason
		}
	}
	return ""
}

func (c *scriptInterpreterCheck) scanPython(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			if i+1 < len(args) {
				c.hasScriptFile = true
			}
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			c.hasScriptFile = true
			break
		}
		if val == "-c" {
			if i+1 >= len(args) {
				return c.cmdBase + " -c ohne Code ist im Modus enforce blockiert"
			}
			return c.checkCodeWord(args[i+1])
		}
		if val == "-m" {
			c.hasModuleFlag = true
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
					return c.checkDerivedWord(w, val[cPos+1:])
				}
				if i+1 >= len(args) {
					return c.cmdBase + " -c ohne Code ist im Modus enforce blockiert"
				}
				return c.checkCodeWord(args[i+1])
			}
			if strings.ContainsRune(val[1:], 'm') {
				c.hasModuleFlag = true
				break
			}
		}
	}
	return ""
}

func (c *scriptInterpreterCheck) scanShortEvalInterpreter(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			if i+1 < len(args) {
				c.hasScriptFile = true
			}
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			c.hasScriptFile = true
			break
		}
		if val == "-e" || (c.kind == "perl" && val == "-E") {
			if i+1 >= len(args) {
				return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", c.cmdBase, val)
			}
			if reason := c.checkCodeWord(args[i+1]); reason != "" {
				return reason
			}
			i++
			continue
		}
		if !strings.HasPrefix(val, "--") && len(val) > 1 {
			consumed, reason := c.scanShortEvalCluster(w, args, i)
			if reason != "" {
				return reason
			}
			if consumed {
				i++
			}
		}
	}
	return ""
}

func (c *scriptInterpreterCheck) scanShortEvalCluster(w shellWord, args []shellWord, i int) (bool, string) {
	flags := w.value[1:]
	for j := range len(flags) {
		if flags[j] != 'e' && (c.kind != "perl" || flags[j] != 'E') {
			continue
		}
		if j+1 < len(flags) {
			return false, c.checkDerivedWord(w, flags[j+1:])
		}
		if i+1 >= len(args) {
			return false, fmt.Sprintf("%s -%c ohne Code ist im Modus enforce blockiert", c.cmdBase, flags[j])
		}
		return true, c.checkCodeWord(args[i+1])
	}
	return false, ""
}

func (c *scriptInterpreterCheck) scanNodeOrJulia(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			if i+1 < len(args) {
				c.hasScriptFile = true
			}
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			c.hasScriptFile = true
			break
		}
		switch {
		case val == "-e" || val == "--eval" || val == "-p" || val == "--print" || (c.kind == "julia" && val == "-E"):
			if i+1 >= len(args) {
				return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", c.cmdBase, val)
			}
			if reason := c.checkCodeWord(args[i+1]); reason != "" {
				return reason
			}
			i++
		case strings.HasPrefix(val, "--eval=") || strings.HasPrefix(val, "--print="):
			_, code, _ := strings.Cut(val, "=")
			if reason := c.checkDerivedWord(w, code); reason != "" {
				return reason
			}
		case !strings.HasPrefix(val, "--") && len(val) > 2 &&
			(val[1] == 'e' || (c.kind == "node" && val[1] == 'p') || (c.kind == "julia" && val[1] == 'E')):
			if reason := c.checkDerivedWord(w, val[2:]); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func (c *scriptInterpreterCheck) scanDeno(args []shellWord) string {
	if len(args) > 0 && !args[0].isDynamic() && args[0].value == "eval" {
		for i := 1; i < len(args); i++ {
			w := args[i]
			if !w.isDynamic() && strings.HasPrefix(w.value, "-") && w.value != "-" {
				continue
			}
			if reason := c.checkCodeWord(w); reason != "" {
				return reason
			}
		}
		return ""
	}
	if reason := scanLiteralDeliveryWords(c.cmdBase, args); reason != "" {
		return reason
	}
	if len(args) > 0 {
		c.hasScriptFile = true
	}
	return ""
}

func (c *scriptInterpreterCheck) scanPHP(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			if i+1 < len(args) {
				c.hasScriptFile = true
			}
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			c.hasScriptFile = true
			break
		}
		if val == "-r" || val == "-R" || val == "-B" || val == "-E" {
			if i+1 >= len(args) {
				return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", c.cmdBase, val)
			}
			if reason := c.checkCodeWord(args[i+1]); reason != "" {
				return reason
			}
			i++
			continue
		}
		if len(val) > 2 && val[0] == '-' && (val[1] == 'r' || val[1] == 'R' || val[1] == 'B' || val[1] == 'E') {
			if reason := c.checkDerivedWord(w, val[2:]); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func (c *scriptInterpreterCheck) scanPwsh(args []shellWord) string {
	for i := range args {
		w := args[i]
		lower := strings.ToLower(w.value)
		if lower == "-c" || lower == "-command" {
			if i+1 >= len(args) {
				return fmt.Sprintf("%s %s ohne Code ist im Modus enforce blockiert", c.cmdBase, w.value)
			}
			return c.checkCodeWord(args[i+1])
		}
		if !strings.HasPrefix(w.value, "-") {
			c.hasScriptFile = true
			break
		}
	}
	return ""
}

func (c *scriptInterpreterCheck) scanAwk(args []shellWord) string {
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
		return c.checkCodeWord(args[i])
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
			if reason := checkInlineGitTokens(interpreter, toks, idx); reason != "" {
				return reason
			}
		}
		if base == "gh" {
			if reason := checkInlineGhTokens(interpreter, toks, idx); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func checkInlineGitTokens(interpreter string, toks []string, idx int) string {
	for k := idx + 1; k < len(toks) && k <= idx+8; k++ {
		t := toks[k]
		if strings.HasPrefix(t, "-") {
			if reason, step := checkInlineGitFlag(interpreter, toks, k); reason != "" {
				return reason
			} else if step > 0 {
				k += step
			}
			continue
		}
		return checkInlineGitSubcommand(interpreter, toks, k)
	}
	return ""
}

func checkInlineGitFlag(interpreter string, toks []string, k int) (string, int) {
	t := toks[k]
	if t == "--git-dir" || t == "--work-tree" || t == "--exec-path" || t == "--config-env" || t == "--bare" {
		return fmt.Sprintf("Delivery-/Config-Muster \"git %s\" in %s-Code ist im Modus enforce blockiert", t, interpreter), 0
	}
	if t == "-c" && k+1 < len(toks) {
		if isForbiddenGitConfigKey(strings.ToLower(toks[k+1])) {
			return fmt.Sprintf("Config-Muster \"git -c %s\" in %s-Code ist im Modus enforce blockiert", toks[k+1], interpreter), 0
		}
		return "", 1
	}
	if strings.HasPrefix(t, "-c") && len(t) > 2 && isForbiddenGitConfigKey(strings.ToLower(t[2:])) {
		return fmt.Sprintf("Config-Muster \"git %s\" in %s-Code ist im Modus enforce blockiert", t, interpreter), 0
	}
	if t == "-C" || t == "--namespace" || t == "--super-prefix" || t == "--attr-source" || t == "--shallow-file" {
		return "", 1
	}
	return "", 0
}

func checkInlineGitSubcommand(interpreter string, toks []string, k int) string {
	t := toks[k]
	if t == "push" || isBlockedGitDeliverySubcommand(t) || t == "difftool" || t == "mergetool" {
		return fmt.Sprintf("Delivery-Muster \"git %s\" in %s-Code ist im Modus enforce blockiert", t, interpreter)
	}
	switch t {
	case "grep":
		for m := k + 1; m < len(toks) && m <= k+8; m++ {
			gt := toks[m]
			if isGitLongOptAbbrev(gt, "--open-files-in-pager") || (strings.HasPrefix(gt, "-") && !strings.HasPrefix(gt, "--") && strings.ContainsRune(gt[1:], 'O')) {
				return fmt.Sprintf("Delivery-Muster \"git grep %s\" in %s-Code ist im Modus enforce blockiert", gt, interpreter)
			}
		}
	case "ls-remote", "clone", "fetch", "pull", "archive":
		for m := k + 1; m < len(toks) && m <= k+8; m++ {
			gt := toks[m]
			if isGitLongOptAbbrev(gt, "--upload-pack") || isGitLongOptAbbrev(gt, "--exec") ||
				((t == "ls-remote" || t == "clone") && strings.HasPrefix(gt, "-") && !strings.HasPrefix(gt, "--") && strings.ContainsRune(gt[1:], 'u')) {
				return fmt.Sprintf("Delivery-Muster \"git %s %s\" in %s-Code ist im Modus enforce blockiert", t, gt, interpreter)
			}
		}
	case "config":
		for m := k + 1; m < len(toks) && m <= k+4; m++ {
			if isForbiddenGitConfigKey(strings.ToLower(toks[m])) {
				return fmt.Sprintf("Config-Muster \"git config %s\" in %s-Code ist im Modus enforce blockiert", toks[m], interpreter)
			}
		}
	}
	return ""
}

func checkInlineGhTokens(interpreter string, toks []string, idx int) string {
	k := idx + 1
	for k < len(toks) && k <= idx+6 && strings.HasPrefix(toks[k], "-") {
		if toks[k] == "-R" || toks[k] == "--repo" || toks[k] == "--hostname" {
			k += 2
			continue
		}
		k++
	}
	if k >= len(toks) {
		return ""
	}
	grp := toks[k]
	if grp == "api" {
		return fmt.Sprintf("Delivery-Muster \"gh api\" in %s-Code ist im Modus enforce blockiert", interpreter)
	}
	if k+1 >= len(toks) {
		return ""
	}
	act := toks[k+1]
	if (grp == "pr" && (act == "create" || act == "new" || act == "merge" || act == "ready")) ||
		(grp == "release" && (act == "create" || act == "new" || act == "upload" || act == "edit")) ||
		(grp == "repo" && (act == "sync" || act == "create" || act == "new")) ||
		(grp == "workflow" && act == "run") ||
		(grp == "alias" && (act == "set" || act == "import")) {
		return fmt.Sprintf("Delivery-Muster \"gh %s %s\" in %s-Code ist im Modus enforce blockiert", grp, act, interpreter)
	}
	return ""
}
