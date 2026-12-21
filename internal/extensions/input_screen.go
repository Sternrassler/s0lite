package extensions

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

type Screen struct {
	writeSerMu          sync.Mutex
	mu                  sync.Mutex
	out                 io.Writer
	drawnLines          int
	colDirty            bool
	partialLine         string
	boxSeparatedPartial bool
	trace               []string
	onRedraw            func()
	onLayout            func(text, mark string) string
	markState           int
	markPending         string
	markName            strings.Builder
	markBody            strings.Builder
}

type screenSegment struct {
	marked bool
	mark   string
	text   string
}

// NewScreen erzeugt einen Screen-Wrapper um out.
func NewScreen(out io.Writer) *Screen {
	if out == nil {
		out = io.Discard
	}
	return &Screen{out: out}
}

// Unwrap liefert den zugrundeliegenden Writer (damit UI.StdoutFile das *os.File findet).
func (s *Screen) Unwrap() io.Writer {
	if s == nil {
		return nil
	}
	return s.out
}

// SetTrace hinterlegt eine ausgeführte Slash-Command-Box bis zur ersten Ausgabe.
func (s *Screen) SetTrace(lines []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if len(lines) == 0 {
		s.trace = nil
	} else {
		s.trace = append([]string(nil), lines...)
	}
	s.mu.Unlock()
}

// DiscardTrace verwirft einen noch nicht ausgegebenen Slash-Command-Trace.
func (s *Screen) DiscardTrace() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.trace = nil
	s.mu.Unlock()
}

// HasTrace meldet, ob aktuell ein Trace aussteht.
func (s *Screen) HasTrace() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	has := len(s.trace) > 0
	s.mu.Unlock()
	return has
}

func (s *Screen) flushTraceLocked() {
	if len(s.trace) == 0 {
		return
	}
	var buf strings.Builder
	if s.colDirty {
		buf.WriteString("\r\n")
		s.colDirty = false
	}
	s.partialLine = ""
	s.boxSeparatedPartial = false
	for _, line := range s.trace {
		buf.WriteString(line)
		buf.WriteString("\x1b[K\r\n")
	}
	s.trace = nil
	_, _ = io.WriteString(s.out, buf.String())
}

func (s *Screen) eraseDrawnLocked() {
	if s.drawnLines <= 0 {
		return
	}
	var buf strings.Builder
	if s.drawnLines > 1 {
		fmt.Fprintf(&buf, "\r\x1b[%dA\x1b[J", s.drawnLines-1)
	} else {
		buf.WriteString("\r\x1b[J")
	}
	if !isDumbTerm() {
		buf.WriteString("\x1b[?25h")
	}
	_, _ = io.WriteString(s.out, buf.String())
	s.drawnLines = 0
}

func (s *Screen) advanceWriteStateLocked(written []byte) {
	str := string(written)
	for i := 0; i < len(str); {
		if str[i] == 0x1b {
			i = scanEscape(str, i)
			continue
		}
		if str[i] == 0xc2 && i+1 < len(str) && str[i+1] >= 0x80 && str[i+1] <= 0x9f {
			i = scanC1(str, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(str[i:])
		if r == '\n' {
			s.colDirty = false
			s.partialLine = ""
			s.boxSeparatedPartial = false
			i += size
			continue
		}
		if (r < 0x20 && r != '\t') || r == 0x7f {
			i += size
			continue
		}
		s.colDirty = true
		i += size
	}
	if s.colDirty {
		if idx := strings.LastIndexByte(str, '\n'); idx >= 0 {
			s.partialLine = str[idx+1:]
		} else {
			s.partialLine += str
		}
		const maxPartialLineBytes = 16384
		if len(s.partialLine) > maxPartialLineBytes {
			s.partialLine = s.partialLine[len(s.partialLine)-maxPartialLineBytes:]
		}
	} else {
		s.partialLine = ""
	}
}

func trailingPrefixLen(s string, target string) int {
	maxLen := min(len(s), len(target)-1)
	for n := maxLen; n > 0; n-- {
		if strings.HasSuffix(s, target[:n]) {
			return n
		}
	}
	return 0
}

func (s *Screen) parseMarkedSegmentsLocked(chunk string) []screenSegment {
	data := s.markPending + chunk
	s.markPending = ""
	var segs []screenSegment

	for len(data) > 0 {
		switch s.markState {
		case 0:
			idx := strings.Index(data, "\x1b_")
			if idx < 0 {
				if strings.HasSuffix(data, "\x1b") {
					if len(data) > 1 {
						segs = append(segs, screenSegment{text: data[:len(data)-1]})
					}
					s.markPending = "\x1b"
				} else {
					segs = append(segs, screenSegment{text: data})
				}
				return segs
			}
			if idx > 0 {
				segs = append(segs, screenSegment{text: data[:idx]})
			}
			data = data[idx+2:]
			s.markName.Reset()
			s.markBody.Reset()
			s.markState = 1

		case 1:
			end := strings.Index(data, "\x1b\\")
			if end < 0 {
				if strings.HasSuffix(data, "\x1b") {
					s.markName.WriteString(data[:len(data)-1])
					s.markPending = "\x1b"
				} else {
					s.markName.WriteString(data)
				}
				return segs
			}
			s.markName.WriteString(data[:end])
			data = data[end+2:]
			if s.markName.Len() == 0 {
				// Eigenständige CutSequence ohne Mark-Namen unverändert durchreichen.
				segs = append(segs, screenSegment{text: CutSequence})
				s.markState = 0
			} else {
				s.markState = 2
			}

		case 2:
			end := strings.Index(data, CutSequence)
			if end < 0 {
				if keep := trailingPrefixLen(data, CutSequence); keep > 0 {
					s.markBody.WriteString(data[:len(data)-keep])
					s.markPending = data[len(data)-keep:]
				} else {
					s.markBody.WriteString(data)
				}
				return segs
			}
			s.markBody.WriteString(data[:end])
			segs = append(segs, screenSegment{
				marked: true,
				mark:   s.markName.String(),
				text:   s.markBody.String(),
			})
			s.markName.Reset()
			s.markBody.Reset()
			s.markState = 0
			data = data[end+len(CutSequence):]
		}
	}
	return segs
}

func (s *Screen) prepareWriteLocked(hasOutput bool) (wasDrawn bool, err error) {
	s.flushTraceLocked()
	wasDrawn = s.drawnLines > 0
	if wasDrawn {
		s.eraseDrawnLocked()
	}
	if s.boxSeparatedPartial && s.partialLine != "" && hasOutput {
		if _, err := io.WriteString(s.out, "\x1b[1A\r\x1b[J"+s.partialLine); err != nil {
			return wasDrawn, err
		}
		s.boxSeparatedPartial = false
		s.colDirty = true
	}
	return wasDrawn, nil
}

// Write implementiert io.Writer für UI.Stdout, flusht ausstehende Traces und hält eine
// aktuell angezeigte Eingabebox sauber unterhalb neuer Scrollback-Ausgaben.
func (s *Screen) Write(p []byte) (int, error) {
	if s == nil {
		return len(p), nil
	}
	s.writeSerMu.Lock()
	defer s.writeSerMu.Unlock()

	s.mu.Lock()
	if bytesContainsClear(p) {
		s.trace = nil
		s.drawnLines = 0
		s.colDirty = false
		s.partialLine = ""
		s.boxSeparatedPartial = false
		s.markState = 0
		s.markPending = ""
		s.markName.Reset()
		s.markBody.Reset()
		n, err := s.out.Write(p)
		s.mu.Unlock()
		return n, err
	}

	layoutFn := s.onLayout
	hasMarkActivity := s.markState != 0 || s.markPending != "" || bytes.Contains(p, []byte("\x1b_"))
	if layoutFn != nil && hasMarkActivity {
		segs := s.parseMarkedSegmentsLocked(string(p))
		s.mu.Unlock()

		for idx := range segs {
			if segs[idx].marked {
				segs[idx].text = layoutFn(segs[idx].text, segs[idx].mark)
			}
		}

		s.mu.Lock()
		wasDrawn, err := s.prepareWriteLocked(len(segs) > 0)
		if err != nil {
			s.mu.Unlock()
			return 0, err
		}
		for _, seg := range segs {
			if seg.text == "" {
				continue
			}
			b := []byte(seg.text)
			n, err := s.out.Write(b)
			if n > 0 {
				s.advanceWriteStateLocked(b[:n])
			}
			if err != nil {
				s.mu.Unlock()
				return 0, err
			}
		}
		redraw := s.onRedraw
		s.mu.Unlock()
		if wasDrawn && redraw != nil {
			redraw()
		}
		return len(p), nil
	}

	wasDrawn, err := s.prepareWriteLocked(len(p) > 0)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	n, err := s.out.Write(p)
	if n > 0 {
		s.advanceWriteStateLocked(p[:n])
	}
	redraw := s.onRedraw
	s.mu.Unlock()
	if wasDrawn && redraw != nil {
		redraw()
	}
	return n, err
}

// WriteRaw schreibt eine Terminal-Steuersequenz threadsicher direkt an den zugrundeliegenden Writer.
func (s *Screen) WriteRaw(seq string) {
	if s == nil || seq == "" {
		return
	}
	s.mu.Lock()
	_, _ = io.WriteString(s.out, seq)
	s.mu.Unlock()
}

// DrawnLines liefert die Anzahl zuletzt gezeichneter Box-Zeilen.
func (s *Screen) DrawnLines() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := s.drawnLines
	s.mu.Unlock()
	return n
}

func bytesContainsClear(p []byte) bool {
	return strings.Contains(string(p), "\x1b[2J")
}

// Draw zeichnet lines flickerfrei (Scrollback-only mit EL \x1b[K je Zeile).
// Bei final == false bleibt der echte Cursor versteckt in Spalte 1 der letzten Zeile;
// bei final == true wird die fertige Box in den Scrollback abgeschlossen und der Cursor wieder gezeigt.
func (s *Screen) Draw(lines []string, final bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(lines) == 0 && final {
		s.eraseDrawnLocked()
		return
	}

	var buf strings.Builder
	if s.drawnLines > 1 {
		fmt.Fprintf(&buf, "\r\x1b[%dA", s.drawnLines-1)
	} else if s.drawnLines == 1 {
		buf.WriteByte('\r')
	} else if s.colDirty {
		buf.WriteString("\r\n")
		s.colDirty = false
		if !final && s.partialLine != "" {
			s.boxSeparatedPartial = true
		}
	}

	for i, line := range lines {
		buf.WriteString(line)
		buf.WriteString("\x1b[K")
		if i < len(lines)-1 {
			buf.WriteString("\r\n")
		}
	}

	if s.drawnLines > len(lines) {
		buf.WriteString("\x1b[J")
	}

	if final {
		buf.WriteString("\r\n")
		if !isDumbTerm() {
			buf.WriteString("\x1b[?25h")
		}
		s.drawnLines = 0
		s.partialLine = ""
		s.boxSeparatedPartial = false
	} else {
		buf.WriteByte('\r')
		if !isDumbTerm() {
			buf.WriteString("\x1b[?25l")
		}
		s.drawnLines = len(lines)
	}

	_, _ = io.WriteString(s.out, buf.String())
}

// Clear entfernt die aktuell gezeichnete Box vollständig ohne Scrollback-Spur.
func (s *Screen) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eraseDrawnLocked()
}

type stderrTraceWriter struct {
	screen *Screen
	errOut io.Writer
}

func (w *stderrTraceWriter) Write(p []byte) (int, error) {
	if w.screen != nil {
		w.screen.mu.Lock()
		w.screen.flushTraceLocked()
		w.screen.mu.Unlock()
	}
	return w.errOut.Write(p)
}

// InputExtension verwaltet Raw-Mode-Eingabebox, Screen-Wrapper, Resize-Handling,
// History, Completions, Slots und universelle Dialoge.
