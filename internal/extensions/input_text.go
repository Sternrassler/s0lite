package extensions

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// MENU_ROWS begrenzt die maximale Zeilenanzahl des Slash-/Auswahlmenüs.
	MENU_ROWS = 20
	// MenuRows ist der Go-konforme Alias für MENU_ROWS.
	MenuRows = MENU_ROWS
	// MaxUndo begrenzt die Undo-/Redo-Historie pro Box.
	MaxUndo = 100
	// SETTLE ist die Entprellzeit für SIGWINCH-Resize-Ereignisse.
	SETTLE = 100 * time.Millisecond
	// Settle ist der Go-konforme Alias für SETTLE.
	Settle = SETTLE
	// CutSequence markiert das Ende eines markierten Segments bzw. den Textanker für Cut.
	CutSequence = "\x1b_\x1b\\"
	// termRawEnableSeq aktiviert Bracketed Paste, xterm modifyOtherKeys und kitty-Tastaturprotokoll.
	termRawEnableSeq = "\x1b[?2004h\x1b[>4;1m\x1b[>1u"
	// termRawDisableSeq setzt kitty-Tastaturprotokoll, modifyOtherKeys, Bracketed Paste und Cursor zurück.
	termRawDisableSeq = "\x1b[<u\x1b[>4;0m\x1b[?2004l\x1b[?25h"
)

// ErrDialogCancelled wird zurückgegeben, wenn ein interaktiver Dialog per Esc/Ctrl+C/Ctrl+D abgebrochen wurde.
var ErrDialogCancelled = errors.New("Dialog abgebrochen")

// Mark umschließt einen Markernamen als APC-Sequenz.
func Mark(name string) string {
	return "\x1b_" + name + "\x1b\\"
}

// KeyEvent beschreibt eine geparste Tastatur- oder Paste-Eingabe.
type KeyEvent struct {
	Name   string
	Rune   rune
	Text   string
	Raw    string
	Repeat bool
}

// KeyHandler verarbeitet ein KeyEvent auf einer Box und meldet per Rückgabewert, ob es konsumiert wurde.
type KeyHandler func(ctx context.Context, box *Box, key KeyEvent) bool

var (
	keysMu sync.RWMutex
	// KEYS hält global registrierte erweiterbare Key-Handler nach Tastennamen.
	KEYS = map[string]KeyHandler{}
)

// On registriert einen globalen Key-Handler in KEYS.
func On(keyName string, handler KeyHandler) {
	name := strings.ToLower(strings.TrimSpace(keyName))
	if name == "" || handler == nil {
		return
	}
	keysMu.Lock()
	KEYS[name] = handler
	keysMu.Unlock()
}

func getGlobalKeyHandler(keyName string) KeyHandler {
	keysMu.RLock()
	fn := KEYS[strings.ToLower(strings.TrimSpace(keyName))]
	keysMu.RUnlock()
	return fn
}

func scanEscape(s string, start int) int {
	if start+1 >= len(s) {
		return len(s)
	}
	switch s[start+1] {
	case '[':
		i := start + 2
		for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
			i++
		}
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
			return i + 1
		}
		return i
	case ']':
		for i := start + 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c {
				return i + 2
			}
		}
		return len(s)
	case '_':
		depth := 1
		for i := start + 2; i < len(s); {
			if s[i] == 0x1b && i+1 < len(s) {
				if s[i+1] == '_' {
					depth++
					i += 2
					continue
				}
				if s[i+1] == '\\' {
					depth--
					i += 2
					if depth == 0 {
						return i
					}
					continue
				}
			}
			if s[i] == 0xc2 && i+1 < len(s) {
				if s[i+1] == 0x9f {
					depth++
					i += 2
					continue
				}
				if s[i+1] == 0x9c {
					depth--
					i += 2
					if depth == 0 {
						return i
					}
					continue
				}
			}
			i++
		}
		return len(s)
	case 'P', 'X', '^':
		for i := start + 2; i < len(s); i++ {
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c {
				return i + 2
			}
		}
		return len(s)
	default:
		j := start + 1
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
			return j + 1
		}
		return start + 2
	}
}

func scanC1(s string, start int) int {
	if start+1 >= len(s) {
		return len(s)
	}
	switch s[start+1] {
	case 0x9b:
		i := start + 2
		for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
			i++
		}
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
			return i + 1
		}
		return i
	case 0x9d:
		for i := start + 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c {
				return i + 2
			}
		}
		return len(s)
	case 0x9f:
		depth := 1
		for i := start + 2; i < len(s); {
			if s[i] == 0xc2 && i+1 < len(s) {
				if s[i+1] == 0x9f {
					depth++
					i += 2
					continue
				}
				if s[i+1] == 0x9c {
					depth--
					i += 2
					if depth == 0 {
						return i
					}
					continue
				}
			}
			i++
		}
		return len(s)
	case 0x90, 0x98, 0x9e:
		for i := start + 2; i < len(s); i++ {
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			if s[i] == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c {
				return i + 2
			}
		}
		return len(s)
	default:
		return start + 2
	}
}

// Cells misst die sichtbare Terminal-Spaltenbreite eines Texts
// (ANSI/Steuersequenzen = 0, CJK/Emoji = 2, Combining = 0, Backspace = -1).
func Cells(text string) int {
	w := 0
	for i := 0; i < len(text); {
		if text[i] == 0x1b {
			i = scanEscape(text, i)
			continue
		}
		if text[i] == 0xc2 && i+1 < len(text) && text[i+1] >= 0x80 && text[i+1] <= 0x9f {
			i = scanC1(text, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '\b' {
			w--
		} else {
			w += core.RuneDisplayWidth(r)
		}
		i += size
	}
	return w
}

func isSGRSeq(seq string) (isSGR bool, isReset bool) {
	if len(seq) >= 3 && seq[0] == 0x1b && seq[1] == '[' && seq[len(seq)-1] == 'm' {
		return true, seq == "\x1b[0m" || seq == "\x1b[m"
	}
	return false, false
}

// Cut kürzt line auf höchstens width sichtbare Spalten (mit "…"),
// erhält ANSI-Sequenzen sowie Text nach CutSequence (ui.Cut).
func Cut(line string, width int) string {
	if width <= 0 {
		return ""
	}
	head := line
	tail := ""
	if idx := strings.LastIndex(line, CutSequence); idx >= 0 {
		head = line[:idx]
		tail = line[idx:]
	}
	tailWidth := Cells(tail)
	if Cells(head)+tailWidth <= width {
		return line
	}
	avail := width - tailWidth
	if avail <= 0 {
		if strings.HasPrefix(tail, CutSequence) {
			return CutSequence + Cut(tail[len(CutSequence):], width)
		}
		return ""
	}
	if avail == 1 {
		return "…" + tail
	}

	limit := avail - 1
	var b strings.Builder
	b.Grow(len(head) + len(tail) + 8)
	taken := 0
	openSGR := false
	for i := 0; i < len(head); {
		if head[i] == 0x1b {
			end := scanEscape(head, i)
			seq := head[i:end]
			isSGR, isReset := isSGRSeq(seq)
			if taken >= limit && isSGR {
				break
			}
			b.WriteString(seq)
			if isSGR {
				openSGR = !isReset
			}
			i = end
			continue
		}
		if head[i] == 0xc2 && i+1 < len(head) && head[i+1] >= 0x80 && head[i+1] <= 0x9f {
			end := scanC1(head, i)
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(head[i:])
		rw := core.RuneDisplayWidth(r)
		if rw > 0 && taken+rw > limit {
			break
		}
		b.WriteString(head[i : i+size])
		taken += rw
		i += size
	}
	b.WriteString("…")
	if openSGR {
		b.WriteString("\x1b[0m")
	}
	b.WriteString(tail)
	return b.String()
}

type wrappedSpan struct {
	text      string
	runeStart int
	runeEnd   int
}

func wrapWithSpans(text string, width int) []wrappedSpan {
	if width <= 0 {
		width = 1
	}
	logicalLines := strings.Split(text, "\n")
	var out []wrappedSpan
	globalRune := 0

	for li, logical := range logicalLines {
		logicalRuneLen := utf8.RuneCountInString(logical)
		if logical == "" {
			out = append(out, wrappedSpan{
				text:      "",
				runeStart: globalRune,
				runeEnd:   globalRune,
			})
			if li < len(logicalLines)-1 {
				globalRune++
			}
			continue
		}

		segStartByte := 0
		segStartRune := globalRune
		lastSpaceByte := -1
		lastSpaceRune := -1
		curWidth := 0
		runeIdx := globalRune

		for i := 0; i < len(logical); {
			if logical[i] == 0x1b {
				i = scanEscape(logical, i)
				continue
			}
			if logical[i] == 0xc2 && i+1 < len(logical) && logical[i+1] >= 0x80 && logical[i+1] <= 0x9f {
				i = scanC1(logical, i)
				continue
			}
			r, size := utf8.DecodeRuneInString(logical[i:])
			rw := core.RuneDisplayWidth(r)
			if rw < 0 {
				rw = 0
			}

			if curWidth+rw > width && curWidth > 0 {
				if r == ' ' && lastSpaceByte < segStartByte {
					if i+size < len(logical) {
						out = append(out, wrappedSpan{
							text:      logical[segStartByte:i],
							runeStart: segStartRune,
							runeEnd:   runeIdx,
						})
						segStartByte = i + size
						segStartRune = runeIdx + 1
						curWidth = 0
						lastSpaceByte = -1
						lastSpaceRune = -1
						runeIdx++
						i += size
						continue
					}
					out = append(out, wrappedSpan{
						text:      logical[segStartByte:i],
						runeStart: segStartRune,
						runeEnd:   runeIdx,
					})
					segStartByte = i
					segStartRune = runeIdx
					curWidth = rw
					lastSpaceByte = i
					lastSpaceRune = runeIdx
					runeIdx++
					i += size
					continue
				}
				if lastSpaceByte >= segStartByte {
					out = append(out, wrappedSpan{
						text:      logical[segStartByte:lastSpaceByte],
						runeStart: segStartRune,
						runeEnd:   lastSpaceRune,
					})
					segStartByte = lastSpaceByte + 1
					segStartRune = lastSpaceRune + 1
					lastSpaceByte = -1
					lastSpaceRune = -1
					curWidth = Cells(logical[segStartByte:i])
					if curWidth+rw > width && curWidth > 0 {
						out = append(out, wrappedSpan{
							text:      logical[segStartByte:i],
							runeStart: segStartRune,
							runeEnd:   runeIdx,
						})
						segStartByte = i
						segStartRune = runeIdx
						curWidth = 0
					}
				} else {
					out = append(out, wrappedSpan{
						text:      logical[segStartByte:i],
						runeStart: segStartRune,
						runeEnd:   runeIdx,
					})
					segStartByte = i
					segStartRune = runeIdx
					curWidth = 0
				}
			}

			if r == ' ' {
				lastSpaceByte = i
				lastSpaceRune = runeIdx
			}
			curWidth += rw
			runeIdx++
			i += size
		}

		if segStartByte <= len(logical) {
			out = append(out, wrappedSpan{
				text:      logical[segStartByte:],
				runeStart: segStartRune,
				runeEnd:   globalRune + logicalRuneLen,
			})
		}

		globalRune += logicalRuneLen
		if li < len(logicalLines)-1 {
			globalRune++
		}
	}

	if len(out) == 0 {
		out = append(out, wrappedSpan{})
	}
	return out
}

// Wrap bricht text an Wortgrenzen (Leerzeichen) auf höchstens width sichtbare Spalten um.
func Wrap(text string, width int) []string {
	spans := wrapWithSpans(text, width)
	lines := make([]string, len(spans))
	for i, sp := range spans {
		lines[i] = sp.text
	}
	return lines
}

// Layout bricht text auf width Spalten um, kürzt per Cut und rahmt optional mit mark ein.
func Layout(text string, width int, mark string) []string {
	wrapped := Wrap(text, width)
	out := make([]string, len(wrapped))
	for i, line := range wrapped {
		if mark != "" {
			out[i] = Cut(Mark(mark)+line+CutSequence, width)
		} else {
			out[i] = Cut(line, width)
		}
	}
	return out
}
