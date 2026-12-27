package review

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

func unwrapCommandPrefix(words []shellWord) (assigns []envAssign, rest []shellWord, dirChanges []dirChange, queryOnly bool, sawExec bool, blockErr string) {
	u := &prefixUnwrapper{words: words}
	return u.run()
}

type prefixUnwrapper struct {
	words      []shellWord
	i          int
	assigns    []envAssign
	dirChanges []dirChange
	queryOnly  bool
	sawExec    bool
	blockErr   string
}

func (u *prefixUnwrapper) run() ([]envAssign, []shellWord, []dirChange, bool, bool, string) {
	for u.i < len(u.words) {
		w := u.words[u.i]
		if w.isEnvAssign {
			u.assigns = append(u.assigns, envAssignFromWord(w))
			u.i++
			continue
		}
		if w.isDynamic() {
			break
		}
		if !u.unwrapOne(filepath.Base(w.value)) {
			break
		}
		if u.blockErr != "" || u.queryOnly {
			return u.assigns, nil, u.dirChanges, u.queryOnly, u.sawExec, u.blockErr
		}
	}
	return u.assigns, u.words[u.i:], u.dirChanges, false, u.sawExec, ""
}

func (u *prefixUnwrapper) unwrapOne(base string) bool {
	switch base {
	case "env":
		u.unwrapEnv()
	case "command":
		u.unwrapCommand()
	case "exec":
		u.unwrapExec()
	case "nohup", "builtin", "eatmydata":
		u.i++
		if u.i < len(u.words) && !u.words[u.i].isDynamic() && u.words[u.i].value == "--" {
			u.i++
		}
	case "time":
		u.unwrapTime()
	case "timeout":
		return u.unwrapTimeout()
	case "nice":
		u.unwrapNice()
	case "ionice":
		u.unwrapIonice()
	case "stdbuf":
		u.unwrapStdbuf()
	case "sudo":
		u.unwrapSudo()
	case "doas":
		u.unwrapDoas()
	case "chronic":
		u.unwrapAllowlistFlags("chronic", "-e", "-v", "-ev", "-ve")
	case "unbuffer":
		u.unwrapAllowlistFlags("unbuffer", "-p")
	case "setsid":
		u.unwrapAllowlistFlags("setsid", "-c", "--ctty", "-f", "--fork", "-w", "--wait")
	default:
		return false
	}
	return true
}

func (u *prefixUnwrapper) nextFlag(cmd string) (string, bool) {
	if u.i >= len(u.words) {
		return "", false
	}
	cur := u.words[u.i]
	if cur.isDynamic() {
		u.blockErr = fmt.Sprintf("dynamisches Argument bei %s ist im Modus enforce blockiert", cmd)
		return "", false
	}
	val := cur.value
	if val == "--" {
		u.i++
		return "", false
	}
	if !strings.HasPrefix(val, "-") || val == "-" {
		return "", false
	}
	return val, true
}

func (u *prefixUnwrapper) skipOptionValue(cmd, opt string) bool {
	if u.i+1 >= len(u.words) {
		u.blockErr = fmt.Sprintf("%s-Option %q ohne Wert", cmd, opt)
		return false
	}
	if u.words[u.i+1].isDynamic() {
		u.blockErr = fmt.Sprintf("dynamisches Argument bei %s ist im Modus enforce blockiert", cmd)
		return false
	}
	u.i += 2
	return true
}

func (u *prefixUnwrapper) unwrapAllowlistFlags(cmd string, allowed ...string) {
	u.i++
	for {
		val, ok := u.nextFlag(cmd)
		if !ok {
			return
		}
		if slices.Contains(allowed, val) {
			u.i++
			continue
		}
		u.blockErr = fmt.Sprintf("unbekannte %s-Option %q ist im Modus enforce blockiert", cmd, val)
		return
	}
}

func (u *prefixUnwrapper) unwrapEnv() {
	u.i++
	for u.i < len(u.words) {
		cur := u.words[u.i]
		if cur.isEnvAssign {
			u.assigns = append(u.assigns, envAssignFromWord(cur))
			u.i++
			continue
		}
		val, ok := u.nextFlag("env")
		if !ok {
			return
		}
		if !u.handleEnvFlag(val) {
			return
		}
	}
}

func (u *prefixUnwrapper) handleEnvFlag(val string) bool {
	switch {
	case val == "--ignore-environment":
		u.assigns = append(u.assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
		u.i++
	case val == "--null" || val == "--debug":
		u.i++
	case val == "--unset" || val == "--chdir" || val == "--split-string":
		if u.i+1 >= len(u.words) {
			u.blockErr = fmt.Sprintf("env-Option %q ohne Wert", val)
			return false
		}
		if !u.handleEnvLongValueFlag(val, u.words[u.i+1]) {
			return false
		}
		u.i += 2
	case strings.HasPrefix(val, "--unset="):
		if name := strings.TrimSpace(strings.TrimPrefix(val, "--unset=")); name != "" {
			u.assigns = append(u.assigns, envAssign{name: name})
		}
		u.i++
	case strings.HasPrefix(val, "--chdir="):
		dir := strings.TrimPrefix(val, "--chdir=")
		if errMsg := validateLiteralDirString(dir, "env --chdir"); errMsg != "" {
			u.blockErr = errMsg
			return false
		}
		u.dirChanges = append(u.dirChanges, dirChange{Path: dir, Physical: true})
		u.i++
	case strings.HasPrefix(val, "--split-string="):
		if !u.checkEnvSplitScript(strings.TrimPrefix(val, "--split-string=")) {
			return false
		}
		u.i++
	case !strings.HasPrefix(val, "--") && len(val) > 1:
		if !u.handleEnvShortFlags(val) {
			return false
		}
		u.i++
	default:
		u.i++
	}
	return true
}

func (u *prefixUnwrapper) handleEnvLongValueFlag(val string, next shellWord) bool {
	switch val {
	case "--unset":
		if next.isDynamic() {
			u.blockErr = "dynamisches env --unset ist im Modus enforce blockiert"
			return false
		}
		if name := strings.TrimSpace(next.value); name != "" {
			u.assigns = append(u.assigns, envAssign{name: name})
		}
	case "--chdir":
		if errMsg := validateLiteralDirWord(next, "env --chdir"); errMsg != "" {
			u.blockErr = errMsg
			return false
		}
		u.dirChanges = append(u.dirChanges, dirChange{Path: next.value, Physical: true})
	case "--split-string":
		if next.isDynamic() {
			u.blockErr = "dynamisches env --split-string ist im Modus enforce blockiert"
			return false
		}
		return u.checkEnvSplitScript(next.value)
	}
	return true
}

func (u *prefixUnwrapper) handleEnvShortFlags(val string) bool {
	flags := val[1:]
	for j := range len(flags) {
		switch flags[j] {
		case 'i':
			u.assigns = append(u.assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
		case 'u':
			return u.handleEnvShortUnset(val, flags[j+1:])
		case 'C':
			return u.handleEnvShortChdir(val, flags[j+1:])
		case 'S':
			return u.handleEnvShortSplit(val, flags[j+1:])
		}
	}
	return true
}

func (u *prefixUnwrapper) handleEnvShortUnset(val, rest string) bool {
	if rest != "" {
		if name := strings.TrimSpace(rest); name != "" {
			u.assigns = append(u.assigns, envAssign{name: name})
		}
		return true
	}
	if u.i+1 >= len(u.words) {
		u.blockErr = fmt.Sprintf("env-Option %q ohne Wert", val)
		return false
	}
	next := u.words[u.i+1]
	if next.isDynamic() {
		u.blockErr = "dynamisches env -u ist im Modus enforce blockiert"
		return false
	}
	if name := strings.TrimSpace(next.value); name != "" {
		u.assigns = append(u.assigns, envAssign{name: name})
	}
	u.i++
	return true
}

func (u *prefixUnwrapper) handleEnvShortChdir(val, rest string) bool {
	if rest != "" {
		if errMsg := validateLiteralDirString(rest, "env -C"); errMsg != "" {
			u.blockErr = errMsg
			return false
		}
		u.dirChanges = append(u.dirChanges, dirChange{Path: rest, Physical: true})
		return true
	}
	if u.i+1 >= len(u.words) {
		u.blockErr = fmt.Sprintf("env-Option %q ohne Wert", val)
		return false
	}
	next := u.words[u.i+1]
	if errMsg := validateLiteralDirWord(next, "env -C"); errMsg != "" {
		u.blockErr = errMsg
		return false
	}
	u.dirChanges = append(u.dirChanges, dirChange{Path: next.value, Physical: true})
	u.i++
	return true
}

func (u *prefixUnwrapper) handleEnvShortSplit(val, rest string) bool {
	script := rest
	if script == "" {
		if u.i+1 >= len(u.words) {
			u.blockErr = fmt.Sprintf("env-Option %q ohne Wert", val)
			return false
		}
		next := u.words[u.i+1]
		if next.isDynamic() {
			u.blockErr = "dynamisches env -S ist im Modus enforce blockiert"
			return false
		}
		script = next.value
		u.i++
	}
	return u.checkEnvSplitScript(script)
}

func (u *prefixUnwrapper) checkEnvSplitScript(script string) bool {
	if subIntent, reason := analyzeShellScript(script, true); reason != "" {
		u.blockErr = reason
		return false
	} else if subIntent != nil {
		u.blockErr = fmt.Sprintf("Delivery-Konstrukt über env -S (%s) ist im Modus enforce blockiert", subIntent.CommandLabel)
		return false
	}
	return true
}

func (u *prefixUnwrapper) unwrapCommand() {
	u.i++
	for {
		val, ok := u.nextFlag("command")
		if !ok {
			return
		}
		if (val == "-v" || val == "-V") && !u.sawExec {
			u.queryOnly = true
			return
		}
		u.i++
	}
}

func (u *prefixUnwrapper) unwrapExec() {
	u.sawExec = true
	u.i++
	for {
		val, ok := u.nextFlag("exec")
		if !ok {
			return
		}
		switch val {
		case "-c":
			u.assigns = append(u.assigns, envAssign{name: "HOME"}, envAssign{name: "XDG_CONFIG_HOME"})
			u.i++
		case "-l":
			u.i++
		case "-a":
			if u.i+1 >= len(u.words) {
				u.blockErr = "exec-Option \"-a\" ohne Wert"
				return
			}
			if u.words[u.i+1].isDynamic() {
				u.blockErr = "dynamisches Argument bei exec -a ist im Modus enforce blockiert"
				return
			}
			u.i += 2
		default:
			u.blockErr = fmt.Sprintf("unbekannte exec-Option %q ist im Modus enforce blockiert", val)
			return
		}
	}
}

func (u *prefixUnwrapper) unwrapTime() {
	u.i++
	for {
		val, ok := u.nextFlag("time")
		if !ok {
			return
		}
		switch {
		case val == "-p" || val == "--portability" || val == "-v" || val == "--verbose" ||
			val == "-a" || val == "--append" || val == "-q" || val == "--quiet":
			u.i++
		case val == "-f" || val == "--format" || val == "-o" || val == "--output":
			if !u.skipOptionValue("time", val) {
				return
			}
		case strings.HasPrefix(val, "--format=") || strings.HasPrefix(val, "--output=") ||
			(len(val) > 2 && (val[1] == 'f' || val[1] == 'o')):
			u.i++
		default:
			u.blockErr = fmt.Sprintf("unbekannte time-Option %q ist im Modus enforce blockiert", val)
			return
		}
	}
}

func (u *prefixUnwrapper) unwrapTimeout() bool {
	u.i++
	for {
		val, ok := u.nextFlag("timeout")
		if !ok {
			break
		}
		switch {
		case val == "--help" || val == "--version":
			u.queryOnly = true
			return true
		case val == "-v" || val == "--verbose" || val == "--preserve-status" || val == "--foreground":
			u.i++
		case val == "-k" || val == "--kill-after" || val == "-s" || val == "--signal":
			if !u.skipOptionValue("timeout", val) {
				return true
			}
		case strings.HasPrefix(val, "--kill-after=") || strings.HasPrefix(val, "--signal=") ||
			(len(val) > 2 && (val[1] == 'k' || val[1] == 's')):
			u.i++
		default:
			u.blockErr = fmt.Sprintf("unbekannte timeout-Option %q ist im Modus enforce blockiert", val)
			return true
		}
	}
	if u.blockErr != "" {
		return true
	}
	if u.i >= len(u.words) {
		return false
	}
	if u.words[u.i].isDynamic() {
		u.blockErr = "dynamische Dauer bei timeout ist im Modus enforce blockiert"
		return true
	}
	u.i++
	return true
}

func (u *prefixUnwrapper) unwrapNice() {
	u.i++
	for {
		val, ok := u.nextFlag("nice")
		if !ok {
			return
		}
		switch {
		case val == "--help" || val == "--version":
			u.queryOnly = true
			return
		case val == "-n" || val == "--adjustment":
			if !u.skipOptionValue("nice", val) {
				return
			}
		case strings.HasPrefix(val, "--adjustment=") || (strings.HasPrefix(val, "-n") && len(val) > 2) || isLegacyNiceAdjustment(val):
			u.i++
		default:
			u.blockErr = fmt.Sprintf("unbekannte nice-Option %q ist im Modus enforce blockiert", val)
			return
		}
	}
}

func (u *prefixUnwrapper) unwrapIonice() {
	u.i++
	for {
		val, ok := u.nextFlag("ionice")
		if !ok {
			return
		}
		switch {
		case val == "-h" || val == "--help" || val == "-V" || val == "--version":
			u.queryOnly = true
			return
		case val == "-t" || val == "--ignore":
			u.i++
		case val == "-c" || val == "--class" || val == "-n" || val == "--classdata" ||
			val == "-p" || val == "--pid" || val == "-P" || val == "--pgid" || val == "-u" || val == "--uid":
			if !u.skipOptionValue("ionice", val) {
				return
			}
		case strings.HasPrefix(val, "--class=") || strings.HasPrefix(val, "--classdata=") ||
			strings.HasPrefix(val, "--pid=") || strings.HasPrefix(val, "--pgid=") || strings.HasPrefix(val, "--uid=") ||
			(len(val) > 2 && (val[1] == 'c' || val[1] == 'n' || val[1] == 'p' || val[1] == 'P' || val[1] == 'u')):
			u.i++
		default:
			u.blockErr = fmt.Sprintf("unbekannte ionice-Option %q ist im Modus enforce blockiert", val)
			return
		}
	}
}

func (u *prefixUnwrapper) unwrapStdbuf() {
	u.i++
	for {
		val, ok := u.nextFlag("stdbuf")
		if !ok {
			return
		}
		switch {
		case val == "--help" || val == "--version":
			u.queryOnly = true
			return
		case val == "-i" || val == "--input" || val == "-o" || val == "--output" || val == "-e" || val == "--error":
			if !u.skipOptionValue("stdbuf", val) {
				return
			}
		case strings.HasPrefix(val, "--input=") || strings.HasPrefix(val, "--output=") || strings.HasPrefix(val, "--error=") ||
			(len(val) > 2 && (val[1] == 'i' || val[1] == 'o' || val[1] == 'e')):
			u.i++
		default:
			u.blockErr = fmt.Sprintf("unbekannte stdbuf-Option %q ist im Modus enforce blockiert", val)
			return
		}
	}
}

func (u *prefixUnwrapper) unwrapSudo() {
	u.i++
	for u.i < len(u.words) {
		cur := u.words[u.i]
		if cur.isEnvAssign {
			u.assigns = append(u.assigns, envAssignFromWord(cur))
			u.i++
			continue
		}
		val, ok := u.nextFlag("sudo")
		if !ok {
			return
		}
		if !u.handleSudoFlag(val) {
			return
		}
	}
}

func (u *prefixUnwrapper) handleSudoFlag(val string) bool {
	switch {
	case isSudoNoArgFlag(val):
		u.i++
	case val == "-s" || val == "--shell" || val == "-i" || val == "--login":
		u.blockErr = fmt.Sprintf("sudo %s (Shell-Aufruf) ist im Modus enforce blockiert", val)
		return false
	case val == "-R" || val == "--chroot" || strings.HasPrefix(val, "--chroot=") || (strings.HasPrefix(val, "-R") && len(val) > 2):
		u.blockErr = "sudo --chroot ist im Modus enforce blockiert"
		return false
	case val == "-D" || val == "--chdir":
		if u.i+1 >= len(u.words) {
			u.blockErr = fmt.Sprintf("sudo-Option %q ohne Wert", val)
			return false
		}
		if errMsg := validateLiteralDirWord(u.words[u.i+1], "sudo -D"); errMsg != "" {
			u.blockErr = errMsg
			return false
		}
		u.dirChanges = append(u.dirChanges, dirChange{Path: u.words[u.i+1].value, Physical: true})
		u.i += 2
	case strings.HasPrefix(val, "--chdir="):
		dir := strings.TrimPrefix(val, "--chdir=")
		if errMsg := validateLiteralDirString(dir, "sudo --chdir"); errMsg != "" {
			u.blockErr = errMsg
			return false
		}
		u.dirChanges = append(u.dirChanges, dirChange{Path: dir, Physical: true})
		u.i++
	case strings.HasPrefix(val, "-D") && len(val) > 2:
		dir := val[2:]
		if errMsg := validateLiteralDirString(dir, "sudo -D"); errMsg != "" {
			u.blockErr = errMsg
			return false
		}
		u.dirChanges = append(u.dirChanges, dirChange{Path: dir, Physical: true})
		u.i++
	case val == "-h":
		if u.i+1 < len(u.words) && !strings.HasPrefix(u.words[u.i+1].value, "-") {
			if u.words[u.i+1].isDynamic() {
				u.blockErr = "dynamisches Argument bei sudo -h ist im Modus enforce blockiert"
				return false
			}
			u.i += 2
		} else {
			u.i++
		}
	case isSudoValueFlag(val):
		return u.skipOptionValue("sudo", val)
	case isSudoInlineValueFlag(val):
		u.i++
	default:
		u.blockErr = fmt.Sprintf("unbekannte sudo-Option %q ist im Modus enforce blockiert", val)
		return false
	}
	return true
}

func isSudoNoArgFlag(val string) bool {
	switch val {
	case "--help", "-V", "--version", "-l", "--list",
		"-v", "--validate", "-k", "--reset-timestamp", "-K", "--remove-timestamp",
		"-A", "--askpass", "-b", "--background",
		"-E", "--preserve-env", "-H", "--set-home",
		"-n", "--non-interactive", "-P", "--preserve-groups",
		"-S", "--stdin":
		return true
	}
	return strings.HasPrefix(val, "--preserve-env=")
}

func isSudoValueFlag(val string) bool {
	switch val {
	case "-u", "--user", "-g", "--group", "--host", "-p", "--prompt",
		"-r", "--role", "-t", "--type", "-C", "--close-from",
		"-T", "--command-timeout", "-U", "--other-user":
		return true
	}
	return false
}

func isSudoInlineValueFlag(val string) bool {
	for _, pref := range []string{
		"--user=", "--group=", "--host=", "--prompt=",
		"--role=", "--type=", "--close-from=", "--command-timeout=", "--other-user=",
	} {
		if strings.HasPrefix(val, pref) {
			return true
		}
	}
	return len(val) > 2 && strings.ContainsRune("ugprtCTU", rune(val[1]))
}

func (u *prefixUnwrapper) unwrapDoas() {
	u.i++
	for {
		val, ok := u.nextFlag("doas")
		if !ok {
			return
		}
		switch {
		case val == "-s":
			u.blockErr = "doas -s (Shell-Aufruf) ist im Modus enforce blockiert"
			return
		case val == "-L" || val == "-n":
			u.i++
		case val == "-C" || val == "-u" || val == "-a":
			if !u.skipOptionValue("doas", val) {
				return
			}
		case len(val) > 2 && (val[1] == 'C' || val[1] == 'u' || val[1] == 'a'):
			u.i++
		default:
			u.blockErr = fmt.Sprintf("unbekannte doas-Option %q ist im Modus enforce blockiert", val)
			return
		}
	}
}
