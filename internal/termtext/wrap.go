package termtext

import (
	"strings"
	"unicode/utf8"
)

// Span beschreibt eine umgebrochene visuelle Zeile inklusive ihrer globalen Rune-Grenzen.
type Span struct {
	Text      string
	RuneStart int
	RuneEnd   int
}

type lineWrapState struct {
	logical       string
	segStartByte  int
	segStartRune  int
	lastSpaceByte int
	lastSpaceRune int
	curWidth      int
	runeIdx       int
}

// WrapSpans bricht text an Wortgrenzen (Leerzeichen) auf höchstens width sichtbare Spalten
// um und liefert neben den Teilstrings die globalen Rune-Offsets für Cursor-Navigation.
func WrapSpans(text string, width int) []Span {
	if width <= 0 {
		width = 1
	}
	logicalLines := strings.Split(text, "\n")
	out := make([]Span, 0, len(logicalLines))
	globalRune := 0

	for li, logical := range logicalLines {
		logicalRuneLen := utf8.RuneCountInString(logical)
		if logical == "" {
			out = append(out, Span{Text: "", RuneStart: globalRune, RuneEnd: globalRune})
		} else {
			out = wrapLogicalLine(out, logical, width, globalRune, logicalRuneLen)
		}
		globalRune += logicalRuneLen
		if li < len(logicalLines)-1 {
			globalRune++
		}
	}

	if len(out) == 0 {
		out = append(out, Span{})
	}
	return out
}

func wrapLogicalLine(out []Span, logical string, width, globalRune, logicalRuneLen int) []Span {
	st := lineWrapState{
		logical:       logical,
		segStartRune:  globalRune,
		lastSpaceByte: -1,
		lastSpaceRune: -1,
		runeIdx:       globalRune,
	}

	for i := 0; i < len(logical); {
		if logical[i] == 0x1b {
			end, _, _ := SkipEscapeSequence(logical, i)
			skippedRunes := utf8.RuneCountInString(logical[i:end])
			// Hinweis: Escape-Sequenzen zählen im Box-Buffer nicht als sichtbare Spalten;
			// in wrapWithSpans wurden Escape-Bytes übersprungen ohne runeIdx zu erhöhen.
			_ = skippedRunes
			i = end
			continue
		}
		if logical[i] == 0xc2 && i+1 < len(logical) && logical[i+1] >= 0x80 && logical[i+1] <= 0x9f {
			i = SkipC1Sequence(logical, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(logical[i:])
		rw := max(RuneDisplayWidth(r), 0)

		if st.curWidth+rw > width && st.curWidth > 0 {
			var consumed bool
			out, consumed = st.breakAtOverflow(out, i, size, r, rw, width)
			if consumed {
				i += size
				continue
			}
		}

		if r == ' ' {
			st.lastSpaceByte = i
			st.lastSpaceRune = st.runeIdx
		}
		st.curWidth += rw
		st.runeIdx++
		i += size
	}

	if st.segStartByte <= len(logical) {
		out = append(out, Span{
			Text:      logical[st.segStartByte:],
			RuneStart: st.segStartRune,
			RuneEnd:   globalRune + logicalRuneLen,
		})
	}
	return out
}

func (st *lineWrapState) breakAtOverflow(out []Span, i, size int, r rune, rw, width int) ([]Span, bool) {
	if r == ' ' && st.lastSpaceByte < st.segStartByte {
		out = append(out, Span{
			Text:      st.logical[st.segStartByte:i],
			RuneStart: st.segStartRune,
			RuneEnd:   st.runeIdx,
		})
		if i+size < len(st.logical) {
			st.segStartByte = i + size
			st.segStartRune = st.runeIdx + 1
			st.curWidth = 0
			st.lastSpaceByte = -1
			st.lastSpaceRune = -1
			st.runeIdx++
			return out, true
		}
		st.segStartByte = i
		st.segStartRune = st.runeIdx
		st.curWidth = rw
		st.lastSpaceByte = i
		st.lastSpaceRune = st.runeIdx
		st.runeIdx++
		return out, true
	}

	if st.lastSpaceByte >= st.segStartByte {
		out = append(out, Span{
			Text:      st.logical[st.segStartByte:st.lastSpaceByte],
			RuneStart: st.segStartRune,
			RuneEnd:   st.lastSpaceRune,
		})
		st.segStartByte = st.lastSpaceByte + 1
		st.segStartRune = st.lastSpaceRune + 1
		st.lastSpaceByte = -1
		st.lastSpaceRune = -1
		st.curWidth = Cells(st.logical[st.segStartByte:i])
		if st.curWidth+rw > width && st.curWidth > 0 {
			out = append(out, Span{
				Text:      st.logical[st.segStartByte:i],
				RuneStart: st.segStartRune,
				RuneEnd:   st.runeIdx,
			})
			st.segStartByte = i
			st.segStartRune = st.runeIdx
			st.curWidth = 0
		}
		return out, false
	}

	out = append(out, Span{
		Text:      st.logical[st.segStartByte:i],
		RuneStart: st.segStartRune,
		RuneEnd:   st.runeIdx,
	})
	st.segStartByte = i
	st.segStartRune = st.runeIdx
	st.curWidth = 0
	return out, false
}

// WrapText bricht text an Wortgrenzen (Leerzeichen) auf höchstens width sichtbare Spalten um.
func WrapText(text string, width int) []string {
	spans := WrapSpans(text, width)
	lines := make([]string, len(spans))
	for i, sp := range spans {
		lines[i] = sp.Text
	}
	return lines
}
