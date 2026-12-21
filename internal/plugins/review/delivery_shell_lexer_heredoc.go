package review

import (
	"errors"
	"fmt"
	"strings"
)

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
				if src[i] == '$' && i+1 < n {
					if src[i+1] == '(' {
						if i+2 < n && src[i+2] == '(' {
							exprStart := i + 3
							endPos, err := scanArithExpansion(src, exprStart)
							if err != nil {
								return 0, err
							}
							exprEnd := endPos - 2
							if exprEnd < exprStart {
								exprEnd = exprStart
							}
							w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$((...))"})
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
					if src[i+1] == '[' {
						exprStart := i + 2
						endPos, err := scanLegacyArithExpansion(src, exprStart)
						if err != nil {
							return 0, err
						}
						exprEnd := endPos - 1
						if exprEnd < exprStart {
							exprEnd = exprStart
						}
						w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$[...]"})
						i = endPos
						continue
					}
					if src[i+1] == '{' {
						endPos, err := scanBraceExpansion(src, i+2, w)
						if err != nil {
							return 0, err
						}
						i = endPos
						continue
					}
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
			if i+1 < n {
				if src[i+1] == '(' {
					if i+2 < n && src[i+2] == '(' {
						exprStart := i + 3
						endPos, err := scanArithExpansion(src, exprStart)
						if err != nil {
							return 0, err
						}
						exprEnd := endPos - 2
						if exprEnd < exprStart {
							exprEnd = exprStart
						}
						w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$((...))"})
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
				if src[i+1] == '[' {
					exprStart := i + 2
					endPos, err := scanLegacyArithExpansion(src, exprStart)
					if err != nil {
						return 0, err
					}
					exprEnd := endPos - 1
					if exprEnd < exprStart {
						exprEnd = exprStart
					}
					w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$[...]"})
					i = endPos
					continue
				}
				if src[i+1] == '{' {
					endPos, err := scanBraceExpansion(src, i+2, w)
					if err != nil {
						return 0, err
					}
					i = endPos
					continue
				}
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
				analyzeBraceExpansionBody(src[start:i], w)
				return i + 1, nil
			}
			i++
		default:
			i++
		}
	}
	return 0, errors.New("ungeschlossene Variablenexpansion ${...}")
}

func analyzeBraceExpansionBody(body string, w *shellWord) {
	if body == "" || w == nil {
		return
	}
	i := 0
	n := len(body)
	hasPrefixOp := false
	isIndirect := false
	if body[i] == '!' {
		isIndirect = true
		hasPrefixOp = true
		i++
	} else if body[i] == '#' {
		if n > 1 && (isShellVarStart(body[1]) || isSpecialShellParam(body[1])) {
			hasPrefixOp = true
			i++
		}
	}

	varName := ""
	if i < n && isShellVarStart(body[i]) {
		nameStart := i
		i++
		for i < n && isShellVarCont(body[i]) {
			i++
		}
		varName = body[nameStart:i]
	} else if i < n && isSpecialShellParam(body[i]) {
		nameStart := i
		if body[i] >= '0' && body[i] <= '9' {
			for i < n && body[i] >= '0' && body[i] <= '9' {
				i++
			}
		} else {
			i++
		}
		varName = body[nameStart:i]
	} else {
		if isIndirect {
			w.blockReasons = append(w.blockReasons, "indirekte Variablenexpansion ${!...} ist im Modus enforce blockiert")
		}
		return
	}

	if i < n && body[i] == '[' {
		sub, nextIdx, ok := scanBalancedBracketSubscript(body, i)
		if !ok {
			w.blockReasons = append(w.blockReasons, "ungeschlossenes Array-Subskript in ${...} ist im Modus enforce blockiert")
			return
		}
		trimmedSub := strings.TrimSpace(sub)
		if trimmedSub != "@" && trimmedSub != "*" {
			if isIndirect {
				if reason := checkArithExpr(sub, "${...[...]}"); reason != "" {
					w.blockReasons = append(w.blockReasons, reason)
				}
			} else {
				w.arithExprs = append(w.arithExprs, shellArithExpr{expr: sub, label: "${...[...]}"})
			}
		}
		i = nextIdx
	}

	if isIndirect {
		w.blockReasons = append(w.blockReasons, "indirekte Variablenexpansion ${!...} ist im Modus enforce blockiert")
		return
	}
	if i >= n || hasPrefixOp {
		return
	}
	rest := body[i:]
	switch {
	case strings.HasPrefix(rest, ":=") || strings.HasPrefix(rest, "="):
		if isProtectedShellEnvVar(varName) {
			w.blockReasons = append(w.blockReasons, fmt.Sprintf("Änderung der geschützten Variable %s über ${...=...} ist im Modus enforce blockiert", varName))
			return
		}
		rhs := strings.TrimPrefix(strings.TrimPrefix(rest, ":"), "=")
		if strings.Contains(rhs, "$'") || strings.Contains(rhs, `$"`) {
			w.blockReasons = append(w.blockReasons, "ANSI-C-Zeichenkette in ${...=...} ist im Modus enforce blockiert")
			return
		}
		if reason := checkArithMutationStatic(rhs, "${...=...}"); reason != "" {
			w.blockReasons = append(w.blockReasons, reason)
		}
	case rest[0] == ':':
		if len(rest) >= 2 && (rest[1] == '-' || rest[1] == '?' || rest[1] == '+') {
			return
		}
		w.arithExprs = append(w.arithExprs, shellArithExpr{expr: rest[1:], label: "${...:...}"})
	case rest[0] == '@':
		if rest != "@Q" {
			w.blockReasons = append(w.blockReasons, fmt.Sprintf("Parameter-Transformation ${...%s} ist im Modus enforce blockiert", rest))
		}
	}
}

func scanUnquotedHeredoc(body string) (shellWord, error) {
	var w shellWord
	var val strings.Builder
	n := len(body)
	i := 0
	for i < n {
		switch body[i] {
		case '\\':
			if i+1 < n {
				next := body[i+1]
				if next == '\n' {
					i += 2
					continue
				}
				if next == '\r' && i+2 < n && body[i+2] == '\n' {
					i += 3
					continue
				}
				if next == '$' || next == '`' || next == '\\' {
					i += 2
					continue
				}
			}
			i++
		case '$':
			nextPos, consumed, err := consumeDollarInWord(body, i, &w, &val)
			if err != nil {
				return w, err
			}
			if consumed {
				i = nextPos
				continue
			}
			i++
		case '`':
			inner, nextPos, err := scanBacktick(body, i+1)
			if err != nil {
				return w, err
			}
			w.hasCmdSub = true
			w.cmdSubs = append(w.cmdSubs, inner)
			i = nextPos
		default:
			i++
		}
	}
	return w, nil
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
