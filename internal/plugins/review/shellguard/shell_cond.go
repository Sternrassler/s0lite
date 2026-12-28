package shellguard

import (
	"fmt"
	"strings"
)

func checkMapfileInvocation(cmdName string, args []shellWord, st shellStmt) string {
	i := 0
	for i < len(args) {
		w := args[i]
		if w.isDynamic() {
			return fmt.Sprintf("dynamischer %s-Aufruf ist im Modus enforce blockiert", cmdName)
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
			case 't':
				j++
			case 'C':
				var cbWord shellWord
				if j+1 < len(flags) {
					cbWord = shellWord{value: flags[j+1:]}
				} else {
					if i+1 >= len(args) {
						return cmdName + "-Option -C ohne Callback ist im Modus enforce blockiert"
					}
					i++
					cbWord = args[i]
				}
				if cbWord.isDynamic() {
					return fmt.Sprintf("dynamischer Callback bei %s -C ist im Modus enforce blockiert", cmdName)
				}
				if subIntent, reason := analyzeShellScript(cbWord.value, true); reason != "" {
					return reason
				} else if subIntent != nil {
					return fmt.Sprintf("Delivery-Konstrukt über %s -C (%s) ist im Modus enforce blockiert", cmdName, subIntent.CommandLabel)
				}
				j = len(flags)
			case 'u':
				return cmdName + " -u (Eingabe aus Dateideskriptor) ist im Modus enforce blockiert"
			case 'd', 'n', 'O', 's', 'c':
				if j+1 < len(flags) {
					j = len(flags)
				} else {
					if i+1 >= len(args) {
						return fmt.Sprintf("%s-Option -%c ohne Wert ist im Modus enforce blockiert", cmdName, ch)
					}
					i++
					j = len(flags)
				}
			default:
				return fmt.Sprintf("unbekannte %s-Option %q ist im Modus enforce blockiert", cmdName, val)
			}
		}
		i++
	}
	for _, w := range args[i:] {
		if w.isDynamic() {
			return fmt.Sprintf("dynamische Zielvariable bei %s ist im Modus enforce blockiert", cmdName)
		}
		if name := extractShellVarName(w.value); isProtectedShellEnvVar(name) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", name, cmdName)
		}
		if reason := checkShellVarSubscript(w.value, cmdName); reason != "" {
			return reason
		}
	}
	if st.hasFileInputRedir {
		return fmt.Sprintf("Datei- oder FD-Eingabeumleitung bei %s ist im Modus enforce blockiert", cmdName)
	}
	for _, hs := range st.hereStrings {
		if hs.hasANSI {
			return fmt.Sprintf("ANSI-C-Zeichenkette bei %s ist im Modus enforce blockiert", cmdName)
		}
		if reason := checkUnsafeValueString(hs.value, cmdName); reason != "" {
			return reason
		}
	}
	for _, body := range st.heredocBodies {
		if reason := checkUnsafeValueString(body, cmdName); reason != "" {
			return reason
		}
	}
	return ""
}

func checkGetoptsInvocation(args []shellWord) string {
	if len(args) == 0 {
		return ""
	}
	i := 0
	if !args[0].isDynamic() && args[0].value == "--" {
		i = 1
	} else if args[0].isDynamic() {
		for k := 1; k < len(args) && k <= 2; k++ {
			if k == 1 && args[k].isDynamic() {
				return "dynamische Zielvariable bei getopts ist im Modus enforce blockiert"
			}
			if !args[k].isDynamic() {
				if name := extractShellVarName(args[k].value); isProtectedShellEnvVar(name) {
					return fmt.Sprintf("Änderung der geschützten Variable %s über getopts ist im Modus enforce blockiert", name)
				}
				if reason := checkShellVarSubscript(args[k].value, "getopts"); reason != "" {
					return reason
				}
			}
		}
		return ""
	}
	if i+1 >= len(args) {
		return ""
	}
	target := args[i+1]
	if target.isDynamic() {
		return "dynamische Zielvariable bei getopts ist im Modus enforce blockiert"
	}
	if name := extractShellVarName(target.value); isProtectedShellEnvVar(name) {
		return fmt.Sprintf("Änderung der geschützten Variable %s über getopts ist im Modus enforce blockiert", name)
	}
	if reason := checkShellVarSubscript(target.value, "getopts"); reason != "" {
		return reason
	}
	return ""
}

func checkLetInvocation(args []shellWord) string {
	i := 0
	if len(args) > 0 && !args[0].isDynamic() && args[0].value == "--" {
		i = 1
	}
	for _, w := range args[i:] {
		if w.isDynamic() {
			return "dynamischer let-Aufruf ist im Modus enforce blockiert"
		}
		if reason := checkArithExpr(w.value, "let"); reason != "" {
			return reason
		}
	}
	return ""
}

func checkWaitInvocation(args []shellWord) string {
	i := 0
	for i < len(args) {
		w := args[i]
		val := w.value
		if !w.isDynamic() && val == "--" {
			break
		}
		if w.isDynamic() {
			return "dynamischer wait-Aufruf ist im Modus enforce blockiert"
		}
		if !strings.HasPrefix(val, "-") || val == "-" {
			break
		}
		flags := val[1:]
		j := 0
		for j < len(flags) {
			ch := flags[j]
			switch ch {
			case 'f', 'n':
				j++
			case 'p':
				if reason := checkShellFlagTargetVar(flags, j, args, &i, "wait -p"); reason != "" {
					return reason
				}
				j = len(flags)
			default:
				return fmt.Sprintf("unbekannte wait-Option %q ist im Modus enforce blockiert", val)
			}
		}
		i++
	}
	return ""
}

type arithTokenKind int

const (
	arithIdent arithTokenKind = iota
	arithNum
	arithAssignOp
	arithIncDec
	arithLBracket
	arithRBracket
	arithOtherOp
)

type arithToken struct {
	kind arithTokenKind
	text string
}

func checkArithExpr(expr, label string) string {
	return checkArithExprWithMode(expr, label, false)
}

func checkArithMutationStatic(expr, label string) string {
	return checkArithExprWithMode(expr, label, true)
}

func checkArithExprWithMode(expr, label string, allowDynamic bool) string {
	toks, errReason := tokenizeArithExpr(expr, label, allowDynamic)
	if errReason != "" {
		return errReason
	}
	return checkArithProtectedMutations(toks, expr, label, allowDynamic)
}

func tokenizeArithExpr(expr, label string, allowDynamic bool) ([]arithToken, string) {
	s := strings.ReplaceAll(strings.ReplaceAll(expr, "\\\r\n", ""), "\\\n", "")
	n := len(s)
	toks := make([]arithToken, 0, 8)
	i := 0
	for i < n {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			i++
			continue
		}
		if ch == '$' || ch == '`' {
			if !allowDynamic {
				return nil, fmt.Sprintf("dynamischer arithmetischer Ausdruck bei %s ist im Modus enforce blockiert", label)
			}
			toks = append(toks, arithToken{kind: arithOtherOp, text: s[i : i+1]})
			i++
			continue
		}
		if isShellVarStart(ch) {
			j := i + 1
			for j < n && isShellVarCont(s[j]) {
				j++
			}
			toks = append(toks, arithToken{kind: arithIdent, text: s[i:j]})
			i = j
			continue
		}
		if ch >= '0' && ch <= '9' {
			j := i + 1
			for j < n && (isShellVarCont(s[j]) || s[j] == '#' || s[j] == '@') {
				j++
			}
			toks = append(toks, arithToken{kind: arithNum, text: s[i:j]})
			i = j
			continue
		}
		if i+2 < n {
			three := s[i : i+3]
			if three == "<<=" || three == ">>=" {
				toks = append(toks, arithToken{kind: arithAssignOp, text: three})
				i += 3
				continue
			}
		}
		if i+1 < n {
			two := s[i : i+2]
			switch two {
			case "++", "--":
				toks = append(toks, arithToken{kind: arithIncDec, text: two})
				i += 2
				continue
			case "+=", "-=", "*=", "/=", "%=", "&=", "^=", "|=":
				toks = append(toks, arithToken{kind: arithAssignOp, text: two})
				i += 2
				continue
			case "==", "!=", "<=", ">=", "<<", ">>", "&&", "||", "**":
				toks = append(toks, arithToken{kind: arithOtherOp, text: two})
				i += 2
				continue
			}
		}
		switch ch {
		case '=':
			toks = append(toks, arithToken{kind: arithAssignOp, text: "="})
		case '[':
			toks = append(toks, arithToken{kind: arithLBracket, text: "["})
		case ']':
			toks = append(toks, arithToken{kind: arithRBracket, text: "]"})
		default:
			toks = append(toks, arithToken{kind: arithOtherOp, text: s[i : i+1]})
		}
		i++
	}

	return toks, ""
}

func checkArithProtectedMutations(toks []arithToken, expr, label string, allowDynamic bool) string {
	for k, tok := range toks {
		if tok.kind != arithIdent || !isProtectedShellEnvVar(tok.text) {
			continue
		}
		if k > 0 && toks[k-1].kind == arithIncDec {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", tok.text, label)
		}
		nextIdx := k + 1
		if nextIdx < len(toks) && toks[nextIdx].kind == arithLBracket {
			depth := 1
			nextIdx++
			for nextIdx < len(toks) && depth > 0 {
				switch toks[nextIdx].kind {
				case arithLBracket:
					depth++
				case arithRBracket:
					depth--
				}
				nextIdx++
			}
			if depth != 0 {
				if allowDynamic {
					continue
				}
				return fmt.Sprintf("ungeschlossener Array-Index bei %s ist im Modus enforce blockiert", label)
			}
		}
		if nextIdx < len(toks) && (toks[nextIdx].kind == arithAssignOp || toks[nextIdx].kind == arithIncDec) {
			return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", tok.text, label)
		}
	}
	if allowDynamic {
		return checkUnsafeValueString(expr, label)
	}
	for _, tok := range toks {
		if tok.kind == arithIdent {
			return fmt.Sprintf("Bezeichner %q in arithmetischem Ausdruck bei %s ist im Modus enforce blockiert", tok.text, label)
		}
		if tok.kind == arithLBracket || tok.kind == arithRBracket {
			return fmt.Sprintf("Array-Subskript in arithmetischem Ausdruck bei %s ist im Modus enforce blockiert", label)
		}
	}
	return ""
}

func isCondArithBinaryOp(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "-eq", "-ne", "-lt", "-le", "-gt", "-ge":
		return true
	default:
		return false
	}
}

func isCondNonArithBinaryOp(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "==", "=", "!=", "=~", "<", ">", "-ef", "-nt", "-ot":
		return true
	default:
		return false
	}
}

func isCondBinaryOp(w shellWord) bool {
	return isCondArithBinaryOp(w) || isCondNonArithBinaryOp(w)
}

func isCondUnaryOp(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	if len(w.value) != 2 || w.value[0] != '-' {
		return false
	}
	switch w.value[1] {
	case 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'k', 'p', 'r', 's', 't', 'u', 'w', 'x',
		'G', 'L', 'N', 'O', 'S', 'o', 'v', 'R', 'z', 'n':
		return true
	default:
		return false
	}
}

func isCondLogicOrClose(w shellWord) bool {
	if w.anyQuoted || w.isDynamic() {
		return false
	}
	switch w.value {
	case "&&", "||", ")":
		return true
	default:
		return false
	}
}

type condParser struct {
	words []shellWord
	pos   int
}

func (p *condParser) parseBinaryOp(op string, next func() string) string {
	if err := next(); err != "" {
		return err
	}
	for p.pos < len(p.words) && !p.words[p.pos].anyQuoted && !p.words[p.pos].isDynamic() && p.words[p.pos].value == op {
		p.pos++
		if err := next(); err != "" {
			return err
		}
	}
	return ""
}

func (p *condParser) parseOr() string {
	return p.parseBinaryOp("||", p.parseAnd)
}

func (p *condParser) parseAnd() string {
	return p.parseBinaryOp("&&", p.parseNot)
}

func checkShellFlagTargetVar(flags string, j int, args []shellWord, i *int, label string) string {
	var targetWord shellWord
	if j+1 < len(flags) {
		targetWord = shellWord{value: flags[j+1:]}
	} else {
		if *i+1 >= len(args) {
			return label + " ohne Zielvariable ist im Modus enforce blockiert"
		}
		*i++
		targetWord = args[*i]
	}
	if targetWord.isDynamic() {
		return fmt.Sprintf("dynamische Zielvariable bei %s ist im Modus enforce blockiert", label)
	}
	if name := extractShellVarName(targetWord.value); isProtectedShellEnvVar(name) {
		return fmt.Sprintf("Änderung der geschützten Variable %s über %s ist im Modus enforce blockiert", name, label)
	}
	return checkShellVarSubscript(targetWord.value, label)
}

func (p *condParser) parseNot() string {
	for p.pos < len(p.words) && !p.words[p.pos].anyQuoted && !p.words[p.pos].isDynamic() && p.words[p.pos].value == "!" {
		if p.pos+2 < len(p.words) && isCondBinaryOp(p.words[p.pos+1]) && !isCondLogicOrClose(p.words[p.pos+2]) {
			break
		}
		p.pos++
	}
	return p.parsePrimary()
}

func (p *condParser) parsePrimary() string {
	if p.pos >= len(p.words) {
		return "unvollständiger bedingter Ausdruck [[ ... ]] ist im Modus enforce blockiert"
	}
	cur := p.words[p.pos]
	if !cur.anyQuoted && !cur.isDynamic() && cur.value == "(" {
		p.pos++
		if err := p.parseOr(); err != "" {
			return err
		}
		if p.pos >= len(p.words) || p.words[p.pos].anyQuoted || p.words[p.pos].isDynamic() || p.words[p.pos].value != ")" {
			return "ungeschlossene Klammer in [[ ... ]] ist im Modus enforce blockiert"
		}
		p.pos++
		return ""
	}
	if p.pos+2 < len(p.words) && isCondBinaryOp(p.words[p.pos+1]) && !isCondLogicOrClose(p.words[p.pos+2]) {
		lhs := p.words[p.pos]
		op := p.words[p.pos+1]
		rhs := p.words[p.pos+2]
		p.pos += 3
		if isCondArithBinaryOp(op) {
			if lhs.isDynamic() {
				return "dynamischer arithmetischer Ausdruck bei [[ ... ]] ist im Modus enforce blockiert"
			}
			if err := checkArithExpr(lhs.value, "[[ ... ]]"); err != "" {
				return err
			}
			if rhs.isDynamic() {
				return "dynamischer arithmetischer Ausdruck bei [[ ... ]] ist im Modus enforce blockiert"
			}
			if err := checkArithExpr(rhs.value, "[[ ... ]]"); err != "" {
				return err
			}
		}
		return ""
	}
	if isCondUnaryOp(cur) && p.pos+1 < len(p.words) && !isCondLogicOrClose(p.words[p.pos+1]) {
		arg := p.words[p.pos+1]
		p.pos += 2
		if cur.value == "-v" || cur.value == "-R" {
			if arg.isDynamic() {
				return fmt.Sprintf("dynamischer Operand bei [[ %s ... ]] ist im Modus enforce blockiert", cur.value)
			}
			if err := checkShellVarSubscript(arg.value, "[[ "+cur.value+" ]]"); err != "" {
				return err
			}
		}
		return ""
	}
	if !isCondLogicOrClose(cur) {
		p.pos++
		return ""
	}
	return "unerwartetes Token in [[ ... ]] ist im Modus enforce blockiert"
}

func checkDoubleBracketCond(words []shellWord) string {
	if len(words) == 0 {
		return ""
	}
	p := &condParser{words: words}
	if err := p.parseOr(); err != "" {
		return err
	}
	if p.pos != len(p.words) {
		return "unerwartetes Token in [[ ... ]] ist im Modus enforce blockiert"
	}
	return ""
}

func isTestBinaryOp(w shellWord) bool {
	if w.isDynamic() {
		return false
	}
	switch w.value {
	case "=", "==", "!=", "<", ">", "-eq", "-ne", "-lt", "-le", "-gt", "-ge", "-ef", "-nt", "-ot":
		return true
	default:
		return false
	}
}

func checkTestInvocation(cmdName string, args []shellWord) string {
	if cmdName == "[" && len(args) > 0 {
		last := args[len(args)-1]
		if !last.isDynamic() && last.value == "]" {
			args = args[:len(args)-1]
		}
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		if i > 0 && isTestBinaryOp(w) {
			i++
			continue
		}
		if w.isDynamic() {
			if !(i+1 < len(args) && isTestBinaryOp(args[i+1])) && i+1 < len(args) &&
				(args[i+1].isDynamic() || strings.ContainsRune(args[i+1].value, '[')) {
				return fmt.Sprintf("dynamischer Operand bei %s ist im Modus enforce blockiert", cmdName)
			}
			continue
		}
		if w.value == "-v" || w.value == "-R" {
			if i+2 < len(args) && isTestBinaryOp(args[i+1]) {
				continue
			}
			if i+1 < len(args) {
				target := args[i+1]
				if target.isDynamic() {
					return fmt.Sprintf("dynamischer Operand bei %s %s ist im Modus enforce blockiert", cmdName, w.value)
				}
				if reason := checkShellVarSubscript(target.value, cmdName+" "+w.value); reason != "" {
					return reason
				}
				i++
			}
		}
	}
	return ""
}

func checkSetInvocation(args []shellWord) string {
	for i := 0; i < len(args); i++ {
		w := args[i]
		val := w.value
		if !w.isDynamic() && (val == "--" || val == "-") {
			break
		}
		if w.isDynamic() {
			return "dynamischer set-Aufruf ist im Modus enforce blockiert"
		}
		if val == "-a" || (strings.HasPrefix(val, "-") && !strings.HasPrefix(val, "--") && strings.ContainsRune(val[1:], 'a')) {
			return "set -a (allexport) ist im Modus enforce blockiert"
		}
		if val == "-o" {
			if i+1 < len(args) {
				next := args[i+1]
				if next.isDynamic() || strings.EqualFold(strings.TrimSpace(next.value), "allexport") {
					return "set -o allexport ist im Modus enforce blockiert"
				}
				i++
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
	if trimmed == "" || trimmed == "-" || strings.HasPrefix(trimmed, "~") {
		return fmt.Sprintf("nicht eindeutiges Zielverzeichnis %q bei %s im Modus enforce blockiert", dir, label)
	}
	if strings.ContainsAny(dir, "*?[") {
		return fmt.Sprintf("Wildcards im Zielverzeichnis %q bei %s im Modus enforce blockiert", dir, label)
	}
	return ""
}

func parseLiteralCdDir(args []shellWord) (string, bool, string) {
	var pos []shellWord
	afterEnd := false
	physical := false
	for _, w := range args {
		if w.isDynamic() {
			return "", false, "dynamisches Ziel bei cd ist im Modus enforce blockiert"
		}
		if !afterEnd && w.value == "--" {
			afterEnd = true
			continue
		}
		if !afterEnd && strings.HasPrefix(w.value, "-") && w.value != "-" {
			if strings.HasPrefix(w.value, "--") {
				return "", false, fmt.Sprintf("nicht eindeutige cd-Option %q", w.value)
			}
			for j := 1; j < len(w.value); j++ {
				switch w.value[j] {
				case 'P':
					physical = true
				case 'L':
					physical = false
				case 'e':
				default:
					return "", false, fmt.Sprintf("nicht eindeutige cd-Option %q", w.value)
				}
			}
			continue
		}
		pos = append(pos, w)
	}
	if len(pos) != 1 {
		return "", false, "cd erfordert genau ein literales Zielverzeichnis"
	}
	if errMsg := validateLiteralDirWord(pos[0], "cd"); errMsg != "" {
		return "", false, errMsg
	}
	if !physical && pathHasDotDotSegment(pos[0].value) {
		return "", false, "logisches cd mit \"..\" ist wegen möglicher Symlink-Abweichung im Modus enforce blockiert (bitte absoluten Pfad oder cd -P verwenden)"
	}
	return pos[0].value, physical, ""
}
