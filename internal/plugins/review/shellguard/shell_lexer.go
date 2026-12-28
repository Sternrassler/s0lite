package shellguard

import (
	"errors"
	"fmt"
	"strings"
)

type pendingHeredoc struct {
	delim     string
	stripTabs bool
	quoted    bool
	stmtIdx   int
}

type shellStmtLexer struct {
	src               string
	i                 int
	stmts             []shellStmt
	cur               shellStmt
	pending           []pendingHeredoc
	expectRedirTarget bool
	expectHereString  bool
	inSubshellDepth   int
	inBraceGroup      bool
	lastWordEnd       int
}

func parseShellStatements(src string) ([]shellStmt, error) {
	l := shellStmtLexer{src: src, lastWordEnd: -1}
	return l.parse()
}

func (l *shellStmtLexer) hasCurContent() bool {
	c := &l.cur
	return len(c.words) > 0 || len(c.cmdSubs) > 0 || len(c.arithExprs) > 0 ||
		len(c.blockReasons) > 0 || len(c.condExprs) > 0 || len(c.heredocBodies) > 0 ||
		len(c.hereStrings) > 0 || c.hasInputRedir
}

func (l *shellStmtLexer) flushStmt(sep string) {
	if sep == "&" || l.hasCurContent() || l.cur.hasSubshell || l.cur.hasCompound {
		l.cur.sepAfter = sep
		l.stmts = append(l.stmts, l.cur)
	}
	nextPipe := sep == "|" || sep == "|&"
	l.cur = shellStmt{
		pipeFromPrev: nextPipe,
		hasSubshell:  l.inSubshellDepth > 0,
		hasCompound:  l.inBraceGroup,
	}
	l.expectRedirTarget = false
	l.expectHereString = false
	l.lastWordEnd = -1
}

func (l *shellStmtLexer) parse() ([]shellStmt, error) {
	n := len(l.src)
	for l.i < n {
		if l.skipTrivial() {
			continue
		}
		if l.src[l.i] == '\n' {
			if err := l.consumeNewlineAndHeredocs(); err != nil {
				return nil, err
			}
			continue
		}
		if handled, err := l.tryTwoCharOp(); err != nil {
			return nil, err
		} else if handled {
			continue
		}
		if handled, err := l.tryDoubleParenArith(); err != nil {
			return nil, err
		} else if handled {
			continue
		}
		if handled, err := l.trySingleCharOp(); err != nil {
			return nil, err
		} else if handled {
			continue
		}
		if l.skipNumericFDRedirPrefix() {
			continue
		}
		if err := l.consumeWord(); err != nil {
			return nil, err
		}
	}

	if l.hasCurContent() {
		l.stmts = append(l.stmts, l.cur)
	}
	if len(l.pending) > 0 {
		return nil, fmt.Errorf("ungeschlossenes Heredoc (%q)", l.pending[0].delim)
	}
	return l.stmts, nil
}

func (l *shellStmtLexer) skipTrivial() bool {
	n := len(l.src)
	ch := l.src[l.i]
	// Whitespace (außer \n).
	if ch == ' ' || ch == '\t' || ch == '\r' {
		l.i++
		return true
	}
	// Zeilenfortsetzung \<newline>.
	if ch == '\\' && l.i+1 < n && (l.src[l.i+1] == '\n' || (l.src[l.i+1] == '\r' && l.i+2 < n && l.src[l.i+2] == '\n')) {
		if l.src[l.i+1] == '\r' {
			l.i += 3
		} else {
			l.i += 2
		}
		return true
	}
	// Kommentar am Wortanfang.
	if ch == '#' {
		for l.i < n && l.src[l.i] != '\n' {
			l.i++
		}
		return true
	}
	return false
}

func (l *shellStmtLexer) consumeNewlineAndHeredocs() error {
	l.flushStmt("\n")
	l.i++
	for _, hd := range l.pending {
		nextPos, body, err := readHeredocBody(l.src, l.i, hd.delim, hd.stripTabs)
		if err != nil {
			return err
		}
		l.i = nextPos
		if hd.stmtIdx >= 0 && hd.stmtIdx < len(l.stmts) {
			l.stmts[hd.stmtIdx].heredocBodies = append(l.stmts[hd.stmtIdx].heredocBodies, body)
			if !hd.quoted {
				subWord, hdErr := scanUnquotedHeredoc(body)
				if hdErr != nil {
					return hdErr
				}
				l.stmts[hd.stmtIdx].cmdSubs = append(l.stmts[hd.stmtIdx].cmdSubs, subWord.cmdSubs...)
				l.stmts[hd.stmtIdx].arithExprs = append(l.stmts[hd.stmtIdx].arithExprs, subWord.arithExprs...)
				l.stmts[hd.stmtIdx].blockReasons = append(l.stmts[hd.stmtIdx].blockReasons, subWord.blockReasons...)
			}
		}
	}
	l.pending = nil
	return nil
}

func (l *shellStmtLexer) tryTwoCharOp() (bool, error) {
	n := len(l.src)
	if l.i+1 >= n {
		return false, nil
	}
	two := l.src[l.i : l.i+2]
	switch two {
	case "&&", "||", "|&":
		l.flushStmt(two)
		l.i += 2
		return true, nil
	case ";;":
		l.flushStmt(";")
		l.i += 2
		return true, nil
	case "&>", "<<":
		return true, l.consumeHeredocOrAmpRedir(two)
	case ">>", "<>", ">&", "<&":
		if two == "<>" || two == "<&" {
			l.cur.hasInputRedir = true
			l.cur.hasFileInputRedir = true
		}
		l.i += 2
		if (two == ">&" || two == "<&") && l.i < n && (l.src[l.i] == '-' || (l.src[l.i] >= '0' && l.src[l.i] <= '9')) {
			for l.i < n && (l.src[l.i] == '-' || (l.src[l.i] >= '0' && l.src[l.i] <= '9')) {
				l.i++
			}
			return true, nil
		}
		l.expectRedirTarget = true
		return true, nil
	}
	return false, nil
}

func (l *shellStmtLexer) consumeHeredocOrAmpRedir(two string) error {
	n := len(l.src)
	if two == "<<" {
		if l.i+2 < n && l.src[l.i+2] == '<' {
			// Here-String <<<
			l.cur.hasInputRedir = true
			l.i += 3
			l.expectRedirTarget = true
			l.expectHereString = true
			return nil
		}
		l.cur.hasInputRedir = true
		nextPos, hdDelim, hdStrip, hdQuoted, err := parseHeredocSpec(l.src, l.i+2)
		if err != nil {
			return err
		}
		if hdDelim != "" {
			l.pending = append(l.pending, pendingHeredoc{
				delim:     hdDelim,
				stripTabs: hdStrip,
				quoted:    hdQuoted,
				stmtIdx:   len(l.stmts),
			})
		}
		l.i = nextPos
		return nil
	}
	if l.i+2 < n && l.src[l.i+2] == '>' {
		l.i += 3
	} else {
		l.i += 2
	}
	l.expectRedirTarget = true
	return nil
}

func (l *shellStmtLexer) tryDoubleParenArith() (bool, error) {
	if l.src[l.i] != '(' || l.i+1 >= len(l.src) || l.src[l.i+1] != '(' {
		return false, nil
	}
	isForArith := wordsEndWithKeyword(l.cur.words, "for") ||
		(len(l.cur.words) == 0 && len(l.stmts) > 0 && l.stmts[len(l.stmts)-1].sepAfter == "\n" && wordsEndWithKeyword(l.stmts[len(l.stmts)-1].words, "for"))
	arithExpr, nextPos, ok, arithErr := tryScanDoubleParenArith(l.src, l.i, isForArith)
	if arithErr != nil {
		return false, arithErr
	}
	if !ok {
		return false, nil
	}
	label := "((...))"
	if isForArith {
		label = "for ((...))"
	}
	l.cur.arithExprs = append(l.cur.arithExprs, shellArithExpr{expr: arithExpr, label: label})
	l.cur.hasCompound = true
	l.i = nextPos
	return true, nil
}

func (l *shellStmtLexer) trySingleCharOp() (bool, error) {
	n := len(l.src)
	switch l.src[l.i] {
	case ';', '|', '&':
		l.flushStmt(l.src[l.i : l.i+1])
		l.i++
		return true, nil
	case '(':
		if l.lastWordEnd == l.i && len(l.cur.words) > 0 {
			prev := l.cur.words[len(l.cur.words)-1]
			if prev.isEnvAssign && prev.envRHS == "" && strings.HasSuffix(prev.value, "=") {
				nextPos, arrErr := scanArrayLiteral(l.src, l.i+1, &l.cur)
				if arrErr != nil {
					return false, arrErr
				}
				l.i = nextPos
				l.lastWordEnd = -1
				return true, nil
			}
		}
		l.inSubshellDepth++
		l.cur.hasSubshell = true
		l.flushStmt("(")
		l.i++
		return true, nil
	case ')':
		l.flushStmt(")")
		if l.inSubshellDepth > 0 {
			l.inSubshellDepth--
		}
		l.cur.hasSubshell = l.inSubshellDepth > 0
		l.i++
		return true, nil
	case '>', '<':
		if l.src[l.i] == '<' {
			l.cur.hasInputRedir = true
			l.cur.hasFileInputRedir = true
		}
		if l.src[l.i] == '>' && l.i+1 < n && l.src[l.i+1] == '|' {
			l.i += 2
		} else {
			l.i++
		}
		l.expectRedirTarget = true
		return true, nil
	}
	return false, nil
}

func (l *shellStmtLexer) skipNumericFDRedirPrefix() bool {
	n := len(l.src)
	if l.src[l.i] < '0' || l.src[l.i] > '9' {
		return false
	}
	j := l.i
	for j < n && l.src[j] >= '0' && l.src[j] <= '9' {
		j++
	}
	if j < n && (l.src[j] == '>' || l.src[j] == '<') {
		l.i = j
		return true
	}
	return false
}

func (l *shellStmtLexer) consumeWord() error {
	w, nextPos, err := parseShellWord(l.src, l.i)
	if err != nil {
		return err
	}
	l.i = nextPos
	if !w.anyQuoted && !w.isDynamic() && w.value == "{" {
		l.inBraceGroup = true
		l.cur.hasCompound = true
	}
	if !w.anyQuoted && !w.isDynamic() && w.value == "}" {
		l.inBraceGroup = false
	}

	if l.expectRedirTarget {
		l.expectRedirTarget = false
		if l.expectHereString {
			l.expectHereString = false
			l.cur.hereStrings = append(l.cur.hereStrings, w)
		}
		l.lastWordEnd = -1
		l.cur.cmdSubs = append(l.cur.cmdSubs, w.cmdSubs...)
		l.cur.arithExprs = append(l.cur.arithExprs, w.arithExprs...)
		l.cur.blockReasons = append(l.cur.blockReasons, w.blockReasons...)
		return nil
	}
	if !w.anyQuoted && !w.isDynamic() && w.value == "[[" && isDoubleBracketCommandStart(l.cur.words) {
		condWords, condEnd, condErr := scanDoubleBracketCond(l.src, l.i)
		if condErr != nil {
			return condErr
		}
		l.cur.hasCompound = true
		l.cur.words = append(l.cur.words, w)
		for _, cw := range condWords {
			l.cur.cmdSubs = append(l.cur.cmdSubs, cw.cmdSubs...)
			l.cur.arithExprs = append(l.cur.arithExprs, cw.arithExprs...)
			l.cur.blockReasons = append(l.cur.blockReasons, cw.blockReasons...)
		}
		l.cur.condExprs = append(l.cur.condExprs, condWords)
		l.i = condEnd
		l.lastWordEnd = -1
		return nil
	}
	l.cur.words = append(l.cur.words, w)
	l.lastWordEnd = l.i
	return nil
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
			nextPos, err := scanRegexDoubleQuoted(src, i+1, &w, &val)
			if err != nil {
				return w, 0, err
			}
			i = nextPos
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

func scanRegexDoubleQuoted(src string, start int, w *shellWord, val *strings.Builder) (int, error) {
	n := len(src)
	i := start
	for i < n {
		dc := src[i]
		if dc == '"' {
			return i + 1, nil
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
			nextPos, consumed, err := consumeDollarInWord(src, i, w, val)
			if err != nil {
				return 0, err
			}
			if consumed {
				i = nextPos
				continue
			}
		}
		if dc == '`' {
			inner, nextPos, err := scanBacktick(src, i+1)
			if err != nil {
				return 0, err
			}
			w.hasCmdSub = true
			w.cmdSubs = append(w.cmdSubs, inner)
			i = nextPos
			continue
		}
		val.WriteByte(dc)
		i++
	}
	return 0, errors.New("ungeschlossenes doppeltes Anführungszeichen in [[ ... ]]")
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
		if tryScanArraySubscriptElem(rawElem, w.value, cur) {
			i = nextPos
			continue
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

func tryScanArraySubscriptElem(rawElem, wordVal string, cur *shellStmt) bool {
	if !strings.HasPrefix(rawElem, "[") {
		return false
	}
	sub, afterBracket, ok := scanBalancedBracketSubscript(rawElem, 0)
	if !ok {
		return false
	}
	rest := rawElem[afterBracket:]
	if !strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "+=") {
		return false
	}
	cur.arithExprs = append(cur.arithExprs, shellArithExpr{expr: sub, label: "Array-Subskript"})
	rhs := strings.TrimPrefix(strings.TrimPrefix(rest, "+"), "=")
	if reason := checkArithMutationStatic(rhs, "Array-Literal"); reason != "" {
		cur.blockReasons = append(cur.blockReasons, reason)
	}
	_, wAfter, wOK := scanBalancedBracketSubscript(wordVal, 0)
	if !wOK {
		return true
	}
	wRest := strings.TrimPrefix(strings.TrimPrefix(wordVal[wAfter:], "+"), "=")
	if wRest != "" && wRest != rhs {
		if reason := checkArithMutationStatic(wRest, "Array-Literal"); reason != "" {
			cur.blockReasons = append(cur.blockReasons, reason)
		}
	}
	return true
}

func wordsEndWithKeyword(words []shellWord, kw string) bool {
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	return !last.anyQuoted && !last.isDynamic() && last.value == kw
}

func skipDoubleQuotedLiteral(src string, start int) (int, bool) {
	n := len(src)
	j := start + 1
	for j < n {
		if src[j] == '\\' && j+1 < n {
			j += 2
			continue
		}
		if src[j] == '"' {
			return j + 1, true
		}
		j++
	}
	return 0, false
}

func scanArithDollarExpansion(src string, j int, dummyWord *shellWord) (int, error) {
	n := len(src)
	if j+1 >= n {
		return j + 1, nil
	}
	switch src[j+1] {
	case '(':
		if j+2 < n && src[j+2] == '(' {
			return scanArithExpansion(src, j+3)
		}
		_, endPos, err := scanCmdSubParen(src, j+2)
		return endPos, err
	case '{':
		return scanBraceExpansion(src, j+2, dummyWord)
	case '[':
		return scanLegacyArithExpansion(src, j+2)
	default:
		return j + 1, nil
	}
}

func tryScanDoubleParenArith(src string, start int, allowSemicolon bool) (string, int, bool, error) {
	n := len(src)
	j := start + 2
	innerDepth := 0
	var dummyWord shellWord
	for j < n {
		switch src[j] {
		case '\\':
			j = min(j+2, n)
		case '\'':
			if innerDepth == 0 {
				j++
				continue
			}
			end := strings.IndexByte(src[j+1:], '\'')
			if end < 0 {
				return "", 0, false, nil
			}
			j += end + 2
		case '"':
			if innerDepth == 0 {
				j++
				continue
			}
			next, closed := skipDoubleQuotedLiteral(src, j)
			if !closed {
				return "", 0, false, nil
			}
			j = next
		case '$':
			next, err := scanArithDollarExpansion(src, j, &dummyWord)
			if err != nil {
				return "", 0, false, err
			}
			j = next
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
