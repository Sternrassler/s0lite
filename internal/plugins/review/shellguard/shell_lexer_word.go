package shellguard

import (
	"errors"
	"strings"
)

func parseShellWord(src string, start int) (shellWord, int, error) {
	p := shellWordParser{src: src, i: start}
	return p.parse()
}

type shellWordParser struct {
	src          string
	i            int
	w            shellWord
	val          strings.Builder
	subBuf       strings.Builder
	rhsBuf       strings.Builder
	assignStage  int // 0=Name, 1=Subskript [...], 2=nach ], 3=RHS nach =, -1=keine Zuweisung.
	bracketDepth int
	subDynamic   bool
}

func (p *shellWordParser) abortAssignName() {
	if p.assignStage == 0 || p.assignStage == 2 {
		p.assignStage = -1
	}
}

func (p *shellWordParser) writeByte(b byte) {
	p.val.WriteByte(b)
	if p.assignStage == 1 {
		p.subBuf.WriteByte(b)
	} else if p.assignStage == 3 {
		p.rhsBuf.WriteByte(b)
	}
}

func (p *shellWordParser) writeString(s string) {
	p.val.WriteString(s)
	if p.assignStage == 1 {
		p.subBuf.WriteString(s)
	} else if p.assignStage == 3 {
		p.rhsBuf.WriteString(s)
	}
}

func (p *shellWordParser) recordBacktick(start int) error {
	inner, nextPos, err := scanBacktick(p.src, start)
	if err != nil {
		return err
	}
	p.w.hasCmdSub = true
	p.w.cmdSubs = append(p.w.cmdSubs, inner)
	if p.assignStage == 1 {
		p.subDynamic = true
	}
	if p.w.isEnvAssign {
		p.w.envValDynamic = true
	}
	p.i = nextPos
	return nil
}

func (p *shellWordParser) parse() (shellWord, int, error) {
	n := len(p.src)
	for p.i < n {
		ch := p.src[p.i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
			ch == ';' || ch == '&' || ch == '|' || ch == '(' || ch == ')' || ch == '<' || ch == '>' {
			break
		}
		var err error
		switch ch {
		case '\'':
			err = p.parseSingleQuote()
		case '"':
			err = p.parseDoubleQuote()
		case '\\':
			p.parseBackslash()
		case '$':
			err = p.parseDollar()
		case '`':
			p.abortAssignName()
			err = p.recordBacktick(p.i + 1)
		default:
			p.parseLiteral(ch)
		}
		if err != nil {
			return p.w, 0, err
		}
	}
	p.w.value = p.val.String()
	if p.w.isEnvAssign {
		p.w.envRHS = p.rhsBuf.String()
	} else {
		p.w.envName = ""
	}
	return p.w, p.i, nil
}

func (p *shellWordParser) parseSingleQuote() error {
	p.w.anyQuoted = true
	p.abortAssignName()
	p.i++
	end := strings.IndexByte(p.src[p.i:], '\'')
	if end < 0 {
		return errors.New("ungeschlossenes einfaches Anführungszeichen")
	}
	chunkEnd := p.i + end
	p.writeString(p.src[p.i:chunkEnd])
	p.i = chunkEnd + 1
	return nil
}

func (p *shellWordParser) parseDoubleQuote() error {
	p.w.anyQuoted = true
	p.abortAssignName()
	p.i++
	n := len(p.src)
	for p.i < n {
		dc := p.src[p.i]
		if dc == '"' {
			p.i++
			return nil
		}
		if dc == '\\' && p.i+1 < n {
			p.parseDoubleQuoteEscape()
			continue
		}
		if dc == '$' {
			consumed, err := p.tryConsumeDollarInQuote()
			if err != nil {
				return err
			}
			if consumed {
				continue
			}
		}
		if dc == '`' {
			if err := p.recordBacktick(p.i + 1); err != nil {
				return err
			}
			continue
		}
		p.writeByte(dc)
		p.i++
	}
	return errors.New("ungeschlossenes doppeltes Anführungszeichen")
}

func (p *shellWordParser) parseDoubleQuoteEscape() {
	next := p.src[p.i+1]
	if next == '\n' {
		p.i += 2
		return
	}
	if next == '\r' && p.i+2 < len(p.src) && p.src[p.i+2] == '\n' {
		p.i += 3
		return
	}
	if next == '"' || next == '\\' || next == '$' || next == '`' {
		p.writeByte(next)
		p.i += 2
		return
	}
	p.writeByte('\\')
	p.writeByte(next)
	p.i += 2
}

func (p *shellWordParser) tryConsumeDollarInQuote() (bool, error) {
	valBefore := p.val.Len()
	nextPos, consumed, err := consumeDollarInWord(p.src, p.i, &p.w, &p.val)
	if err != nil {
		return false, err
	}
	if !consumed {
		return false, nil
	}
	if p.assignStage == 1 {
		p.subDynamic = true
		p.subBuf.WriteString(p.val.String()[valBefore:])
	} else if p.assignStage == 3 {
		p.rhsBuf.WriteString(p.val.String()[valBefore:])
	}
	p.i = nextPos
	return true, nil
}

func (p *shellWordParser) parseBackslash() {
	p.w.anyQuoted = true
	p.abortAssignName()
	if p.i+1 >= len(p.src) {
		p.i++
		return
	}
	next := p.src[p.i+1]
	if next == '\n' {
		p.i += 2
		return
	}
	if next == '\r' && p.i+2 < len(p.src) && p.src[p.i+2] == '\n' {
		p.i += 3
		return
	}
	p.writeByte(next)
	p.i += 2
}

func (p *shellWordParser) parseDollar() error {
	n := len(p.src)
	if p.i+1 < n && (p.src[p.i+1] == '\'' || p.src[p.i+1] == '"') {
		return p.parseANSIQuote(p.src[p.i+1])
	}
	valBefore := p.val.Len()
	nextPos, consumed, err := consumeDollarInWord(p.src, p.i, &p.w, &p.val)
	if err != nil {
		return err
	}
	if consumed {
		switch {
		case p.assignStage == 0 || p.assignStage == 2:
			p.assignStage = -1
		case p.assignStage == 1:
			p.subDynamic = true
			p.subBuf.WriteString(p.val.String()[valBefore:])
		case p.assignStage == 3:
			p.rhsBuf.WriteString(p.val.String()[valBefore:])
		}
		p.i = nextPos
		return nil
	}
	p.abortAssignName()
	p.writeByte('$')
	p.i++
	return nil
}

func (p *shellWordParser) parseANSIQuote(quote byte) error {
	p.w.anyQuoted = true
	p.w.hasANSI = true
	if p.assignStage == 0 || p.assignStage == 2 {
		p.assignStage = -1
	} else if p.assignStage == 1 {
		p.subDynamic = true
	}
	if p.w.isEnvAssign {
		p.w.envValDynamic = true
	}
	p.i += 2
	n := len(p.src)
	for p.i < n {
		if p.src[p.i] == '\\' && p.i+1 < n {
			p.i += 2
			continue
		}
		if p.src[p.i] == quote {
			p.i++
			return nil
		}
		p.i++
	}
	return errors.New("ungeschlossene ANSI-C-Zeichenkette")
}

func (p *shellWordParser) parseLiteral(ch byte) {
	switch p.assignStage {
	case 0:
		p.advanceAssignName(ch)
	case 1:
		switch {
		case ch == '[':
			p.bracketDepth++
			p.subBuf.WriteByte(ch)
		case ch == ']':
			p.bracketDepth--
			if p.bracketDepth == 0 {
				p.assignStage = 2
			} else {
				p.subBuf.WriteByte(ch)
			}
		default:
			p.subBuf.WriteByte(ch)
		}
	case 2:
		if ch == '=' {
			p.w.isEnvAssign = true
			p.w.envHasSubscript = true
			p.w.envSubscript = p.subBuf.String()
			p.w.envSubscriptDynamic = p.subDynamic
			p.assignStage = 3
		} else if !(ch == '+' && p.i+1 < len(p.src) && p.src[p.i+1] == '=') {
			p.w.envName = ""
			p.assignStage = -1
		}
	case 3:
		p.rhsBuf.WriteByte(ch)
	}
	if ch == '*' || ch == '?' || ch == '[' {
		p.w.hasWildcard = true
	}
	p.val.WriteByte(ch)
	p.i++
}

func (p *shellWordParser) advanceAssignName(ch byte) {
	if ch == '=' {
		prefix := strings.TrimSuffix(p.val.String(), "+")
		if isValidShellVarName(prefix) {
			p.w.isEnvAssign = true
			p.w.envName = prefix
			p.assignStage = 3
		} else {
			p.assignStage = -1
		}
		return
	}
	if ch == '[' {
		if isValidShellVarName(p.val.String()) {
			p.w.envName = p.val.String()
			p.assignStage = 1
			p.bracketDepth = 1
		} else {
			p.assignStage = -1
		}
		return
	}
	if ch == '+' {
		if !(isValidShellVarName(p.val.String()) && p.i+1 < len(p.src) && p.src[p.i+1] == '=') {
			p.assignStage = -1
		}
		return
	}
	if (p.val.Len() == 0 && !isShellVarStart(ch)) || (p.val.Len() > 0 && !isShellVarCont(ch)) {
		p.assignStage = -1
	}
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
			exprEnd := max(endPos-2, exprStart)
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
		exprEnd := max(endPos-1, exprStart)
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

func scanBalancedDelim(src string, start int, openCh, closeCh byte, initDepth int, errMsg string) (int, error) {
	depth := initDepth
	n := len(src)
	i := start
	for i < n {
		if src[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		switch src[i] {
		case openCh:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
		i++
	}
	return 0, errors.New(errMsg)
}

func scanArithExpansion(src string, start int) (int, error) {
	return scanBalancedDelim(src, start, '(', ')', 2, "ungeschlossene arithmetische Expansion $((...))")
}

func scanLegacyArithExpansion(src string, start int) (int, error) {
	return scanBalancedDelim(src, start, '[', ']', 1, "ungeschlossene arithmetische Expansion $[...]")
}
