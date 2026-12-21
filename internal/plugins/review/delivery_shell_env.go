package review

import (
	"fmt"
	"strings"
)

func extractShellVarName(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '['); idx > 0 && strings.HasSuffix(s, "]") {
		s = s[:idx]
	}
	return s
}

// protectedShellEnvVars ist die zentrale Menge geschützter Shell- und Umgebungsvariablen
// im Modus enforce: Config-/Pfad-Overrides, Laufzeit-/Suchpfade, sämtliche von der
// interaktiven PTY-Shell ausgewerteten Prompt-/Mail-Variablen (PROMPT_COMMAND, PS0–PS4,
// MAIL, MAILPATH, MAILCHECK) sowie eingebaute Integer-/Statusvariablen.
var protectedShellEnvVars = map[string]bool{
	"HOME":                true,
	"XDG_CONFIG_HOME":     true,
	"GH_REPO":             true,
	"GH_CONFIG_DIR":       true,
	"GH_HOST":             true,
	"PATH":                true,
	"CDPATH":              true,
	"IFS":                 true,
	"BASH_ENV":            true,
	"ENV":                 true,
	"SHELLOPTS":           true,
	"BASHOPTS":            true,
	"BASH_LOADABLES_PATH": true,
	"PROMPT_COMMAND":      true,
	"PS0":                 true,
	"PS1":                 true,
	"PS2":                 true,
	"PS3":                 true,
	"PS4":                 true,
	"MAIL":                true,
	"MAILPATH":            true,
	"MAILCHECK":           true,
	"RANDOM":              true,
	"SRANDOM":             true,
	"SECONDS":             true,
	"LINENO":              true,
	"HISTCMD":             true,
	"BASHPID":             true,
	"BASH_SUBSHELL":       true,
	"EPOCHSECONDS":        true,
	"EPOCHREALTIME":       true,
	"UID":                 true,
	"EUID":                true,
	"PPID":                true,
	"PAGER":               true,
	"EDITOR":              true,
	"VISUAL":              true,
	"SSH_ASKPASS":         true,
}

func isProtectedShellEnvVar(name string) bool {
	if name == "" {
		return false
	}
	if strings.HasPrefix(name, "GIT_") ||
		strings.HasPrefix(name, "LD_") ||
		strings.HasPrefix(name, "DYLD_") ||
		strings.HasPrefix(name, "S0LITE_") ||
		strings.HasPrefix(name, "BASH_FUNC_") {
		return true
	}
	return protectedShellEnvVars[name]
}

func checkShellVarSubscript(raw, label string) string {
	s := strings.TrimSpace(raw)
	idx := strings.IndexByte(s, '[')
	if idx < 0 {
		return ""
	}
	sub, endIdx, ok := scanBalancedBracketSubscript(s, idx)
	if !ok || endIdx != len(s) {
		return fmt.Sprintf("ungeschlossenes oder ungültiges Array-Subskript bei %s ist im Modus enforce blockiert", label)
	}
	trimmed := strings.TrimSpace(sub)
	if trimmed == "@" || trimmed == "*" {
		return ""
	}
	return checkArithExpr(sub, label)
}

func scanBalancedBracketSubscript(s string, start int) (string, int, bool) {
	n := len(s)
	if start < 0 || start >= n || s[start] != '[' {
		return "", 0, false
	}
	depth := 1
	i := start + 1
	for i < n {
		switch s[i] {
		case '\\':
			if i+1 < n {
				i += 2
			} else {
				i++
			}
		case '\'':
			i++
			end := strings.IndexByte(s[i:], '\'')
			if end < 0 {
				return "", 0, false
			}
			i += end + 1
		case '"':
			i++
			closed := false
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", 0, false
			}
		case '[':
			depth++
			i++
		case ']':
			depth--
			if depth == 0 {
				subStart := start + 1
				return s[subStart:i], i + 1, true
			}
			i++
		default:
			i++
		}
	}
	return "", 0, false
}

func splitShellAssignText(raw string) (name string, subscript string, hasSubscript bool, rhs string, hasEq bool, errMsg string) {
	s := strings.TrimSpace(raw)
	n := len(s)
	if n == 0 {
		return "", "", false, "", false, ""
	}
	i := 0
	if isShellVarStart(s[0]) {
		i = 1
		for i < n && isShellVarCont(s[i]) {
			i++
		}
		name = s[:i]
	} else {
		left, right, eq := strings.Cut(s, "=")
		left = strings.TrimSuffix(strings.TrimSpace(left), "+")
		return extractShellVarName(left), "", false, right, eq, ""
	}
	if i < n && s[i] == '[' {
		sub, nextIdx, ok := scanBalancedBracketSubscript(s, i)
		if !ok {
			return name, "", false, "", false, "ungeschlossenes Array-Subskript"
		}
		subscript = sub
		hasSubscript = true
		i = nextIdx
	}
	if i < n && s[i] == '+' && i+1 < n && s[i+1] == '=' {
		i++
	}
	if i < n && s[i] == '=' {
		hasEq = true
		rhsStart := i + 1
		rhs = s[rhsStart:]
		return name, subscript, hasSubscript, rhs, hasEq, ""
	}
	return name, subscript, hasSubscript, "", false, ""
}

func checkUnsafeValueString(val, label string) string {
	if strings.Contains(val, "$(") {
		return fmt.Sprintf("Kommando-Substitution \"$(\" im Wert bei %s ist im Modus enforce blockiert", label)
	}
	if strings.ContainsRune(val, '`') {
		return fmt.Sprintf("Backtick-Substitution im Wert bei %s ist im Modus enforce blockiert", label)
	}
	if strings.ContainsRune(val, '[') {
		return fmt.Sprintf("Subskript-Zeichen \"[\" im Wert bei %s ist im Modus enforce blockiert", label)
	}
	return ""
}

func checkAssignSubscriptAndRHS(a envAssign, label string) string {
	if a.hasSubscript {
		if a.subscriptDynamic {
			return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s ist im Modus enforce blockiert", label)
		}
		if reason := checkArithExpr(a.subscript, label); reason != "" {
			return reason
		}
	}
	if a.hasANSI {
		return "ANSI-C-Zeichenkette in Zuweisung ist im Modus enforce blockiert"
	}
	if a.rhs != "" {
		if reason := checkArithMutationStatic(a.rhs, "Zuweisung"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkBareEnvAssignments(assigns []envAssign) string {
	for _, a := range assigns {
		if isProtectedShellEnvVar(a.name) {
			return fmt.Sprintf("Setzen der geschützten Shell-Variable %s ist im Modus enforce blockiert", a.name)
		}
		if reason := checkAssignSubscriptAndRHS(a, "Array-Subskript"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkAliasInvocation(args []shellWord) string {
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer alias-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "-p" || a.value == "--" {
			continue
		}
		if strings.Contains(a.value, "=") {
			return "Setzen von Shell-Aliasen (alias) ist im Modus enforce blockiert"
		}
	}
	return ""
}

func checkEnableInvocation(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer enable-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "-p" || a.value == "-a" || a.value == "-s" {
			continue
		}
		return "Ändern von Shell-Builtins (enable) ist im Modus enforce blockiert"
	}
	return ""
}

func checkHashInvocation(args []shellWord) string {
	for _, w := range args {
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() {
			return "dynamischer hash-Aufruf ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			continue
		}
		if val == "-p" || (!strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'p')) {
			return "Umleiten von Befehlspfaden über hash -p ist im Modus enforce blockiert"
		}
	}
	return ""
}

func checkTrapInvocation(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	for _, a := range args {
		if a.isDynamic() {
			return "dynamischer trap-Aufruf ist im Modus enforce blockiert"
		}
		if a.value == "-p" || a.value == "-l" {
			continue
		}
		return "Setzen von Shell-Traps (trap) ist im Modus enforce blockiert"
	}
	return ""
}

func checkExportInvocation(args []shellWord) string {
	afterEnd := false
	for _, a := range args {
		if !afterEnd && !a.isDynamic() && a.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !a.isDynamic() && strings.HasPrefix(a.value, "-") && a.value != "-" {
			if strings.ContainsRune(a.value[1:], 'f') {
				return "Exportieren von Shell-Funktionen (export -f) ist im Modus enforce blockiert"
			}
			continue
		}
		if a.isEnvAssign {
			if isProtectedShellEnvVar(a.envName) {
				return fmt.Sprintf("Exportieren der geschützten Variable %s ist im Modus enforce blockiert", a.envName)
			}
			if reason := checkAssignSubscriptAndRHS(envAssignFromWord(a), "export Array-Subskript"); reason != "" {
				return reason
			}
			continue
		}
		if a.isDynamic() {
			return "dynamischer export-Aufruf ist im Modus enforce blockiert"
		}
		name, sub, hasSub, rhs, hasEq, subErr := splitShellAssignText(a.value)
		if subErr != "" {
			return fmt.Sprintf("%s bei export ist im Modus enforce blockiert", subErr)
		}
		if isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Exportieren der geschützten Variable %s ist im Modus enforce blockiert", name)
		}
		if hasSub {
			if reason := checkArithExpr(sub, "export Array-Subskript"); reason != "" {
				return reason
			}
		}
		if hasEq && rhs != "" {
			if reason := checkArithMutationStatic(rhs, "export"); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func checkDeclareInvocation(cmdName string, args []shellWord) string {
	afterEnd := false
	hasExport := false
	hasGlobal := false
	hasNameref := false
	hasInteger := false
	hasPrintOnly := false
	for _, a := range args {
		if !afterEnd && !a.isDynamic() && a.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !a.isDynamic() && (strings.HasPrefix(a.value, "-") || strings.HasPrefix(a.value, "+")) && len(a.value) > 1 {
			flags := a.value[1:]
			if strings.HasPrefix(a.value, "-") {
				if strings.ContainsRune(flags, 'x') {
					hasExport = true
				}
				if strings.ContainsRune(flags, 'g') {
					hasGlobal = true
				}
				if strings.ContainsRune(flags, 'n') {
					hasNameref = true
				}
				if strings.ContainsRune(flags, 'i') {
					hasInteger = true
				}
				if strings.ContainsRune(flags, 'p') || strings.ContainsRune(flags, 'f') || strings.ContainsRune(flags, 'F') {
					hasPrintOnly = true
				}
			}
			continue
		}
		if a.isEnvAssign {
			if isProtectedShellEnvVar(a.envName) {
				return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", a.envName, cmdName)
			}
			if a.envHasSubscript {
				if a.envSubscriptDynamic {
					return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s Array-Subskript ist im Modus enforce blockiert", cmdName)
				}
				if reason := checkArithExpr(a.envSubscript, cmdName+" Array-Subskript"); reason != "" {
					return reason
				}
			}
			if hasNameref {
				if a.envValDynamic || isProtectedShellEnvVar(extractShellVarName(a.envRHS)) {
					return fmt.Sprintf("Nameref-Bindung über %s -n ist im Modus enforce blockiert", cmdName)
				}
				if reason := checkShellVarSubscript(a.envRHS, cmdName+" -n"); reason != "" {
					return reason
				}
			}
			if hasInteger {
				if a.envValDynamic {
					return fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s -i ist im Modus enforce blockiert", cmdName)
				}
				if reason := checkArithExpr(a.envRHS, cmdName+" -i"); reason != "" {
					return reason
				}
			} else {
				if a.hasANSI {
					return fmt.Sprintf("ANSI-C-Zeichenkette bei %s ist im Modus enforce blockiert", cmdName)
				}
				if a.envRHS != "" {
					if reason := checkArithMutationStatic(a.envRHS, cmdName); reason != "" {
						return reason
					}
				}
			}
			continue
		}
		if a.isDynamic() {
			if hasExport || hasGlobal || hasNameref || hasInteger || !hasPrintOnly {
				return fmt.Sprintf("dynamischer %s-Aufruf ist im Modus enforce blockiert", cmdName)
			}
			continue
		}
		name, sub, hasSub, rhs, hasEq, subErr := splitShellAssignText(a.value)
		if subErr != "" {
			return fmt.Sprintf("%s bei %s ist im Modus enforce blockiert", subErr, cmdName)
		}
		if isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", name, cmdName)
		}
		if hasSub {
			if reason := checkArithExpr(sub, cmdName+" Array-Subskript"); reason != "" {
				return reason
			}
		}
		if hasNameref && hasEq {
			if isProtectedShellEnvVar(extractShellVarName(rhs)) {
				return fmt.Sprintf("Nameref-Bindung an geschützte Variable %s über %s -n ist im Modus enforce blockiert", extractShellVarName(rhs), cmdName)
			}
			if reason := checkShellVarSubscript(rhs, cmdName+" -n"); reason != "" {
				return reason
			}
		}
		if hasInteger && hasEq {
			if reason := checkArithExpr(rhs, cmdName+" -i"); reason != "" {
				return reason
			}
		} else if hasEq && rhs != "" {
			if reason := checkArithMutationStatic(rhs, cmdName); reason != "" {
				return reason
			}
		}
	}
	if hasNameref && !hasPrintOnly {
		return fmt.Sprintf("Setzen des Nameref-Attributs (-n) über %s ist im Modus enforce blockiert", cmdName)
	}
	if hasInteger && !hasPrintOnly {
		return fmt.Sprintf("Setzen des Integer-Attributs (-i) über %s ist im Modus enforce blockiert", cmdName)
	}
	return ""
}

func checkUnsetInvocation(args []shellWord) string {
	afterEnd := false
	funcOnly := false
	for _, a := range args {
		if !afterEnd && !a.isDynamic() && a.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && !a.isDynamic() && strings.HasPrefix(a.value, "-") && a.value != "-" {
			if strings.ContainsRune(a.value[1:], 'f') && !strings.ContainsRune(a.value[1:], 'v') {
				funcOnly = true
			} else if strings.ContainsRune(a.value[1:], 'v') {
				funcOnly = false
			}
			continue
		}
		if funcOnly {
			continue
		}
		if a.isDynamic() {
			return "dynamischer unset-Aufruf ist im Modus enforce blockiert"
		}
		if name := extractShellVarName(a.value); isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Aufheben der geschützten Variable %s über unset ist im Modus enforce blockiert", name)
		}
		if reason := checkShellVarSubscript(a.value, "unset"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkReadInvocation(args []shellWord, st shellStmt) string {
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return "dynamischer read-Aufruf ist im Modus enforce blockiert"
		}
		val := w.value
		if val == "--" {
			i++
			break
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		flags := val[1:]
		j := 0
		for j < len(flags) {
			ch := flags[j]
			switch ch {
			case 'e', 'r', 's':
				j++
			case 'a':
				var targetWord shellWord
				if j+1 < len(flags) {
					targetWord = shellWord{value: flags[j+1:]}
				} else {
					if i+1 >= len(args) {
						return "read -a ohne Zielvariable ist im Modus enforce blockiert"
					}
					i++
					targetWord = args[i]
				}
				if targetWord.isDynamic() {
					return "dynamische Zielvariable bei read -a ist im Modus enforce blockiert"
				}
				if name := extractShellVarName(targetWord.value); isProtectedShellEnvVar(name) {
					return fmt.Sprintf("Änderung der geschützten Variable %s über read -a ist im Modus enforce blockiert", name)
				}
				if reason := checkShellVarSubscript(targetWord.value, "read -a"); reason != "" {
					return reason
				}
				j = len(flags)
			case 'u':
				return "read -u (Eingabe aus Dateideskriptor) ist im Modus enforce blockiert"
			case 'd', 'i', 'n', 'N', 'p', 't':
				if j+1 < len(flags) {
					if ch == 'i' {
						if reason := checkUnsafeValueString(flags[j+1:], "read -i"); reason != "" {
							return reason
						}
					}
					j = len(flags)
				} else {
					if i+1 >= len(args) {
						return fmt.Sprintf("read-Option -%c ohne Wert ist im Modus enforce blockiert", ch)
					}
					i++
					if ch == 'i' {
						if args[i].hasANSI {
							return "ANSI-C-Zeichenkette bei read -i ist im Modus enforce blockiert"
						}
						if reason := checkUnsafeValueString(args[i].value, "read -i"); reason != "" {
							return reason
						}
					}
					j = len(flags)
				}
			default:
				return fmt.Sprintf("unbekannte read-Option %q ist im Modus enforce blockiert", val)
			}
		}
		i++
	}
	for _, w := range args[i:] {
		if w.isDynamic() {
			return "dynamische Zielvariable bei read ist im Modus enforce blockiert"
		}
		if name := extractShellVarName(w.value); isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über read ist im Modus enforce blockiert", name)
		}
		if reason := checkShellVarSubscript(w.value, "read"); reason != "" {
			return reason
		}
	}
	if st.hasFileInputRedir {
		return "Datei- oder FD-Eingabeumleitung bei read ist im Modus enforce blockiert"
	}
	for _, hs := range st.hereStrings {
		if hs.hasANSI {
			return "ANSI-C-Zeichenkette bei read ist im Modus enforce blockiert"
		}
		if reason := checkUnsafeValueString(hs.value, "read"); reason != "" {
			return reason
		}
	}
	for _, body := range st.heredocBodies {
		if reason := checkUnsafeValueString(body, "read"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkPrintfInvocation(args []shellWord) string {
	hasAssignTarget := false
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			i++
			break
		}
		if val == "-v" {
			if w.isDynamic() {
				return "dynamische Zielvariable bei printf -v ist im Modus enforce blockiert"
			}
			if i+1 >= len(args) {
				return "printf -v ohne Zielvariable ist im Modus enforce blockiert"
			}
			target := args[i+1]
			if target.isDynamic() {
				return "dynamische Zielvariable bei printf -v ist im Modus enforce blockiert"
			}
			if name := extractShellVarName(target.value); isProtectedShellEnvVar(name) {
				return fmt.Sprintf("Änderung der geschützten Variable %s über printf -v ist im Modus enforce blockiert", name)
			}
			if reason := checkShellVarSubscript(target.value, "printf -v"); reason != "" {
				return reason
			}
			hasAssignTarget = true
			i += 2
			continue
		}
		if strings.HasPrefix(val, "-v") && len(val) > 2 {
			if w.isDynamic() {
				return "dynamische Zielvariable bei printf -v ist im Modus enforce blockiert"
			}
			if name := extractShellVarName(val[2:]); isProtectedShellEnvVar(name) {
				return fmt.Sprintf("Änderung der geschützten Variable %s über printf -v ist im Modus enforce blockiert", name)
			}
			if reason := checkShellVarSubscript(val[2:], "printf -v"); reason != "" {
				return reason
			}
			hasAssignTarget = true
			i++
			continue
		}
		if w.isDynamic() {
			return "dynamischer printf-Aufruf ist im Modus enforce blockiert"
		}
		break
	}
	if hasAssignTarget {
		for _, arg := range args[i:] {
			if arg.hasANSI {
				return "ANSI-C-Zeichenkette bei printf -v ist im Modus enforce blockiert"
			}
			if reason := checkUnsafeValueString(arg.value, "printf -v"); reason != "" {
				return reason
			}
			if decoded, hasEsc := decodePrintfEscapes(arg.value, false); hasEsc {
				if reason := checkUnsafeValueString(decoded, "printf -v"); reason != "" {
					return reason
				}
			}
			if decoded, hasEsc := decodePrintfEscapes(arg.value, true); hasEsc {
				if reason := checkUnsafeValueString(decoded, "printf -v"); reason != "" {
					return reason
				}
			}
		}
	}
	return ""
}

func decodePrintfEscapes(s string, skipLeadingZero bool) (string, bool) {
	if !strings.ContainsRune(s, '\\') {
		return s, false
	}
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] != '\\' || i+1 >= n {
			b.WriteByte(s[i])
			continue
		}
		next := s[i+1]
		switch {
		case next == '\\':
			b.WriteByte('\\')
			changed = true
			i++
		case next == 'x':
			val := 0
			digits := 0
			j := i + 2
			for j < n && digits < 2 {
				d, ok := parseHexDigit(s[j])
				if !ok {
					break
				}
				val = val*16 + d
				digits++
				j++
			}
			if digits > 0 {
				b.WriteByte(byte(val))
				changed = true
				i = j - 1
			} else {
				b.WriteByte('\\')
			}
		case next == 'u' || next == 'U':
			maxDigits := 4
			if next == 'U' {
				maxDigits = 8
			}
			var val rune
			digits := 0
			j := i + 2
			for j < n && digits < maxDigits {
				d, ok := parseHexDigit(s[j])
				if !ok {
					break
				}
				val = val*16 + rune(d)
				digits++
				j++
			}
			if digits > 0 {
				b.WriteRune(val)
				changed = true
				i = j - 1
			} else {
				b.WriteByte('\\')
			}
		case next >= '0' && next <= '7':
			val := 0
			digits := 0
			j := i + 1
			if skipLeadingZero && next == '0' && j+1 < n && s[j+1] >= '0' && s[j+1] <= '7' {
				j++
			}
			for j < n && digits < 3 && s[j] >= '0' && s[j] <= '7' {
				val = val*8 + int(s[j]-'0')
				digits++
				j++
			}
			b.WriteByte(byte(val))
			changed = true
			i = j - 1
		default:
			b.WriteByte('\\')
		}
	}
	return b.String(), changed
}

func parseHexDigit(c byte) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	default:
		return 0, false
	}
}
