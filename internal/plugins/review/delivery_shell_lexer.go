package review

import (
	"errors"
	"fmt"
	"strings"
)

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
	expectHereString := false
	inSubshellDepth := 0
	inBraceGroup := false
	lastWordEnd := -1

	flushStmt := func(sep string) {
		if sep == "&" || len(cur.words) > 0 || len(cur.cmdSubs) > 0 || len(cur.arithExprs) > 0 || len(cur.blockReasons) > 0 || len(cur.condExprs) > 0 || len(cur.heredocBodies) > 0 || len(cur.hereStrings) > 0 || cur.hasInputRedir || cur.hasSubshell || cur.hasCompound {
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
		expectHereString = false
		lastWordEnd = -1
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
						subWord, hdErr := scanUnquotedHeredoc(body)
						if hdErr != nil {
							return nil, hdErr
						}
						stmts[hd.stmtIdx].cmdSubs = append(stmts[hd.stmtIdx].cmdSubs, subWord.cmdSubs...)
						stmts[hd.stmtIdx].arithExprs = append(stmts[hd.stmtIdx].arithExprs, subWord.arithExprs...)
						stmts[hd.stmtIdx].blockReasons = append(stmts[hd.stmtIdx].blockReasons, subWord.blockReasons...)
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
						expectHereString = true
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
					cur.hasFileInputRedir = true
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

		// Arithmetische Kommandos ((...)) und C-Stil for ((...)).
		if src[i] == '(' && i+1 < n && src[i+1] == '(' {
			isForArith := wordsEndWithKeyword(cur.words, "for") ||
				(len(cur.words) == 0 && len(stmts) > 0 && stmts[len(stmts)-1].sepAfter == "\n" && wordsEndWithKeyword(stmts[len(stmts)-1].words, "for"))
			arithExpr, nextPos, ok, arithErr := tryScanDoubleParenArith(src, i, isForArith)
			if arithErr != nil {
				return nil, arithErr
			}
			if ok {
				label := "((...))"
				if isForArith {
					label = "for ((...))"
				}
				cur.arithExprs = append(cur.arithExprs, shellArithExpr{expr: arithExpr, label: label})
				cur.hasCompound = true
				i = nextPos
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
			if lastWordEnd == i && len(cur.words) > 0 {
				prev := cur.words[len(cur.words)-1]
				if prev.isEnvAssign && prev.envRHS == "" && strings.HasSuffix(prev.value, "=") {
					nextPos, arrErr := scanArrayLiteral(src, i+1, &cur)
					if arrErr != nil {
						return nil, arrErr
					}
					i = nextPos
					lastWordEnd = -1
					continue
				}
			}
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
				cur.hasFileInputRedir = true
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
			if expectHereString {
				expectHereString = false
				cur.hereStrings = append(cur.hereStrings, w)
			}
			lastWordEnd = -1
			cur.cmdSubs = append(cur.cmdSubs, w.cmdSubs...)
			cur.arithExprs = append(cur.arithExprs, w.arithExprs...)
			cur.blockReasons = append(cur.blockReasons, w.blockReasons...)
			continue
		}
		if !w.anyQuoted && !w.isDynamic() && w.value == "[[" && isDoubleBracketCommandStart(cur.words) {
			condWords, condEnd, condErr := scanDoubleBracketCond(src, i)
			if condErr != nil {
				return nil, condErr
			}
			cur.hasCompound = true
			cur.words = append(cur.words, w)
			for _, cw := range condWords {
				cur.cmdSubs = append(cur.cmdSubs, cw.cmdSubs...)
				cur.arithExprs = append(cur.arithExprs, cw.arithExprs...)
				cur.blockReasons = append(cur.blockReasons, cw.blockReasons...)
			}
			cur.condExprs = append(cur.condExprs, condWords)
			i = condEnd
			lastWordEnd = -1
			continue
		}
		cur.words = append(cur.words, w)
		lastWordEnd = i
	}

	if len(cur.words) > 0 || len(cur.cmdSubs) > 0 || len(cur.arithExprs) > 0 || len(cur.blockReasons) > 0 || len(cur.condExprs) > 0 || len(cur.heredocBodies) > 0 || len(cur.hereStrings) > 0 || cur.hasInputRedir {
		stmts = append(stmts, cur)
	}
	if len(pending) > 0 {
		return nil, fmt.Errorf("ungeschlossenes Heredoc (%q)", pending[0].delim)
	}
	return stmts, nil
}

func isDoubleBracketCommandStart(words []shellWord) bool {
	if len(words) == 0 {
		return true
	}
	i := 0
	for i < len(words) {
		w := words[i]
		if w.anyQuoted || w.isDynamic() {
			return false
		}
		switch w.value {
		case "if", "then", "elif", "else", "do", "while", "until", "!", "{", "time", "-p":
			i++
		case "coproc":
			i++
			if i < len(words) && !words[i].anyQuoted && !words[i].isDynamic() && !isCoprocCompoundStart(words[i]) {
				i++
			}
		default:
			return false
		}
	}
	return true
}

func scanDoubleBracketCond(src string, start int) ([]shellWord, int, error) {
	var words []shellWord
	n := len(src)
	i := start
	expectRegex := false

	for i < n {
		if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n' {
			i++
			continue
		}
		if src[i] == '\\' && i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n')) {
			if src[i+1] == '\r' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		if expectRegex {
			expectRegex = false
			w, nextPos, err := parseDoubleBracketRegexWord(src, i)
			if err != nil {
				return nil, 0, err
			}
			if !w.anyQuoted && !w.isDynamic() && w.value == "]]" {
				return nil, 0, errors.New("fehlender Regex-Operand vor ]] in [[ ... ]]")
			}
			words = append(words, w)
			i = nextPos
			continue
		}

		if i+1 < n {
			two := src[i : i+2]
			if two == "&&" || two == "||" {
				words = append(words, shellWord{value: two})
				i += 2
				continue
			}
		}
		switch src[i] {
		case '(', ')', '<', '>':
			words = append(words, shellWord{value: src[i : i+1]})
			i++
			continue
		case ';', '&', '|':
			return nil, 0, fmt.Errorf("unerwarteter Operator %q in [[ ... ]]", string(src[i]))
		}

		w, nextPos, err := parseShellWord(src, i)
		if err != nil {
			return nil, 0, err
		}
		i = nextPos
		if !w.anyQuoted && !w.isDynamic() && w.value == "]]" {
			return words, i, nil
		}
		if !w.anyQuoted && !w.isDynamic() && w.value == "=~" {
			expectRegex = true
		}
		words = append(words, w)
	}
	return nil, 0, errors.New("ungeschlossener bedingter Ausdruck [[ ... ]]")
}

func parseDoubleBracketRegexWord(src string, start int) (shellWord, int, error) {
	var w shellWord
	var val strings.Builder
	n := len(src)
	i := start
	parenDepth := 0

	for i < n {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ';' {
			break
		}
		if ch == '&' {
			break
		}
		if ch == '|' && i+1 < n && src[i+1] == '|' && parenDepth == 0 {
			break
		}
		if ch == ')' && parenDepth == 0 {
			break
		}
		switch ch {
		case '\'':
			w.anyQuoted = true
			i++
			end := strings.IndexByte(src[i:], '\'')
			if end < 0 {
				return w, 0, errors.New("ungeschlossenes einfaches Anführungszeichen in [[ ... ]]")
			}
			chunkEnd := i + end
			val.WriteString(src[i:chunkEnd])
			i = chunkEnd + 1
		case '"':
			w.anyQuoted = true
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
					i = nextPos
					continue
				}
				val.WriteByte(dc)
				i++
			}
			if !closed {
				return w, 0, errors.New("ungeschlossenes doppeltes Anführungszeichen in [[ ... ]]")
			}
		case '\\':
			w.anyQuoted = true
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
			i = nextPos
		case '(':
			parenDepth++
			val.WriteByte(ch)
			i++
		case ')':
			parenDepth--
			val.WriteByte(ch)
			i++
		default:
			val.WriteByte(ch)
			i++
		}
	}
	w.value = val.String()
	return w, i, nil
}

func scanArrayLiteral(src string, start int, cur *shellStmt) (int, error) {
	n := len(src)
	i := start
	for i < n {
		if src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n' {
			i++
			continue
		}
		if src[i] == '\\' && i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n')) {
			if src[i+1] == '\r' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if src[i] == ')' {
			return i + 1, nil
		}
		if src[i] == ';' || src[i] == '&' || src[i] == '|' || src[i] == '(' || src[i] == '<' || src[i] == '>' {
			return 0, fmt.Errorf("unerwartetes Token %q in Array-Literal (...)", string(src[i]))
		}
		elemStart := i
		w, nextPos, err := parseShellWord(src, i)
		if err != nil {
			return 0, err
		}
		cur.cmdSubs = append(cur.cmdSubs, w.cmdSubs...)
		cur.arithExprs = append(cur.arithExprs, w.arithExprs...)
		cur.blockReasons = append(cur.blockReasons, w.blockReasons...)
		if w.hasANSI {
			cur.blockReasons = append(cur.blockReasons, "ANSI-C-Zeichenkette in Array-Literal ist im Modus enforce blockiert")
		}

		rawElem := src[elemStart:nextPos]
		if strings.HasPrefix(rawElem, "[") {
			if sub, afterBracket, ok := scanBalancedBracketSubscript(rawElem, 0); ok {
				rest := rawElem[afterBracket:]
				if strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "+=") {
					cur.arithExprs = append(cur.arithExprs, shellArithExpr{expr: sub, label: "Array-Subskript"})
					rhs := strings.TrimPrefix(strings.TrimPrefix(rest, "+"), "=")
					if reason := checkArithMutationStatic(rhs, "Array-Literal"); reason != "" {
						cur.blockReasons = append(cur.blockReasons, reason)
					}
					if _, wAfter, wOK := scanBalancedBracketSubscript(w.value, 0); wOK {
						wRest := strings.TrimPrefix(strings.TrimPrefix(w.value[wAfter:], "+"), "=")
						if wRest != "" && wRest != rhs {
							if reason := checkArithMutationStatic(wRest, "Array-Literal"); reason != "" {
								cur.blockReasons = append(cur.blockReasons, reason)
							}
						}
					}
					i = nextPos
					continue
				}
			}
		}
		if w.value != "" {
			if reason := checkArithMutationStatic(w.value, "Array-Literal"); reason != "" {
				cur.blockReasons = append(cur.blockReasons, reason)
			}
		}
		i = nextPos
	}
	return 0, errors.New("ungeschlossenes Array-Literal (...)")
}

func wordsEndWithKeyword(words []shellWord, kw string) bool {
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	return !last.anyQuoted && !last.isDynamic() && last.value == kw
}

func tryScanDoubleParenArith(src string, start int, allowSemicolon bool) (string, int, bool, error) {
	n := len(src)
	j := start + 2
	innerDepth := 0
	var dummyWord shellWord
	for j < n {
		switch src[j] {
		case '\\':
			if j+1 < n {
				j += 2
			} else {
				j++
			}
		case '\'':
			if innerDepth > 0 {
				end := strings.IndexByte(src[j+1:], '\'')
				if end < 0 {
					return "", 0, false, nil
				}
				j += end + 2
				continue
			}
			j++
		case '"':
			if innerDepth > 0 {
				j++
				closed := false
				for j < n {
					if src[j] == '\\' && j+1 < n {
						j += 2
						continue
					}
					if src[j] == '"' {
						j++
						closed = true
						break
					}
					j++
				}
				if !closed {
					return "", 0, false, nil
				}
				continue
			}
			j++
		case '$':
			if j+1 < n && src[j+1] == '(' {
				if j+2 < n && src[j+2] == '(' {
					endPos, err := scanArithExpansion(src, j+3)
					if err != nil {
						return "", 0, false, err
					}
					j = endPos
					continue
				}
				_, endPos, err := scanCmdSubParen(src, j+2)
				if err != nil {
					return "", 0, false, err
				}
				j = endPos
				continue
			}
			if j+1 < n && src[j+1] == '{' {
				endPos, err := scanBraceExpansion(src, j+2, &dummyWord)
				if err != nil {
					return "", 0, false, err
				}
				j = endPos
				continue
			}
			if j+1 < n && src[j+1] == '[' {
				endPos, err := scanLegacyArithExpansion(src, j+2)
				if err != nil {
					return "", 0, false, err
				}
				j = endPos
				continue
			}
			j++
		case '`':
			_, endPos, err := scanBacktick(src, j+1)
			if err != nil {
				return "", 0, false, err
			}
			j = endPos
		case ';':
			if !allowSemicolon && innerDepth == 0 {
				return "", 0, false, nil
			}
			j++
		case '(':
			innerDepth++
			j++
		case ')':
			if innerDepth > 0 {
				innerDepth--
				j++
				continue
			}
			if j+1 < n && src[j+1] == ')' {
				return src[start+2 : j], j + 2, true, nil
			}
			return "", 0, false, nil
		default:
			j++
		}
	}
	return "", 0, false, errors.New("ungeschlossener arithmetischer Ausdruck ((...))")
}
