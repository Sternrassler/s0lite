package review

import (
	"errors"
	"strings"
)

func parseShellWord(src string, start int) (shellWord, int, error) {
	var w shellWord
	var val strings.Builder
	var subBuf strings.Builder
	var rhsBuf strings.Builder
	n := len(src)
	i := start
	// assignStage: 0=Name, 1=Subskript [...], 2=nach ], 3=RHS nach =, -1=keine Zuweisung.
	assignStage := 0
	bracketDepth := 0
	subDynamic := false

	for i < n {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
			ch == ';' || ch == '&' || ch == '|' || ch == '(' || ch == ')' || ch == '<' || ch == '>' {
			break
		}

		switch ch {
		case '\'':
			w.anyQuoted = true
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			}
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return w, 0, errors.New("ungeschlossenes einfaches Anführungszeichen")
			}
			chunkEnd := i + end
			chunk := src[i:chunkEnd]
			val.WriteString(chunk)
			if assignStage == 1 {
				subBuf.WriteString(chunk)
			} else if assignStage == 3 {
				rhsBuf.WriteString(chunk)
			}
			i = chunkEnd + 1

		case '"':
			w.anyQuoted = true
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			}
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
						if assignStage == 1 {
							subBuf.WriteByte(next)
						} else if assignStage == 3 {
							rhsBuf.WriteByte(next)
						}
						i += 2
						continue
					}
					val.WriteByte('\\')
					val.WriteByte(next)
					if assignStage == 1 {
						subBuf.WriteByte('\\')
						subBuf.WriteByte(next)
					} else if assignStage == 3 {
						rhsBuf.WriteByte('\\')
						rhsBuf.WriteByte(next)
					}
					i += 2
					continue
				}
				if dc == '$' {
					valBefore := val.Len()
					nextPos, consumed, err := consumeDollarInWord(src, i, &w, &val)
					if err != nil {
						return w, 0, err
					}
					if consumed {
						if assignStage == 1 {
							subDynamic = true
							subBuf.WriteString(val.String()[valBefore:])
						} else if assignStage == 3 {
							rhsBuf.WriteString(val.String()[valBefore:])
						}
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
					if assignStage == 1 {
						subDynamic = true
					}
					if w.isEnvAssign {
						w.envValDynamic = true
					}
					i = nextPos
					continue
				}
				val.WriteByte(dc)
				if assignStage == 1 {
					subBuf.WriteByte(dc)
				} else if assignStage == 3 {
					rhsBuf.WriteByte(dc)
				}
				i++
			}
			if !closed {
				return w, 0, errors.New("ungeschlossenes doppeltes Anführungszeichen")
			}

		case '\\':
			w.anyQuoted = true
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			}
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
			if assignStage == 1 {
				subBuf.WriteByte(next)
			} else if assignStage == 3 {
				rhsBuf.WriteByte(next)
			}
			i += 2

		case '$':
			if i+1 < n && (src[i+1] == '\'' || src[i+1] == '"') {
				quote := src[i+1]
				w.anyQuoted = true
				w.hasANSI = true
				if assignStage == 0 || assignStage == 2 {
					assignStage = -1
				} else if assignStage == 1 {
					subDynamic = true
				}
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
			valBefore := val.Len()
			nextPos, consumed, err := consumeDollarInWord(src, i, &w, &val)
			if err != nil {
				return w, 0, err
			}
			if consumed {
				if assignStage == 0 || assignStage == 2 {
					assignStage = -1
				} else if assignStage == 1 {
					subDynamic = true
					subBuf.WriteString(val.String()[valBefore:])
				} else if assignStage == 3 {
					rhsBuf.WriteString(val.String()[valBefore:])
				}
				i = nextPos
				continue
			}
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			} else if assignStage == 1 {
				subBuf.WriteByte('$')
			} else if assignStage == 3 {
				rhsBuf.WriteByte('$')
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
			if assignStage == 0 || assignStage == 2 {
				assignStage = -1
			} else if assignStage == 1 {
				subDynamic = true
			}
			if w.isEnvAssign {
				w.envValDynamic = true
			}
			i = nextPos

		default:
			switch assignStage {
			case 0:
				if ch == '=' {
					prefix := strings.TrimSuffix(val.String(), "+")
					if isValidShellVarName(prefix) {
						w.isEnvAssign = true
						w.envName = prefix
						assignStage = 3
					} else {
						assignStage = -1
					}
				} else if ch == '[' {
					if isValidShellVarName(val.String()) {
						w.envName = val.String()
						assignStage = 1
						bracketDepth = 1
					} else {
						assignStage = -1
					}
				} else if ch == '+' {
					if !(isValidShellVarName(val.String()) && i+1 < n && src[i+1] == '=') {
						assignStage = -1
					}
				} else if (val.Len() == 0 && !isShellVarStart(ch)) || (val.Len() > 0 && !isShellVarCont(ch)) {
					assignStage = -1
				}
			case 1:
				if ch == '[' {
					bracketDepth++
					subBuf.WriteByte(ch)
				} else if ch == ']' {
					bracketDepth--
					if bracketDepth == 0 {
						assignStage = 2
					} else {
						subBuf.WriteByte(ch)
					}
				} else {
					subBuf.WriteByte(ch)
				}
			case 2:
				if ch == '=' {
					w.isEnvAssign = true
					w.envHasSubscript = true
					w.envSubscript = subBuf.String()
					w.envSubscriptDynamic = subDynamic
					assignStage = 3
				} else if !(ch == '+' && i+1 < n && src[i+1] == '=') {
					w.envName = ""
					assignStage = -1
				}
			case 3:
				rhsBuf.WriteByte(ch)
			}
			if ch == '*' || ch == '?' || ch == '[' {
				w.hasWildcard = true
			}
			val.WriteByte(ch)
			i++
		}
	}

	w.value = val.String()
	if w.isEnvAssign {
		w.envRHS = rhsBuf.String()
	} else {
		w.envName = ""
	}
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
			exprStart := idx + 3
			endPos, err := scanArithExpansion(src, exprStart)
			if err != nil {
				return 0, true, err
			}
			exprEnd := endPos - 2
			if exprEnd < exprStart {
				exprEnd = exprStart
			}
			w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$((...))"})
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
	if next == '[' {
		// Veraltete Bash-Arithmetik-Expansion $[...].
		exprStart := idx + 2
		endPos, err := scanLegacyArithExpansion(src, exprStart)
		if err != nil {
			return 0, true, err
		}
		exprEnd := endPos - 1
		if exprEnd < exprStart {
			exprEnd = exprStart
		}
		w.arithExprs = append(w.arithExprs, shellArithExpr{expr: src[exprStart:exprEnd], label: "$[...]"})
		w.hasVar = true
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

func scanLegacyArithExpansion(src string, start int) (int, error) {
	depth := 1
	n := len(src)
	i := start
	for i < n {
		if src[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if src[i] == '[' {
			depth++
		} else if src[i] == ']' {
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
		i++
	}
	return 0, errors.New("ungeschlossene arithmetische Expansion $[...]")
}
