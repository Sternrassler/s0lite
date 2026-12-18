package extensions

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/chat"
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

func modNamePrefix(mod int) string {
	if mod <= 1 {
		return ""
	}
	m := mod - 1
	var parts []string
	if m&4 != 0 {
		parts = append(parts, "ctrl")
	}
	if m&2 != 0 {
		parts = append(parts, "alt")
	}
	if m&1 != 0 {
		parts = append(parts, "shift")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "+") + "+"
}

func normalizePasteText(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\t", "    ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeBoxText(s string) string {
	cleaned := core.SanitizeTerminalText(s)
	cleaned = strings.ReplaceAll(cleaned, "\t", "    ")
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeSingleLine(s string) string {
	cleaned := core.SanitizeTerminalText(s)
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\t", " ")
	return cleaned
}

func isDumbTerm() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TERM")), "dumb")
}

func parseCSIParams(raw string) []int {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ";")
	out := make([]int, len(parts))
	for i, p := range parts {
		if colon := strings.IndexByte(p, ':'); colon >= 0 {
			p = p[:colon]
		}
		v, err := strconv.Atoi(p)
		if err != nil {
			out[i] = 0
		} else {
			out[i] = v
		}
	}
	return out
}

func parseKittyEventType(paramRaw string) (repeat bool, release bool) {
	if !strings.Contains(paramRaw, ":") {
		return false, false
	}
	segs := strings.Split(paramRaw, ";")
	if len(segs) < 2 {
		return false, false
	}
	_, eventStr, hasColon := strings.Cut(segs[1], ":")
	if !hasColon {
		return false, false
	}
	if nextColon := strings.IndexByte(eventStr, ':'); nextColon >= 0 {
		eventStr = eventStr[:nextColon]
	}
	switch eventStr {
	case "2":
		return true, false
	case "3":
		return false, true
	default:
		return false, false
	}
}

func parseCSISequence(seq string) (KeyEvent, bool) {
	if len(seq) < 3 {
		return KeyEvent{}, false
	}
	final := seq[len(seq)-1]
	paramRaw := seq[2 : len(seq)-1]
	repeat, release := parseKittyEventType(paramRaw)
	switch final {
	case 'A', 'B', 'C', 'D', 'H', 'F', 'P', 'Q', 'R', 'S', 'Z', '~', 'u':
		// Kitty-Release-Events (:3) verwerfen.
		if release {
			return KeyEvent{Name: ""}, true
		}
	}

	params := parseCSIParams(paramRaw)
	mod := 1
	var ev KeyEvent
	switch final {
	case 'A', 'B', 'C', 'D', 'H', 'F':
		if len(params) >= 2 && params[1] > 0 {
			mod = params[1]
		}
		base := ""
		switch final {
		case 'A':
			base = "up"
		case 'B':
			base = "down"
		case 'C':
			base = "right"
		case 'D':
			base = "left"
		case 'H':
			base = "home"
		case 'F':
			base = "end"
		}
		ev = KeyEvent{Name: modNamePrefix(mod) + base, Raw: seq}
	case 'P', 'Q', 'R', 'S':
		if len(params) >= 2 && params[1] > 0 {
			mod = params[1]
		}
		base := ""
		switch final {
		case 'P':
			base = "f1"
		case 'Q':
			base = "f2"
		case 'R':
			base = "f3"
		case 'S':
			base = "f4"
		}
		ev = KeyEvent{Name: modNamePrefix(mod) + base, Raw: seq}
	case 'Z':
		ev = KeyEvent{Name: "shift+tab", Raw: seq}
	case '~':
		if len(params) == 0 {
			return KeyEvent{Raw: seq}, true
		}
		if params[0] == 27 && len(params) >= 3 {
			// xterm modifyOtherKeys: ESC [ 27 ; mod ; code ~
			mod = params[1]
			code := params[2]
			ev = keyFromCodepoint(code, mod, seq)
			break
		}
		if len(params) >= 2 && params[1] > 0 {
			mod = params[1]
		}
		switch params[0] {
		case 1, 7:
			ev = KeyEvent{Name: modNamePrefix(mod) + "home", Raw: seq}
		case 3:
			ev = KeyEvent{Name: modNamePrefix(mod) + "delete", Raw: seq}
		case 4, 8:
			ev = KeyEvent{Name: modNamePrefix(mod) + "end", Raw: seq}
		case 11:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f1", Raw: seq}
		case 12:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f2", Raw: seq}
		case 13:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f3", Raw: seq}
		case 14:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f4", Raw: seq}
		case 15:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f5", Raw: seq}
		case 17:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f6", Raw: seq}
		case 18:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f7", Raw: seq}
		case 19:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f8", Raw: seq}
		case 20:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f9", Raw: seq}
		case 21:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f10", Raw: seq}
		case 23:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f11", Raw: seq}
		case 24:
			ev = KeyEvent{Name: modNamePrefix(mod) + "f12", Raw: seq}
		default:
			ev = KeyEvent{Name: fmt.Sprintf("%scsi-%d", modNamePrefix(mod), params[0]), Raw: seq}
		}
	case 'u':
		if len(params) == 0 {
			return KeyEvent{Raw: seq}, true
		}
		if len(params) >= 2 && params[1] > 0 {
			mod = params[1]
		}
		ev = keyFromCodepoint(params[0], mod, seq)
	default:
		return KeyEvent{Raw: seq}, true
	}
	if repeat && ev.Name != "" {
		ev.Repeat = true
	}
	return ev, true
}

func keyFromCodepoint(code, mod int, raw string) KeyEvent {
	switch code {
	case 13:
		return KeyEvent{Name: modNamePrefix(mod) + "enter", Raw: raw}
	case 9:
		return KeyEvent{Name: modNamePrefix(mod) + "tab", Raw: raw}
	case 27:
		return KeyEvent{Name: modNamePrefix(mod) + "esc", Raw: raw}
	case 127, 8:
		return KeyEvent{Name: modNamePrefix(mod) + "backspace", Raw: raw}
	}
	isPrintable := code >= 0x20 && code != 0x7f && (code < 0x80 || code > 0x9f) && utf8.ValidRune(rune(code))
	if (mod <= 1 || mod == 2) && isPrintable {
		return KeyEvent{Name: "char", Rune: rune(code), Raw: raw}
	}
	if code >= 'A' && code <= 'Z' {
		// Manche Terminals senden Großbuchstaben ohne explizites Shift-Bit in mod.
		if mod == 5 {
			mod = 6
		}
		code = code + ('a' - 'A')
	}
	if code >= 'a' && code <= 'z' {
		return KeyEvent{Name: modNamePrefix(mod) + string(rune(code)), Raw: raw}
	}
	return KeyEvent{Name: fmt.Sprintf("%scode-%d", modNamePrefix(mod), code), Raw: raw}
}

// ParseKeys parst rohe Terminal-Eingabebytes (ANSI, xterm modifyOtherKeys, kitty CSI u,
// Bracketed Paste, UTF-8) in KeyEvents. Bei flushESC == false bleiben unvollständige
// Escape-/Paste-/UTF-8-Sequenzen am Ende von buf für das nächste Chunk unkonsumiert.
func ParseKeys(buf []byte, flushESC bool) ([]KeyEvent, int) {
	var events []KeyEvent
	i := 0
	for i < len(buf) {
		b := buf[i]
		if b == 0x1b {
			if i+1 >= len(buf) {
				if !flushESC {
					return events, i
				}
				events = append(events, KeyEvent{Name: "esc", Raw: "\x1b"})
				i++
				continue
			}
			next := buf[i+1]
			switch next {
			case '[':
				// Prüfe auf Bracketed Paste: ESC [ 200 ~ ... ESC [ 201 ~
				const pasteStart = "\x1b[200~"
				const pasteEnd = "\x1b[201~"
				rem := buf[i:]
				if len(rem) < len(pasteStart) && strings.HasPrefix(pasteStart, string(rem)) {
					if !flushESC {
						return events, i
					}
				}
				if len(rem) >= len(pasteStart) && string(rem[:len(pasteStart)]) == pasteStart {
					endIdx := strings.Index(string(rem[len(pasteStart):]), pasteEnd)
					if endIdx < 0 {
						if !flushESC {
							return events, i
						}
						// Bei EOF/Flush Rest als Paste verarbeiten
						payload := normalizePasteText(string(rem[len(pasteStart):]))
						events = append(events, KeyEvent{Name: "paste", Text: payload, Raw: string(rem)})
						return events, len(buf)
					}
					rawPayload := string(rem[len(pasteStart) : len(pasteStart)+endIdx])
					events = append(events, KeyEvent{
						Name: "paste",
						Text: normalizePasteText(rawPayload),
						Raw:  string(rem[:len(pasteStart)+endIdx+len(pasteEnd)]),
					})
					i += len(pasteStart) + endIdx + len(pasteEnd)
					continue
				}

				j := i + 2
				for j < len(buf) && buf[j] >= 0x30 && buf[j] <= 0x3f {
					j++
				}
				for j < len(buf) && buf[j] >= 0x20 && buf[j] <= 0x2f {
					j++
				}
				if j >= len(buf) {
					if !flushESC {
						return events, i
					}
					events = append(events, KeyEvent{Name: "esc", Raw: string(buf[i:])})
					return events, len(buf)
				}
				if buf[j] >= 0x40 && buf[j] <= 0x7e {
					seq := string(buf[i : j+1])
					if ev, ok := parseCSISequence(seq); ok && ev.Name != "" {
						events = append(events, ev)
					}
					i = j + 1
					continue
				}
				i += 2
				continue

			case 'O':
				if i+2 >= len(buf) {
					if !flushESC {
						return events, i
					}
					events = append(events, KeyEvent{Name: "esc", Raw: string(buf[i:])})
					return events, len(buf)
				}
				ch := buf[i+2]
				seq := string(buf[i : i+3])
				switch ch {
				case 'A':
					events = append(events, KeyEvent{Name: "up", Raw: seq})
				case 'B':
					events = append(events, KeyEvent{Name: "down", Raw: seq})
				case 'C':
					events = append(events, KeyEvent{Name: "right", Raw: seq})
				case 'D':
					events = append(events, KeyEvent{Name: "left", Raw: seq})
				case 'H':
					events = append(events, KeyEvent{Name: "home", Raw: seq})
				case 'F':
					events = append(events, KeyEvent{Name: "end", Raw: seq})
				case 'M':
					events = append(events, KeyEvent{Name: "enter", Raw: seq})
				case 'P':
					events = append(events, KeyEvent{Name: "f1", Raw: seq})
				case 'Q':
					events = append(events, KeyEvent{Name: "f2", Raw: seq})
				case 'R':
					events = append(events, KeyEvent{Name: "f3", Raw: seq})
				case 'S':
					events = append(events, KeyEvent{Name: "f4", Raw: seq})
				default:
					events = append(events, KeyEvent{Name: "alt+" + strings.ToLower(string(ch)), Raw: seq})
				}
				i += 3
				continue

			case '\r', '\n':
				events = append(events, KeyEvent{Name: "alt+enter", Raw: string(buf[i : i+2])})
				i += 2
				continue

			case 0x7f, 0x08:
				events = append(events, KeyEvent{Name: "alt+backspace", Raw: string(buf[i : i+2])})
				i += 2
				continue

			default:
				if next >= 0x20 && next < 0x7f {
					events = append(events, KeyEvent{
						Name: "alt+" + strings.ToLower(string(rune(next))),
						Raw:  string(buf[i : i+2]),
					})
					i += 2
					continue
				}
				events = append(events, KeyEvent{Name: "esc", Raw: "\x1b"})
				i++
				continue
			}
		}

		switch b {
		case 0x03:
			events = append(events, KeyEvent{Name: "ctrl+c", Raw: "\x03"})
			i++
		case 0x04:
			events = append(events, KeyEvent{Name: "ctrl+d", Raw: "\x04"})
			i++
		case 0x08:
			events = append(events, KeyEvent{Name: "backspace", Raw: "\x08"})
			i++
		case 0x09:
			events = append(events, KeyEvent{Name: "tab", Raw: "\t"})
			i++
		case 0x0a:
			events = append(events, KeyEvent{Name: "ctrl+j", Raw: "\n"})
			i++
		case 0x0d:
			events = append(events, KeyEvent{Name: "enter", Raw: "\r"})
			i++
		case 0x7f:
			events = append(events, KeyEvent{Name: "backspace", Raw: "\x7f"})
			i++
		default:
			if b >= 0x01 && b <= 0x1a {
				events = append(events, KeyEvent{
					Name: "ctrl+" + string(rune('a'+b-1)),
					Raw:  string(b),
				})
				i++
				continue
			}
			if b < 0x20 {
				i++
				continue
			}
			if !utf8.FullRune(buf[i:]) && !flushESC {
				return events, i
			}
			r, size := utf8.DecodeRune(buf[i:])
			if (r == utf8.RuneError && size == 1) || (r >= 0x80 && r <= 0x9f) {
				i += size
				continue
			}
			events = append(events, KeyEvent{
				Name: "char",
				Rune: r,
				Raw:  string(buf[i : i+size]),
			})
			i += size
		}
	}
	return events, i
}

// Choice repräsentiert eine Auswahloption in Box-Dialogen.
type Choice struct {
	Value       string
	Label       string
	Description string
	Current     bool
}

type undoSnapshot struct {
	text   string
	pos    int
	anchor int
}

// Box kapselt den Zustand und die Editierlogik einer Eingabebox oder eines Dialogs.
type Box struct {
	Label      string
	Text       string
	Pos        int
	Anchor     int
	GoalCol    int
	Secret     bool
	KeysOnly   bool
	AllowEmpty bool
	AnyKey     bool
	FreeInput  bool
	Session    bool
	Choices    []Choice
	Note       string
	OnKey      func(ctx context.Context, box *Box, key KeyEvent) bool
	OnResize   func(cols, rows int)
	Validate   func(value string) string

	mu                sync.Mutex
	refreshCh         chan struct{}
	pendingChoiceSync bool
	pendingText       string
	hasPendingText    bool
	validationActive  bool
	savedNote         string
	undo              []undoSnapshot
	redo              []undoSnapshot
	undoKind          string
	menuIdx           int
	menuScroll        int
	histIdx           int
	draft             string
	histLoaded        bool
}

// NewBox erzeugt eine initialisierte Box-Instanz.
func NewBox() *Box {
	return &Box{
		Anchor:    -1,
		GoalCol:   -1,
		histIdx:   -1,
		refreshCh: make(chan struct{}, 1),
	}
}

func sanitizeRuneOffset(raw []rune, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx > len(raw) {
		idx = len(raw)
	}
	return utf8.RuneCountInString(sanitizeBoxText(string(raw[:idx])))
}

func (b *Box) ensureInit() {
	if b == nil {
		return
	}
	if b.Anchor == 0 && b.Pos == 0 && b.undoKind == "" && !b.histLoaded && b.refreshCh == nil {
		b.Anchor = -1
		b.GoalCol = -1
		b.histIdx = -1
	}
	if b.refreshCh == nil {
		b.refreshCh = make(chan struct{}, 1)
	}
	if norm := sanitizeBoxText(b.Text); norm != b.Text {
		rawRunes := []rune(b.Text)
		if b.Pos > 0 {
			b.Pos = sanitizeRuneOffset(rawRunes, b.Pos)
		}
		if b.Anchor >= 0 {
			b.Anchor = sanitizeRuneOffset(rawRunes, b.Anchor)
		}
		b.Text = norm
	}
	rsLen := utf8.RuneCountInString(b.Text)
	if b.Pos < 0 {
		b.Pos = 0
	} else if b.Pos > rsLen {
		b.Pos = rsLen
	}
	if b.Anchor > rsLen {
		b.Anchor = rsLen
	}
}

// SetText aktualisiert den Eingabetext einer laufenden Box threadsicher und stößt ein Refresh an.
func (b *Box) SetText(text string) {
	if b == nil {
		return
	}
	clean := sanitizeBoxText(text)
	b.mu.Lock()
	b.pendingText = clean
	b.hasPendingText = true
	ch := b.refreshCh
	b.mu.Unlock()

	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Box) syncPendingText() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.hasPendingText {
		b.mu.Unlock()
		return
	}
	b.hasPendingText = false
	text := b.pendingText
	b.pendingText = ""
	b.mu.Unlock()

	b.ensureInit()
	b.pushUndo("prefill")
	b.Text = text
	b.Pos = utf8.RuneCountInString(text)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// SetUpdate aktualisiert Choices und Note einer laufenden Dialog-Box threadsicher und stößt ein Refresh an.
func (b *Box) SetUpdate(choices []Choice, note string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if choices != nil {
		cp := make([]Choice, len(choices))
		copy(cp, choices)
		b.Choices = cp
		b.pendingChoiceSync = true
	}
	b.Note = note
	b.validationActive = false
	b.savedNote = ""
	ch := b.refreshCh
	b.mu.Unlock()

	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Box) setValidationNote(msg string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.validationActive {
		b.savedNote = b.Note
		b.validationActive = true
	}
	b.Note = msg
	b.mu.Unlock()
}

func (b *Box) clearValidationNote() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.validationActive {
		b.Note = b.savedNote
		b.savedNote = ""
		b.validationActive = false
	}
	b.mu.Unlock()
}

func (b *Box) syncPendingChoices() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.pendingChoiceSync {
		b.mu.Unlock()
		return
	}
	b.pendingChoiceSync = false
	choices := make([]Choice, len(b.Choices))
	copy(choices, b.Choices)
	b.mu.Unlock()

	b.menuIdx = 0
	b.menuScroll = 0
	for idx, ch := range choices {
		if ch.Current {
			b.menuIdx = idx
			break
		}
	}
}

// Snapshot liefert eine threadsichere Kopie von Choices und Note.
func (b *Box) Snapshot() ([]Choice, string) {
	if b == nil {
		return nil, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var choices []Choice
	if len(b.Choices) > 0 {
		choices = make([]Choice, len(b.Choices))
		copy(choices, b.Choices)
	}
	return choices, b.Note
}

func (b *Box) pushUndo(kind string) {
	if b.Secret {
		return
	}
	b.redo = nil
	if kind == "word" && b.undoKind == "word" && len(b.undo) > 0 {
		return
	}
	if kind == "space" && b.undoKind == "space" && len(b.undo) > 0 {
		return
	}
	b.undo = append(b.undo, undoSnapshot{
		text:   b.Text,
		pos:    b.Pos,
		anchor: b.Anchor,
	})
	if len(b.undo) > MaxUndo {
		b.undo = append([]undoSnapshot(nil), b.undo[len(b.undo)-MaxUndo:]...)
	}
	b.undoKind = kind
}

// Undo stellt den vorherigen Zustand aus der Undo-Historie wieder her (max. 100 Schritte, nicht bei Secret).
func (b *Box) Undo() bool {
	if b == nil || b.Secret || len(b.undo) == 0 {
		return false
	}
	b.ensureInit()
	snap := b.undo[len(b.undo)-1]
	b.undo = b.undo[:len(b.undo)-1]
	b.redo = append(b.redo, undoSnapshot{
		text:   b.Text,
		pos:    b.Pos,
		anchor: b.Anchor,
	})
	if len(b.redo) > MaxUndo {
		b.redo = append([]undoSnapshot(nil), b.redo[len(b.redo)-MaxUndo:]...)
	}
	b.Text = snap.text
	b.Pos = snap.pos
	b.Anchor = snap.anchor
	b.GoalCol = -1
	b.undoKind = ""
	return true
}

// Redo stellt einen per Undo verworfenen Zustand wieder her.
func (b *Box) Redo() bool {
	if b == nil || b.Secret || len(b.redo) == 0 {
		return false
	}
	b.ensureInit()
	snap := b.redo[len(b.redo)-1]
	b.redo = b.redo[:len(b.redo)-1]
	b.undo = append(b.undo, undoSnapshot{
		text:   b.Text,
		pos:    b.Pos,
		anchor: b.Anchor,
	})
	if len(b.undo) > MaxUndo {
		b.undo = append([]undoSnapshot(nil), b.undo[len(b.undo)-MaxUndo:]...)
	}
	b.Text = snap.text
	b.Pos = snap.pos
	b.Anchor = snap.anchor
	b.GoalCol = -1
	b.undoKind = ""
	return true
}

// Selection liefert den aktiven Auswahlbereich [start, end) in Runes.
func (b *Box) Selection() (start, end int, ok bool) {
	if b == nil || b.Anchor < 0 || b.Anchor == b.Pos {
		return 0, 0, false
	}
	if b.Anchor < b.Pos {
		return b.Anchor, b.Pos, true
	}
	return b.Pos, b.Anchor, true
}

func (b *Box) clearSelection() {
	b.Anchor = -1
}

func (b *Box) deleteSelectionLocked(undoKind string) bool {
	start, end, ok := b.Selection()
	if !ok {
		return false
	}
	b.pushUndo(undoKind)
	rs := []rune(b.Text)
	out := make([]rune, 0, len(rs)-(end-start))
	out = append(out, rs[:start]...)
	out = append(out, rs[end:]...)
	b.Text = string(out)
	b.Pos = start
	b.Anchor = -1
	b.GoalCol = -1
	return true
}

// Insert fügt Text an der Cursor-Position ein (mit wortweiser Undo-Gruppierung).
func (b *Box) Insert(s string) {
	if b == nil || s == "" {
		return
	}
	s = sanitizeBoxText(s)
	if s == "" {
		return
	}
	b.ensureInit()
	rsInsert := []rune(s)
	kind := "other"
	if len(rsInsert) == 1 {
		if unicode.IsSpace(rsInsert[0]) {
			kind = "space"
		} else {
			kind = "word"
		}
	}
	if _, _, hasSel := b.Selection(); hasSel {
		b.deleteSelectionLocked("other")
	} else {
		b.pushUndo(kind)
	}
	rs := []rune(b.Text)
	out := make([]rune, 0, len(rs)+len(rsInsert))
	out = append(out, rs[:b.Pos]...)
	out = append(out, rsInsert...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos += len(rsInsert)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// Paste fügt normalisierten Paste-Text als einzelnen Undo-Schritt ein.
func (b *Box) Paste(s string) {
	if b == nil {
		return
	}
	b.ensureInit()
	norm := normalizePasteText(s)
	if norm == "" {
		return
	}
	if _, _, hasSel := b.Selection(); hasSel {
		b.deleteSelectionLocked("paste")
	} else {
		b.pushUndo("paste")
	}
	rs := []rune(b.Text)
	ins := []rune(norm)
	out := make([]rune, 0, len(rs)+len(ins))
	out = append(out, rs[:b.Pos]...)
	out = append(out, ins...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos += len(ins)
	b.Anchor = -1
	b.GoalCol = -1
	b.histIdx = -1
}

// Backspace löscht die aktive Selektion oder das Zeichen links vom Cursor.
func (b *Box) Backspace() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	if b.Pos <= 0 {
		return false
	}
	b.pushUndo("delete")
	rs := []rune(b.Text)
	out := make([]rune, 0, len(rs)-1)
	out = append(out, rs[:b.Pos-1]...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos--
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

// Delete löscht die aktive Selektion oder das Zeichen rechts vom Cursor.
func (b *Box) Delete() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	rs := []rune(b.Text)
	if b.Pos >= len(rs) {
		return false
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-1)
	out = append(out, rs[:b.Pos]...)
	out = append(out, rs[b.Pos+1:]...)
	b.Text = string(out)
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func wordLeftPos(rs []rune, pos int) int {
	i := pos
	for i > 0 && !isWordRune(rs[i-1]) {
		i--
	}
	for i > 0 && isWordRune(rs[i-1]) {
		i--
	}
	return i
}

func wordRightPos(rs []rune, pos int) int {
	i := pos
	for i < len(rs) && !isWordRune(rs[i]) {
		i++
	}
	for i < len(rs) && isWordRune(rs[i]) {
		i++
	}
	return i
}

// DeleteWordLeft löscht das Wort links vom Cursor.
func (b *Box) DeleteWordLeft() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	if b.Pos <= 0 {
		return false
	}
	rs := []rune(b.Text)
	target := wordLeftPos(rs, b.Pos)
	if target == b.Pos {
		return false
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-(b.Pos-target))
	out = append(out, rs[:target]...)
	out = append(out, rs[b.Pos:]...)
	b.Text = string(out)
	b.Pos = target
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

// DeleteWordRight löscht das Wort rechts vom Cursor.
func (b *Box) DeleteWordRight() bool {
	if b == nil {
		return false
	}
	b.ensureInit()
	if b.deleteSelectionLocked("delete") {
		b.histIdx = -1
		return true
	}
	rs := []rune(b.Text)
	if b.Pos >= len(rs) {
		return false
	}
	target := wordRightPos(rs, b.Pos)
	if target == b.Pos {
		return false
	}
	b.pushUndo("delete")
	out := make([]rune, 0, len(rs)-(target-b.Pos))
	out = append(out, rs[:b.Pos]...)
	out = append(out, rs[target:]...)
	b.Text = string(out)
	b.GoalCol = -1
	b.histIdx = -1
	return true
}

func (b *Box) applyMove(newPos int, sel bool) {
	if sel {
		if b.Anchor < 0 {
			b.Anchor = b.Pos
		}
	} else {
		b.Anchor = -1
	}
	b.Pos = newPos
}

// MoveLeft bewegt den Cursor um ein Zeichen nach links (optional mit Selektion).
func (b *Box) MoveLeft(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	if !sel {
		if start, _, ok := b.Selection(); ok {
			b.Pos = start
			b.Anchor = -1
			return
		}
	}
	if b.Pos > 0 {
		b.applyMove(b.Pos-1, sel)
	} else if !sel {
		b.clearSelection()
	}
}

// MoveRight bewegt den Cursor um ein Zeichen nach rechts (optional mit Selektion).
func (b *Box) MoveRight(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	if !sel {
		if _, end, ok := b.Selection(); ok {
			b.Pos = end
			b.Anchor = -1
			return
		}
	}
	rsLen := utf8.RuneCountInString(b.Text)
	if b.Pos < rsLen {
		b.applyMove(b.Pos+1, sel)
	} else if !sel {
		b.clearSelection()
	}
}

// MoveWordLeft springt wortweise nach links.
func (b *Box) MoveWordLeft(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	rs := []rune(b.Text)
	b.applyMove(wordLeftPos(rs, b.Pos), sel)
}

// MoveWordRight springt wortweise nach rechts.
func (b *Box) MoveWordRight(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	rs := []rune(b.Text)
	b.applyMove(wordRightPos(rs, b.Pos), sel)
}

// MoveStart springt an den Textanfang.
func (b *Box) MoveStart(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	b.applyMove(0, sel)
}

// MoveFinish springt an das Textende.
func (b *Box) MoveFinish(sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	b.applyMove(utf8.RuneCountInString(b.Text), sel)
}

func (b *Box) displayText() string {
	if b == nil {
		return ""
	}
	b.ensureInit()
	if b.Secret {
		return strings.Repeat("•", utf8.RuneCountInString(b.Text))
	}
	return b.Text
}

func (b *Box) visualCursor(width int) (row, col int, spans []wrappedSpan) {
	disp := b.displayText()
	spans = wrapWithSpans(disp, width)
	rs := []rune(disp)
	row = len(spans) - 1
	for idx, sp := range spans {
		if b.Pos >= sp.runeStart && b.Pos <= sp.runeEnd {
			row = idx
			col = Cells(string(rs[sp.runeStart:b.Pos]))
			return row, col, spans
		}
		if idx+1 < len(spans) && b.Pos > sp.runeEnd && b.Pos < spans[idx+1].runeStart {
			row = idx
			col = Cells(string(rs[sp.runeStart:sp.runeEnd]))
			return row, col, spans
		}
	}
	last := spans[row]
	end := min(b.Pos, last.runeEnd)
	if end < last.runeStart {
		end = last.runeStart
	}
	col = Cells(string(rs[last.runeStart:end]))
	return row, col, spans
}

func runeIndexAtCol(rs []rune, sp wrappedSpan, targetCol int) int {
	if targetCol <= 0 {
		return sp.runeStart
	}
	col := 0
	bestIdx := sp.runeStart
	for idx := sp.runeStart; idx < sp.runeEnd && idx < len(rs); idx++ {
		rw := core.RuneDisplayWidth(rs[idx])
		if rw < 0 {
			rw = 0
		}
		if col+rw > targetCol {
			break
		}
		col += rw
		bestIdx = idx + 1
	}
	return bestIdx
}

// MoveHome springt an den Anfang der aktuellen visuellen Zeile.
func (b *Box) MoveHome(width int, sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	row, _, spans := b.visualCursor(width)
	b.applyMove(spans[row].runeStart, sel)
}

// MoveEnd springt ans Ende der aktuellen visuellen Zeile.
func (b *Box) MoveEnd(width int, sel bool) {
	b.ensureInit()
	b.GoalCol = -1
	row, _, spans := b.visualCursor(width)
	b.applyMove(spans[row].runeEnd, sel)
}

// MoveUp bewegt den Cursor eine visuelle Zeile nach oben unter Erhalt der Zielspalte.
// Gibt false zurück, wenn der Cursor bereits in der ersten visuellen Zeile steht.
func (b *Box) MoveUp(width int, sel bool) bool {
	b.ensureInit()
	row, col, spans := b.visualCursor(width)
	if row == 0 {
		return false
	}
	if b.GoalCol < 0 {
		b.GoalCol = col
	}
	rs := []rune(b.displayText())
	target := runeIndexAtCol(rs, spans[row-1], b.GoalCol)
	b.applyMove(target, sel)
	return true
}

// MoveDown bewegt den Cursor eine visuelle Zeile nach unten unter Erhalt der Zielspalte.
// Gibt false zurück, wenn der Cursor bereits in der letzten visuellen Zeile steht.
func (b *Box) MoveDown(width int, sel bool) bool {
	b.ensureInit()
	row, col, spans := b.visualCursor(width)
	if row >= len(spans)-1 {
		return false
	}
	if b.GoalCol < 0 {
		b.GoalCol = col
	}
	rs := []rune(b.displayText())
	target := runeIndexAtCol(rs, spans[row+1], b.GoalCol)
	b.applyMove(target, sel)
	return true
}

// FilterChoices filtert choices anhand aller Wörter aus query (Groß-/Kleinschreibung ignoriert).
func FilterChoices(choices []Choice, query string) []Choice {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		cp := make([]Choice, len(choices))
		copy(cp, choices)
		return cp
	}
	var out []Choice
	for _, ch := range choices {
		hay := strings.ToLower(ch.Label + " " + ch.Value + " " + ch.Description)
		matched := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, ch)
		}
	}
	return out
}

// Screen verwaltet das flickerfreie Scrollback-only-Rendering am unteren Terminalrand
// und puffert abgegebene Slash-Commands via Trace bis zum ersten Output.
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
type InputExtension struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	Kernel   *core.Kernel
	Store    *chat.Store
	UI       *core.UI

	// Live enthält veränderliche Zeilen über der Box. SGR- und Cut-Sequenzen bleiben
	// beim Rendern erhalten; Aufrufer müssen nicht vertrauenswürdigen Text vorab
	// (z. B. via core.SanitizeTerminalText) bereinigen.
	Live       []string
	Keys       map[string]KeyHandler
	AskingFunc func() bool

	installMu      sync.Mutex
	mu             sync.Mutex
	screen         *Screen
	activeBox      *Box
	installed      bool
	origStdout     io.Writer
	origStderr     io.Writer
	lastCols       int
	lastRows       int
	winchStop      func()
	refreshCh      chan struct{}
	pump           *stdinPump
	rawModeDepth   int
	rawModeEnable  func(uintptr) (*termiosState, error)
	rawModeRestore func(uintptr, *termiosState) error
	suppressAsking atomic.Int32
	prefillText    string
	hasPrefill     bool
}

// NewInputExtension erzeugt eine konfigurierte InputExtension.
func NewInputExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ui *core.UI,
) *InputExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &InputExtension{
		Config:    cfg,
		Hooks:     hooks,
		Commands:  cmds,
		Kernel:    kernel,
		Store:     store,
		UI:        ui,
		Keys:      make(map[string]KeyHandler),
		refreshCh: make(chan struct{}, 4),
	}
}

func (i *InputExtension) hooks() *core.HookRegistry {
	if i != nil && i.Hooks != nil {
		return i.Hooks
	}
	return core.Hooks
}

func (i *InputExtension) commands() *core.CommandRegistry {
	if i != nil && i.Commands != nil {
		return i.Commands
	}
	if i != nil && i.Kernel != nil && i.Kernel.Commands != nil {
		return i.Kernel.Commands
	}
	return core.Commands
}

func (i *InputExtension) ui() *core.UI {
	if i != nil && i.UI != nil {
		return i.UI
	}
	return core.DefaultUI
}

// On registriert einen benutzerdefinierten Key-Handler auf dieser InputExtension.
func (i *InputExtension) On(keyName string, handler KeyHandler) {
	if i == nil || handler == nil {
		return
	}
	name := strings.ToLower(strings.TrimSpace(keyName))
	if name == "" {
		return
	}
	i.mu.Lock()
	if i.Keys == nil {
		i.Keys = make(map[string]KeyHandler)
	}
	i.Keys[name] = handler
	i.mu.Unlock()
}

func (i *InputExtension) keyHandler(keyName string) KeyHandler {
	name := strings.ToLower(strings.TrimSpace(keyName))
	if name == "" {
		return nil
	}
	if i != nil {
		i.mu.Lock()
		fn := i.Keys[name]
		i.mu.Unlock()
		if fn != nil {
			return fn
		}
	}
	return getGlobalKeyHandler(name)
}

// SuppressAsking unterdrückt Asking() referenzgezählt (z. B. während Remote-IPC-Befehlen)
// und liefert eine Restore-Funktion.
func (i *InputExtension) SuppressAsking() func() {
	if i == nil {
		return func() {}
	}
	i.suppressAsking.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			i.suppressAsking.Add(-1)
		})
	}
}

// ActiveBox liefert die aktuell laufende Eingabe- oder Dialog-Box.
func (i *InputExtension) ActiveBox() *Box {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.activeBox
}

// HasMenu meldet, ob für box aktuell ein offenes Command- oder Choice-Menü vorliegt.
func (i *InputExtension) HasMenu(box *Box) bool {
	if i == nil || box == nil {
		return false
	}
	items, _ := i.menuItemsForBox(box)
	return len(items) > 0
}

// Asking meldet, ob interaktive Dialoge über Terminal-Eingabe möglich sind.
func (i *InputExtension) Asking() bool {
	if i == nil || i.suppressAsking.Load() > 0 {
		return false
	}
	if i.AskingFunc != nil {
		return i.AskingFunc()
	}
	u := i.ui()
	return u != nil && u.TTY() && u.StdinIsTTY()
}

// Screen gibt den aktiven Screen-Wrapper zurück (oder legt ihn bei Bedarf an).
func (i *InputExtension) Screen() *Screen {
	if i == nil {
		return NewScreen(io.Discard)
	}
	i.mu.Lock()
	if i.screen != nil {
		s := i.screen
		i.mu.Unlock()
		return s
	}
	i.mu.Unlock()

	out := io.Writer(io.Discard)
	if u := i.ui(); u != nil {
		if stdout, _ := u.Writers(); stdout != nil {
			out = stdout
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if i.screen == nil {
		s := NewScreen(out)
		s.onRedraw = i.Refresh
		s.onLayout = i.layoutForScreen
		i.screen = s
	} else if i.screen.onLayout == nil {
		i.screen.onLayout = i.layoutForScreen
	}
	return i.screen
}

func (i *InputExtension) layoutForScreen(text, mark string) string {
	return i.LayoutMarked(text, mark, i.ui().Columns())
}

// LayoutMarked formatiert markierte Ausgaben über den Hook "input.layout" auf die Zielbreite.
func (i *InputExtension) LayoutMarked(text, mark string, width int) string {
	if i == nil {
		return text
	}
	if width <= 0 {
		width = i.ui().Columns()
	}
	res, err := i.hooks().Invoke("input.layout", func(c *core.Call) (any, error) {
		t, _ := c.Args[0].(string)
		w, _ := c.Args[2].(int)
		if w <= 0 {
			w = width
		}
		if t == "" {
			return "", nil
		}
		trailingNL := strings.HasSuffix(t, "\n")
		trimmed := strings.TrimSuffix(t, "\n")
		wrapped := Wrap(trimmed, w)
		out := strings.Join(wrapped, "\n")
		if trailingNL {
			out += "\n"
		}
		return out, nil
	}, text, mark, width)
	if err != nil {
		return text
	}
	if s, ok := res.(string); ok {
		return s
	}
	return text
}

// SetLive setzt die veränderlichen Live-Zeilen über der Box threadsicher und stößt ein Refresh an.
func (i *InputExtension) SetLive(lines []string) {
	if i == nil {
		return
	}
	var cp []string
	if len(lines) > 0 {
		cp = make([]string, len(lines))
		copy(cp, lines)
	}
	i.mu.Lock()
	i.Live = cp
	i.mu.Unlock()
	i.Refresh()
}

// ClearLive leert die Live-Zeilen threadsicher und stößt ein Refresh an.
func (i *InputExtension) ClearLive() {
	i.SetLive(nil)
}

// LiveLines liefert eine threadsichere Kopie der aktuellen Live-Zeilen.
func (i *InputExtension) LiveLines() []string {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.Live) == 0 {
		return nil
	}
	cp := make([]string, len(i.Live))
	copy(cp, i.Live)
	return cp
}

// Above sammelt optionale Zeilen über der Box über den Hook "input.above".
// SGR- und Cut-Sequenzen bleiben beim Rendern erhalten; Hook-Geber sind dafür
// verantwortlich, nicht vertrauenswürdigen Text vorab zu bereinigen (z. B. via core.SanitizeTerminalText).
func (i *InputExtension) Above(box *Box) []string {
	return i.collectHookLines("input.above", box)
}

// Notes sammelt optionale Notiz-Zeilen über der Box über den Hook "input.notes".
// SGR- und Cut-Sequenzen bleiben beim Rendern erhalten; Hook-Geber sind dafür
// verantwortlich, nicht vertrauenswürdigen Text vorab zu bereinigen (z. B. via core.SanitizeTerminalText).
func (i *InputExtension) Notes() []string {
	return i.collectHookLines("input.notes", nil)
}

// Hints liefert Hinweiszeilen unter der Box über den Hook "input.hints".
func (i *InputExtension) Hints(box *Box) []string {
	var defaults []string
	var hasChoices bool
	if box != nil {
		choices, _ := box.Snapshot()
		hasChoices = len(choices) > 0
	}
	if box != nil && box.Session {
		defaults = []string{"↵ Send  ⇧↵ Line  / Commands  ↑ Previous  ^Z Undo  ^Y Redo"}
	} else if box != nil && box.KeysOnly && box.AnyKey {
		defaults = []string{"Press any key to exit"}
	} else if box != nil && box.FreeInput {
		if hasChoices {
			defaults = []string{"↵ Select  ↑↓ Navigate  Type custom ID  Esc Cancel"}
		} else {
			defaults = []string{"Type ID  ↵ Confirm  Esc Cancel"}
		}
	} else if hasChoices {
		defaults = []string{"↵ Select  ↑↓ Navigate  Esc Cancel"}
	} else {
		defaults = []string{"↵ Confirm  Esc Cancel"}
	}
	res, err := i.hooks().Invoke("input.hints", func(c *core.Call) (any, error) {
		if len(c.Args) > 1 {
			if passed, ok := c.Args[1].([]string); ok {
				return passed, nil
			}
		}
		return defaults, nil
	}, box, defaults)
	if err != nil {
		return defaults
	}
	return coerceStringSlice(res)
}

func (i *InputExtension) collectHookLines(hookName string, arg any) []string {
	var initial []string
	var args []any
	if arg != nil {
		args = []any{arg, &initial}
	} else {
		args = []any{&initial}
	}
	res, err := i.hooks().Invoke(hookName, func(_ *core.Call) (any, error) {
		return nil, nil
	}, args...)
	if err != nil {
		return initial
	}
	lines := coerceStringSlice(res)
	if len(lines) == 0 {
		return initial
	}
	if len(initial) > 0 {
		return append(initial, lines...)
	}
	return lines
}

func coerceStringSlice(v any) []string {
	switch val := v.(type) {
	case nil:
		return nil
	case []string:
		return append([]string(nil), val...)
	case string:
		if val == "" {
			return nil
		}
		return []string{val}
	default:
		return nil
	}
}

// Refresh signalisiert dem aktiven Input-/Dialog-Loop eine Neuzeichnung.
func (i *InputExtension) Refresh() {
	if i == nil {
		return
	}
	i.mu.Lock()
	ch := i.refreshCh
	ab := i.activeBox
	i.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if ab != nil && ab.refreshCh != nil {
		select {
		case ab.refreshCh <- struct{}{}:
		default:
		}
	}
}

// Prefill setzt text als Vorbelegung für die laufende oder nächste Session-Eingabebox.
func (i *InputExtension) Prefill(text string) {
	if i == nil {
		return
	}
	clean := sanitizeBoxText(text)
	i.mu.Lock()
	ab := i.activeBox
	if ab != nil && ab.Session {
		i.mu.Unlock()
		ab.SetText(clean)
		i.Refresh()
		return
	}
	i.prefillText = clean
	i.hasPrefill = true
	i.mu.Unlock()
}

// Resized zeichnet den gespeicherten Scrollback via Store.Redraw (oder box.OnResize) neu und aktualisiert die Box.
func (i *InputExtension) Resized() {
	if i == nil {
		return
	}
	if ab := i.ActiveBox(); ab != nil && ab.OnResize != nil {
		cols, rows := i.ui().Size()
		ab.OnResize(cols, rows)
		i.Refresh()
		return
	}
	if i.Store != nil {
		i.Store.Redraw()
	}
	i.Refresh()
}

// HandleResize klassifiziert eine Größenänderung:
// Breitenänderung oder Box höher als Fenster -> Resized(), reine Höhenänderung -> Refresh().
func (i *InputExtension) HandleResize(newCols, newRows, boxHeight int) (didRedraw bool) {
	if i == nil {
		return false
	}
	i.mu.Lock()
	prevCols := i.lastCols
	prevRows := i.lastRows
	i.lastCols = newCols
	i.lastRows = newRows
	ab := i.activeBox
	i.mu.Unlock()

	if prevCols != newCols || (newRows > 0 && boxHeight > newRows) {
		if ab != nil && ab.OnResize != nil {
			ab.OnResize(newCols, newRows)
			i.Refresh()
			return true
		}
		i.Resized()
		return true
	}
	if prevRows != newRows {
		if ab != nil && ab.OnResize != nil {
			ab.OnResize(newCols, newRows)
		}
		i.Refresh()
	}
	return false
}

func (i *InputExtension) startResizeWatcher(ctx context.Context, boxHeightFn func() int) func() {
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGWINCH)
	done := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
			signal.Stop(sigCh)
		}()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-sigCh:
				if timer == nil {
					timer = time.NewTimer(SETTLE)
					timerC = timer.C
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(SETTLE)
				}
			case <-timerC:
				timer = nil
				timerC = nil
				cols, rows := i.ui().Size()
				bh := 0
				if boxHeightFn != nil {
					bh = boxHeightFn()
				}
				i.HandleResize(cols, rows, bh)
			}
		}
	}()

	return func() {
		stopOnce.Do(func() {
			close(done)
		})
	}
}

type menuItem struct {
	key         string
	label       string
	description string
	insertText  string
	submitText  string
	current     bool
}

func (i *InputExtension) menuItemsForBox(box *Box) (items []menuItem, isChoiceMenu bool) {
	if box == nil {
		return nil, false
	}
	choices, _ := box.Snapshot()
	if len(choices) > 0 {
		filtered := FilterChoices(choices, box.Text)
		if box.FreeInput {
			trimmed := strings.TrimSpace(box.Text)
			if trimmed != "" {
				exactIdx := -1
				for idx, ch := range filtered {
					if ch.Value == trimmed {
						exactIdx = idx
						break
					}
				}
				if exactIdx > 0 {
					exact := filtered[exactIdx]
					copy(filtered[1:exactIdx+1], filtered[0:exactIdx])
					filtered[0] = exact
				} else if exactIdx < 0 {
					items = append(items, menuItem{
						key:         trimmed,
						label:       fmt.Sprintf("Use %q", trimmed),
						description: "Freie Eingabe übernehmen",
						insertText:  trimmed,
						submitText:  trimmed,
					})
				}
			}
		}
		for _, ch := range filtered {
			lbl := ch.Label
			if lbl == "" {
				lbl = ch.Value
			}
			items = append(items, menuItem{
				key:         ch.Value,
				label:       lbl,
				description: ch.Description,
				insertText:  ch.Value,
				submitText:  ch.Value,
				current:     ch.Current,
			})
		}
		return items, true
	}

	if !box.Session || !strings.HasPrefix(box.Text, "/") || strings.Contains(box.Text, "\n") {
		return nil, false
	}

	cmds := i.commands()
	if cmds == nil {
		return nil, false
	}

	rest := box.Text[1:]
	if spaceIdx := strings.IndexAny(rest, " \t"); spaceIdx >= 0 {
		cmdToken := rest[:spaceIdx]
		optQuery := strings.ToLower(strings.TrimLeft(rest[spaceIdx+1:], " \t"))
		cmd, ok := cmds.Find("/" + cmdToken)
		if !ok || len(cmd.Options) == 0 {
			return nil, false
		}
		optNames := make([]string, 0, len(cmd.Options))
		for opt := range cmd.Options {
			if optQuery == "" || strings.Contains(strings.ToLower(opt), optQuery) || strings.Contains(strings.ToLower(cmd.Options[opt]), optQuery) {
				optNames = append(optNames, opt)
			}
		}
		slices.Sort(optNames)
		if optQuery != "" {
			slices.SortStableFunc(optNames, func(a, b string) int {
				ra := 1
				if strings.EqualFold(a, optQuery) {
					ra = 0
				}
				rb := 1
				if strings.EqualFold(b, optQuery) {
					rb = 0
				}
				return cmp.Compare(ra, rb)
			})
		}
		for _, opt := range optNames {
			full := "/" + cmd.Name + " " + opt
			items = append(items, menuItem{
				key:         opt,
				label:       opt,
				description: cmd.Options[opt],
				insertText:  full,
				submitText:  full,
			})
		}
		return items, false
	}

	query := strings.ToLower(rest)
	type rankedMenuItem struct {
		item menuItem
		rank int
	}
	var ranked []rankedMenuItem
	for _, cmd := range cmds.ListCommands() {
		nameLower := strings.ToLower(cmd.Name)
		matched := false
		rank := 2
		if query == "" {
			matched = true
		} else if nameLower == query {
			matched = true
			rank = 0
		} else if strings.Contains(nameLower, query) {
			matched = true
		}
		for _, a := range cmd.Aliases {
			aliasLower := strings.ToLower(a)
			if query != "" && aliasLower == query {
				matched = true
				if rank > 1 {
					rank = 1
				}
			} else if !matched && strings.Contains(aliasLower, query) {
				matched = true
			}
		}
		if !matched {
			continue
		}
		lbl := "/" + cmd.Name
		if len(cmd.Aliases) > 0 {
			lbl += " (" + strings.Join(cmd.Aliases, ", ") + ")"
		}
		ranked = append(ranked, rankedMenuItem{
			item: menuItem{
				key:         cmd.Name,
				label:       lbl,
				description: cmd.Description,
				insertText:  "/" + cmd.Name + " ",
				submitText:  "/" + cmd.Name,
			},
			rank: rank,
		})
	}
	if query != "" {
		slices.SortStableFunc(ranked, func(a, b rankedMenuItem) int {
			return cmp.Compare(a.rank, b.rank)
		})
	}
	items = make([]menuItem, len(ranked))
	for idx, r := range ranked {
		items[idx] = r.item
	}
	return items, false
}

func boxContentWidth(cols int) int {
	if cols < 10 {
		cols = 10
	}
	// 2 Spalten für den Präfix ("> " bzw. "  ") und 1 Spalte Reserve für die Cursor-Zelle am Zeilenende.
	return max(1, cols-3)
}

func (i *InputExtension) renderBoxLines(box *Box, cols int, final bool) []string {
	u := i.ui()
	if cols < 10 {
		cols = 10
	}
	ruleText := strings.Repeat("─", cols)
	topRule := ruleText
	if box.Label != "" {
		prefix := "─ " + sanitizeSingleLine(box.Label) + " "
		rem := cols - Cells(prefix)
		if rem > 0 {
			topRule = prefix + strings.Repeat("─", rem)
		} else {
			topRule = Cut(prefix, cols)
		}
	}
	topRule = u.Paint(topRule, "rule", false)
	bottomRule := u.Paint(ruleText, "rule", false)

	contentWidth := boxContentWidth(cols)

	disp := box.displayText()
	rs := []rune(disp)
	spans := wrapWithSpans(disp, contentWidth)
	selStart, selEnd, hasSel := box.Selection()
	cursorRow, _, _ := box.visualCursor(contentWidth)
	dumbMode := !final && !box.KeysOnly && u != nil && u.TTY() && isDumbTerm()
	selOpened := false
	selClosed := false

	var bodyLines []string
	for rowIdx, sp := range spans {
		var lineBuf strings.Builder
		if rowIdx == 0 {
			lineBuf.WriteString(u.Paint("> ", "highlight", false))
		} else {
			lineBuf.WriteString("  ")
		}
		for rIdx := sp.runeStart; rIdx < sp.runeEnd && rIdx < len(rs); rIdx++ {
			chStr := string(rs[rIdx])
			if dumbMode {
				if rIdx == box.Pos {
					lineBuf.WriteByte('|')
				}
				if hasSel && !selOpened && rIdx >= selStart {
					lineBuf.WriteByte('[')
					selOpened = true
				}
				lineBuf.WriteString(chStr)
				if hasSel && selOpened && !selClosed && rIdx >= selEnd-1 {
					lineBuf.WriteByte(']')
					selClosed = true
				}
				continue
			}
			isCur := !final && !box.KeysOnly && rIdx == box.Pos
			inSel := !final && hasSel && rIdx >= selStart && rIdx < selEnd
			switch {
			case isCur:
				lineBuf.WriteString(renderCursorCell(u, chStr))
			case inSel:
				lineBuf.WriteString(renderSelectionCell(u, chStr))
			default:
				lineBuf.WriteString(chStr)
			}
		}
		if dumbMode && hasSel && selOpened && !selClosed && rowIdx == len(spans)-1 {
			lineBuf.WriteByte(']')
			selClosed = true
		}
		if !final && !box.KeysOnly && rowIdx == cursorRow && box.Pos >= sp.runeEnd {
			if dumbMode {
				lineBuf.WriteByte('|')
			} else {
				lineBuf.WriteString(renderCursorCell(u, " "))
			}
		}
		bodyLines = append(bodyLines, Cut(lineBuf.String(), cols))
	}

	lines := make([]string, 0, len(bodyLines)+2)
	lines = append(lines, topRule)
	lines = append(lines, bodyLines...)
	lines = append(lines, bottomRule)
	return lines
}

func renderCursorCell(u *core.UI, cell string) string {
	if u == nil || !u.TTY() || isDumbTerm() {
		return cell
	}
	if os.Getenv("NO_COLOR") == "" {
		return "\x1b[7;" + core.Colors["highlight"] + "m" + cell + "\x1b[0m"
	}
	return "\x1b[7m" + cell + "\x1b[0m"
}

func renderSelectionCell(u *core.UI, cell string) string {
	if u == nil || !u.TTY() || isDumbTerm() {
		return cell
	}
	return "\x1b[7m" + cell + "\x1b[0m"
}

// RenderMenuLines formatiert Menüeinträge mit max. MENU_ROWS (bzw. rows-10), umbrochener
// Beschreibung für den ausgewählten Eintrag und Scrollbar in der letzten Spalte.
func RenderMenuLines(u *core.UI, items []menuItem, selectedIdx int, scroll *int, cols, rows int) []string {
	if len(items) == 0 {
		return nil
	}
	if cols < 10 {
		cols = 10
	}
	maxRows := MENU_ROWS
	if rows > 0 && rows-10 < maxRows {
		maxRows = max(1, rows-10)
	}
	if selectedIdx < 0 {
		selectedIdx = 0
	}
	if selectedIdx >= len(items) {
		selectedIdx = len(items) - 1
	}

	cleanLabels := make([]string, len(items))
	cleanDescs := make([]string, len(items))
	labelWidth := 0
	for idx, it := range items {
		cleanLabels[idx] = sanitizeSingleLine(it.label)
		cleanDescs[idx] = sanitizeSingleLine(it.description)
		if w := Cells(cleanLabels[idx]); w > labelWidth {
			labelWidth = w
		}
	}
	if labelWidth > cols/2 {
		labelWidth = cols / 2
	}

	// Bestimme sichtbares Fenster [start, end)
	start := 0
	if scroll != nil {
		start = *scroll
	}
	if start > selectedIdx {
		start = selectedIdx
	}
	if start < 0 {
		start = 0
	}

	needScrollbar := len(items) > maxRows
	availCols := cols
	if needScrollbar {
		availCols = cols - 1
	}
	descWidth := availCols - 2 - labelWidth - 2
	if descWidth < 8 {
		descWidth = 8
	}

	buildItemLines := func(idx int, _ menuItem) []string {
		lbl := Cut(cleanLabels[idx], labelWidth)
		desc := cleanDescs[idx]
		pad := strings.Repeat(" ", max(0, labelWidth-Cells(lbl)))
		prefix := "  "
		lblOut := lbl
		if idx == selectedIdx {
			prefix = u.Paint("▸ ", "highlight", true)
			lblOut = u.Paint(lbl, "highlight", true)
		}
		if idx == selectedIdx && desc != "" {
			wrappedDesc := Wrap(desc, descWidth)
			out := make([]string, len(wrappedDesc))
			out[0] = Cut(prefix+lblOut+pad+"  "+wrappedDesc[0], availCols)
			contPrefix := strings.Repeat(" ", 2+labelWidth+2)
			for wi := 1; wi < len(wrappedDesc); wi++ {
				out[wi] = Cut(contPrefix+wrappedDesc[wi], availCols)
			}
			return out
		}
		line := prefix + lblOut + pad
		if desc != "" {
			line += "  " + u.Paint(desc, "muted", false)
		}
		return []string{Cut(line, availCols)}
	}

	// Stelle sicher, dass selectedIdx im sichtbaren Zeilenbudget liegt
	var rendered [][]string
	for {
		rendered = rendered[:0]
		usedRows := 0
		fitsSelected := false
		for idx := start; idx < len(items); idx++ {
			itemLines := buildItemLines(idx, items[idx])
			if usedRows+len(itemLines) > maxRows && len(rendered) > 0 {
				break
			}
			if len(itemLines) > maxRows {
				itemLines = itemLines[:maxRows]
			}
			rendered = append(rendered, itemLines)
			usedRows += len(itemLines)
			if idx == selectedIdx {
				fitsSelected = true
			}
		}
		if fitsSelected || start >= selectedIdx {
			break
		}
		start++
	}
	if scroll != nil {
		*scroll = start
	}

	var flat []string
	for _, group := range rendered {
		flat = append(flat, group...)
	}

	if len(items) > len(rendered) {
		needScrollbar = true
	}
	if !needScrollbar || len(flat) == 0 {
		return flat
	}

	total := len(items)
	vis := len(rendered)
	barH := len(flat)
	thumbLen := max(1, (vis*barH)/total)
	if thumbLen > barH {
		thumbLen = barH
	}
	thumbStart := 0
	if total > vis {
		thumbStart = (start * (barH - thumbLen)) / (total - vis)
	}

	for r := 0; r < barH; r++ {
		w := Cells(flat[r])
		pad := strings.Repeat(" ", max(0, availCols-w))
		barChar := u.Paint("│", "rule", false)
		if r >= thumbStart && r < thumbStart+thumbLen {
			barChar = u.Paint("┃", "highlight", false)
		}
		flat[r] = flat[r] + pad + barChar
	}
	return flat
}

func (i *InputExtension) renderAllLines(box *Box, cols, rows int) []string {
	box.syncPendingChoices()
	box.syncPendingText()
	u := i.ui()
	var lines []string

	// Slots Above, Notes und Live bewahren bewusst SGR-/Cut-Formatierung (z. B. Statusline/Progress);
	// die Bereinigung nicht vertrauenswürdiger Inhalte liegt in der Verantwortung der jeweiligen Hook-Geber.
	for _, l := range i.Above(box) {
		lines = append(lines, Cut(l, cols))
	}
	for _, l := range i.Notes() {
		lines = append(lines, Cut(l, cols))
	}
	i.mu.Lock()
	live := append([]string(nil), i.Live...)
	i.mu.Unlock()
	for _, l := range live {
		lines = append(lines, Cut(l, cols))
	}

	_, note := box.Snapshot()
	if cleanNote := sanitizeSingleLine(note); strings.TrimSpace(cleanNote) != "" {
		lines = append(lines, Cut(u.Paint(cleanNote, "warning", false), cols))
	}

	lines = append(lines, i.renderBoxLines(box, cols, false)...)

	items, _ := i.menuItemsForBox(box)
	if len(items) > 0 {
		menuLines := RenderMenuLines(u, items, box.menuIdx, &box.menuScroll, cols, rows)
		lines = append(lines, menuLines...)
	} else {
		for _, h := range i.Hints(box) {
			lines = append(lines, Cut(u.Paint(sanitizeSingleLine(h), "muted", false), cols))
		}
	}
	return lines
}

func (i *InputExtension) historyInputs() []string {
	if i == nil || i.Store == nil {
		return nil
	}
	return i.Store.Inputs()
}

func (i *InputExtension) historyUp(box *Box) bool {
	inputs := i.historyInputs()
	if len(inputs) == 0 {
		return false
	}
	if box.histIdx == -1 {
		box.draft = box.Text
		box.histIdx = len(inputs) - 1
	} else if box.histIdx > 0 {
		box.histIdx--
	} else {
		return false
	}
	box.Text = sanitizeBoxText(inputs[box.histIdx])
	box.Pos = utf8.RuneCountInString(box.Text)
	box.Anchor = -1
	box.GoalCol = -1
	return true
}

func (i *InputExtension) historyDown(box *Box) bool {
	inputs := i.historyInputs()
	if box.histIdx == -1 {
		return false
	}
	if box.histIdx < len(inputs)-1 {
		box.histIdx++
		box.Text = sanitizeBoxText(inputs[box.histIdx])
	} else {
		box.histIdx = -1
		box.Text = sanitizeBoxText(box.draft)
	}
	box.Pos = utf8.RuneCountInString(box.Text)
	box.Anchor = -1
	box.GoalCol = -1
	return true
}

func (i *InputExtension) invokeKeyHook(ctx context.Context, box *Box, key KeyEvent) bool {
	hooks := i.hooks()
	if hooks == nil {
		return false
	}
	res, err := hooks.InvokeContext(ctx, "input.key", func(_ context.Context, _ *core.Call) (any, error) {
		return false, nil
	}, box, key)
	if err != nil {
		return false
	}
	handled, _ := res.(bool)
	return handled
}

func (i *InputExtension) invokePasteHook(ctx context.Context, text string) (string, error) {
	res, err := i.hooks().InvokeContext(ctx, "input.paste", func(_ context.Context, _ *core.Call) (any, error) {
		return text, nil
	}, text)
	if err != nil {
		return "", err
	}
	if s, ok := res.(string); ok {
		return s, nil
	}
	return text, nil
}

// ProcessKey wendet ein KeyEvent auf box an und liefert (done, submittedText, err).
// Dispatch-Reihenfolge: 1. box.OnKey, 2. Hook "input.key" (z. B. s0lite/voice, paste, update),
// 3. keyHandler-Map (Input.On / global KEYS, z. B. steer), 4. Standard-Box-Handling.
func (i *InputExtension) ProcessKey(ctx context.Context, box *Box, key KeyEvent, cols int) (done bool, result string, err error) {
	box.ensureInit()
	box.syncPendingChoices()
	box.syncPendingText()
	contentWidth := boxContentWidth(cols)

	if box.OnKey != nil && box.OnKey(ctx, box, key) {
		box.syncPendingText()
		return false, "", nil
	}
	if i.invokeKeyHook(ctx, box, key) {
		box.syncPendingText()
		return false, "", nil
	}
	if fn := i.keyHandler(key.Name); fn != nil && fn(ctx, box, key) {
		box.syncPendingText()
		return false, "", nil
	}

	items, isChoiceMenu := i.menuItemsForBox(box)
	if len(items) > 0 {
		if box.menuIdx >= len(items) {
			box.menuIdx = len(items) - 1
		}
		if box.menuIdx < 0 {
			box.menuIdx = 0
		}
	}

	if box.KeysOnly {
		switch key.Name {
		case "esc", "ctrl+c", "ctrl+d":
			return true, "", ErrDialogCancelled
		case "up":
			if len(items) > 0 && box.menuIdx > 0 {
				box.menuIdx--
				return false, "", nil
			}
		case "down":
			if len(items) > 0 && box.menuIdx < len(items)-1 {
				box.menuIdx++
				return false, "", nil
			}
		case "enter":
			if len(items) > 0 {
				return true, items[box.menuIdx].submitText, nil
			}
			if box.AllowEmpty {
				return true, box.Text, nil
			}
		}
		if box.AnyKey && key.Name != "" {
			return true, key.Name, nil
		}
		return false, "", nil
	}

	switch key.Name {
	case "ctrl+c", "ctrl+d":
		if box.Session {
			if box.Text != "" {
				box.pushUndo("clear")
				box.Text = ""
				box.Pos = 0
				box.Anchor = -1
				box.GoalCol = -1
				box.histIdx = -1
				return false, "", nil
			}
			return true, "", io.EOF
		}
		return true, "", ErrDialogCancelled

	case "esc":
		if !box.Session {
			return true, "", ErrDialogCancelled
		}
		return false, "", nil

	case "enter":
		if len(items) > 0 {
			if isChoiceMenu {
				return true, items[box.menuIdx].submitText, nil
			}
			if strings.HasPrefix(box.Text, "/") {
				return true, items[box.menuIdx].submitText, nil
			}
		}
		if box.FreeInput && strings.TrimSpace(box.Text) != "" {
			return true, strings.TrimSpace(box.Text), nil
		}
		choices, _ := box.Snapshot()
		if len(choices) > 0 && len(items) == 0 && !box.FreeInput {
			box.setValidationNote("Keine Treffer (Filter anpassen oder Esc zum Abbrechen)")
			return false, "", nil
		}
		if box.Session && strings.TrimSpace(box.Text) == "" {
			return false, "", nil
		}
		if !box.Session && box.Validate != nil {
			if msg := box.Validate(box.Text); msg != "" {
				box.setValidationNote(msg)
				return false, "", nil
			}
		}
		return true, box.Text, nil

	case "shift+enter", "alt+enter", "ctrl+j":
		choices, _ := box.Snapshot()
		if box.Session || len(choices) == 0 {
			box.clearValidationNote()
			box.Insert("\n")
		}

	case "tab":
		if len(items) > 0 {
			box.clearValidationNote()
			ins := sanitizeBoxText(items[box.menuIdx].insertText)
			box.pushUndo("complete")
			box.Text = ins
			box.Pos = utf8.RuneCountInString(ins)
			box.Anchor = -1
			box.GoalCol = -1
		}

	case "paste":
		box.clearValidationNote()
		if box.Session {
			replaced, pasteErr := i.invokePasteHook(ctx, key.Text)
			if pasteErr != nil {
				box.setValidationNote(fmt.Sprintf("Einfügen fehlgeschlagen: %s", pasteErr.Error()))
			} else if replaced != "" {
				box.Paste(replaced)
			}
		} else {
			box.Paste(key.Text)
		}

	case "char":
		box.clearValidationNote()
		box.Insert(string(key.Rune))
		box.menuIdx = 0
		box.menuScroll = 0

	case "backspace":
		box.clearValidationNote()
		box.Backspace()
		box.menuIdx = 0
		box.menuScroll = 0

	case "delete":
		box.clearValidationNote()
		box.Delete()
		box.menuIdx = 0
		box.menuScroll = 0

	case "ctrl+backspace", "alt+backspace", "ctrl+w":
		box.clearValidationNote()
		box.DeleteWordLeft()
		box.menuIdx = 0
		box.menuScroll = 0

	case "ctrl+delete", "alt+d":
		box.clearValidationNote()
		box.DeleteWordRight()
		box.menuIdx = 0
		box.menuScroll = 0

	case "ctrl+z":
		box.clearValidationNote()
		box.Undo()

	case "ctrl+y", "ctrl+shift+z":
		box.clearValidationNote()
		box.Redo()

	case "left":
		box.MoveLeft(false)
	case "shift+left":
		box.MoveLeft(true)
	case "right":
		box.MoveRight(false)
	case "shift+right":
		box.MoveRight(true)
	case "ctrl+left", "alt+left", "alt+b":
		box.MoveWordLeft(false)
	case "ctrl+shift+left":
		box.MoveWordLeft(true)
	case "ctrl+right", "alt+right", "alt+f":
		box.MoveWordRight(false)
	case "ctrl+shift+right":
		box.MoveWordRight(true)
	case "home":
		box.MoveHome(contentWidth, false)
	case "shift+home":
		box.MoveHome(contentWidth, true)
	case "end":
		box.MoveEnd(contentWidth, false)
	case "shift+end":
		box.MoveEnd(contentWidth, true)
	case "ctrl+home", "ctrl+up":
		if len(items) > 0 && isChoiceMenu {
			box.menuIdx = 0
		} else {
			box.MoveStart(false)
		}
	case "ctrl+shift+home", "ctrl+shift+up":
		box.MoveStart(true)
	case "ctrl+end", "ctrl+down":
		if len(items) > 0 && isChoiceMenu {
			box.menuIdx = len(items) - 1
		} else {
			box.MoveFinish(false)
		}
	case "ctrl+shift+end", "ctrl+shift+down":
		box.MoveFinish(true)

	case "up":
		if len(items) > 0 {
			if box.menuIdx > 0 {
				box.menuIdx--
			}
			return false, "", nil
		}
		if !box.MoveUp(contentWidth, false) && box.Session {
			i.historyUp(box)
		}

	case "shift+up":
		box.MoveUp(contentWidth, true)

	case "down":
		if len(items) > 0 {
			if box.menuIdx < len(items)-1 {
				box.menuIdx++
			}
			return false, "", nil
		}
		if !box.MoveDown(contentWidth, false) && box.Session {
			i.historyDown(box)
		}

	case "shift+down":
		box.MoveDown(contentWidth, true)
	}
	return false, "", nil
}

type readChunk struct {
	data []byte
	err  error
}

type stdinPump struct {
	mu       sync.Mutex
	r        io.Reader
	reqCh    chan struct{}
	resCh    chan readChunk
	inFlight bool
	closed   bool
	leftover []byte
}

func sameReader(a, b io.Reader) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

func newStdinPump(r io.Reader) *stdinPump {
	p := &stdinPump{
		r:     r,
		reqCh: make(chan struct{}, 1),
		resCh: make(chan readChunk, 1),
	}
	go func() {
		defer close(p.resCh)
		if r == nil {
			return
		}
		buf := make([]byte, 256)
		for range p.reqCh {
			n, err := r.Read(buf)
			var cp []byte
			if n > 0 {
				cp = make([]byte, n)
				copy(cp, buf[:n])
			}
			p.resCh <- readChunk{data: cp, err: err}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *stdinPump) requestRead() {
	p.mu.Lock()
	if !p.inFlight && !p.closed {
		p.inFlight = true
		p.reqCh <- struct{}{}
	}
	p.mu.Unlock()
}

func (p *stdinPump) markReceived(err error) {
	p.mu.Lock()
	p.inFlight = false
	if err != nil {
		p.closed = true
	}
	p.mu.Unlock()
}

func (p *stdinPump) isClosed() bool {
	p.mu.Lock()
	c := p.closed
	p.mu.Unlock()
	return c
}

func (p *stdinPump) hasLeftover() bool {
	p.mu.Lock()
	has := len(p.leftover) > 0
	p.mu.Unlock()
	return has
}

func (p *stdinPump) takeLeftover() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.leftover) == 0 {
		return nil
	}
	out := p.leftover
	p.leftover = nil
	return out
}

func (p *stdinPump) putLeftover(data []byte) {
	if len(data) == 0 {
		return
	}
	p.mu.Lock()
	p.leftover = append(append([]byte(nil), data...), p.leftover...)
	p.mu.Unlock()
}

func (i *InputExtension) getPump(r io.Reader) *stdinPump {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.pump != nil && (!i.pump.isClosed() || i.pump.hasLeftover()) && sameReader(i.pump.r, r) {
		return i.pump
	}
	i.pump = newStdinPump(r)
	return i.pump
}

// Run führt einen universellen interaktiven Dialog für box aus.
func (i *InputExtension) Run(ctx context.Context, box *Box) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if box == nil {
		return "", nil
	}
	box.ensureInit()
	box.syncPendingChoices()
	if choices, _ := box.Snapshot(); len(choices) > 0 && box.menuIdx == 0 {
		for idx, ch := range choices {
			if ch.Current {
				box.menuIdx = idx
				break
			}
		}
	}

	u := i.ui()
	scr := i.Screen()
	if box.Session {
		scr.DiscardTrace()
	}

	var restoreFn func()
	if f, ok := u.StdinFile(); ok && u.StdinIsTTY() {
		enableFn := enableRawMode
		if i.rawModeEnable != nil {
			enableFn = i.rawModeEnable
		}
		restoreTermFn := restoreTermios
		if i.rawModeRestore != nil {
			restoreTermFn = i.rawModeRestore
		}
		i.mu.Lock()
		if i.rawModeDepth > 0 {
			i.rawModeDepth++
			i.mu.Unlock()
			restoreFn = func() {
				i.mu.Lock()
				if i.rawModeDepth > 0 {
					i.rawModeDepth--
				}
				i.mu.Unlock()
			}
		} else {
			i.mu.Unlock()
			if st, err := enableFn(f.Fd()); err == nil {
				i.mu.Lock()
				i.rawModeDepth++
				i.mu.Unlock()
				if !isDumbTerm() {
					scr.WriteRaw(termRawEnableSeq)
				}
				restoreFn = func() {
					i.mu.Lock()
					shouldRestore := false
					if i.rawModeDepth > 0 {
						i.rawModeDepth--
						shouldRestore = i.rawModeDepth == 0
					}
					i.mu.Unlock()
					if shouldRestore {
						if !isDumbTerm() {
							scr.WriteRaw(termRawDisableSeq)
						}
						_ = restoreTermFn(f.Fd(), st)
					}
				}
			}
		}
	}
	if restoreFn != nil {
		defer restoreFn()
	}

	cols, rows := u.Size()
	i.mu.Lock()
	prevActiveBox := i.activeBox
	i.activeBox = box
	i.lastCols = cols
	i.lastRows = rows
	i.mu.Unlock()
	defer func() {
		i.mu.Lock()
		if i.activeBox == box {
			i.activeBox = prevActiveBox
		}
		i.mu.Unlock()
	}()

	stopWinch := i.startResizeWatcher(ctx, func() int {
		return scr.DrawnLines()
	})
	defer stopWinch()

	if u != nil {
		u.RefreshBottomBar(box)
	}
	drawCurrent := func() {
		if u != nil && u.RefreshBottomBar(box) && scr.DrawnLines() > 0 {
			scr.Clear()
		}
		c, r := u.Size()
		scr.Draw(i.renderAllLines(box, c, r), false)
		if u != nil {
			u.RedrawBottomBar()
		}
	}
	drawCurrent()

	pump := i.getPump(u.Stdin)

	var pending []byte
	var escTimer *time.Timer
	var escC <-chan time.Time
	defer func() {
		if escTimer != nil {
			escTimer.Stop()
		}
	}()

	handleEvents := func(events []KeyEvent) (bool, string, error) {
		c, _ := u.Size()
		queue := events
		for len(queue) > 0 {
			ev := queue[0]
			var remBytes []byte
			for _, remEv := range queue[1:] {
				remBytes = append(remBytes, remEv.Raw...)
			}
			remBytes = append(remBytes, pending...)
			pending = nil
			queue = nil
			pump.putLeftover(remBytes)

			done, res, err := i.ProcessKey(ctx, box, ev, c)
			if done {
				if err != nil {
					scr.Clear()
			if u != nil {
				u.InvalidateBottomBar()
				u.RefreshBottomBar(box)
			}
					if !box.Session && errors.Is(err, ErrDialogCancelled) {
						scr.DiscardTrace()
					}
					return true, "", err
				}
				if box.Session {
					finalLines := i.renderBoxLines(box, c, true)
					if strings.HasPrefix(strings.TrimSpace(res), "/") {
						scr.Clear()
						scr.SetTrace(finalLines)
					} else {
						scr.Draw(finalLines, true)
					}
				} else {
					scr.Clear()
				}
				if u != nil {
					u.InvalidateBottomBar()
					u.RefreshBottomBar(box)
				}
				return true, res, nil
			}

			if leftover := pump.takeLeftover(); len(leftover) > 0 {
				nextEvents, n := ParseKeys(leftover, false)
				pending = leftover[n:]
				queue = nextEvents
			}
		}
		drawCurrent()
		return false, "", nil
	}

	if leftover := pump.takeLeftover(); len(leftover) > 0 {
		pending = append(pending, leftover...)
		events, n := ParseKeys(pending, false)
		pending = pending[n:]
		if len(events) > 0 {
			if done, res, err := handleEvents(events); done {
				return res, err
			}
		}
		if len(pending) > 0 {
			escTimer = time.NewTimer(30 * time.Millisecond)
			escC = escTimer.C
		}
	}

	pump.requestRead()

	for {
		select {
		case <-ctx.Done():
			pump.putLeftover(pending)
			scr.Clear()
			if !box.Session {
				scr.DiscardTrace()
			}
			return "", ctx.Err()

		case <-i.refreshCh:
			drawCurrent()

		case <-box.refreshCh:
			drawCurrent()

		case <-escC:
			escTimer = nil
			escC = nil
			if len(pending) > 0 {
				events, n := ParseKeys(pending, true)
				pending = pending[n:]
				if len(events) > 0 {
					if done, res, err := handleEvents(events); done {
						return res, err
					}
				}
				if len(pending) > 0 {
					escTimer = time.NewTimer(30 * time.Millisecond)
					escC = escTimer.C
				}
				pump.requestRead()
			}

		case chunk, ok := <-pump.resCh:
			if escTimer != nil {
				escTimer.Stop()
				escTimer = nil
				escC = nil
			}
			if !ok {
				pump.markReceived(io.EOF)
				if len(pending) > 0 {
					events, _ := ParseKeys(pending, true)
					pending = nil
					if done, res, err := handleEvents(events); done {
						return res, err
					}
				}
				scr.Clear()
				return "", io.EOF
			}
			pump.markReceived(chunk.err)
			if len(chunk.data) > 0 {
				pending = append(pending, chunk.data...)
				events, n := ParseKeys(pending, false)
				pending = pending[n:]
				if len(events) > 0 {
					if done, res, err := handleEvents(events); done {
						return res, err
					}
				}
				if len(pending) > 0 {
					escTimer = time.NewTimer(30 * time.Millisecond)
					escC = escTimer.C
				}
			}
			if chunk.err != nil {
				if len(pending) > 0 {
					events, _ := ParseKeys(pending, true)
					pending = nil
					if done, res, err := handleEvents(events); done {
						return res, err
					}
				}
				scr.Clear()
				return "", chunk.err
			}
			pump.requestRead()
		}
	}
}

// Read übernimmt UI.Read im TTY-Modus als interaktive Session-Box
// und fällt bei Non-TTY-Stdin oder Non-TTY-Stdout automatisch auf den Plain-Line-Reader zurück.
func (i *InputExtension) Read(ctx context.Context) (string, error) {
	u := i.ui()
	if u == nil {
		return "", io.EOF
	}
	if !u.TTY() || !u.StdinIsTTY() {
		return u.ReadLine(ctx)
	}
	box := NewBox()
	box.Session = true
	i.mu.Lock()
	if i.hasPrefill {
		box.Text = i.prefillText
		box.Pos = utf8.RuneCountInString(box.Text)
		i.prefillText = ""
		i.hasPrefill = false
	}
	i.mu.Unlock()
	return i.Run(ctx, box)
}

func (i *InputExtension) install() {
	if i == nil {
		return
	}
	u := i.ui()
	if u == nil {
		return
	}
	u.SetMarked(true)
	u.SetReadFunc(i.Read)
	u.SetInputActiveFunc(func() bool {
		return u.TTY() && u.StdinIsTTY()
	})

	i.installMu.Lock()
	defer i.installMu.Unlock()

	i.mu.Lock()
	alreadyInstalled := i.installed
	i.mu.Unlock()
	if alreadyInstalled || !u.TTY() || !u.StdinIsTTY() {
		return
	}

	var origStdout, origStderr io.Writer
	var scr *Screen
	u.WrapWriters(func(stdout, stderr io.Writer) (io.Writer, io.Writer) {
		origStdout = stdout
		origStderr = stderr
		scr = NewScreen(stdout)
		scr.onRedraw = i.Refresh
		scr.onLayout = i.layoutForScreen
		var newStderr io.Writer
		if stderr != nil {
			newStderr = &stderrTraceWriter{screen: scr, errOut: stderr}
		}
		return scr, newStderr
	})

	i.mu.Lock()
	i.origStdout = origStdout
	i.origStderr = origStderr
	i.screen = scr
	i.installed = true
	i.mu.Unlock()
}

func (i *InputExtension) uninstall() {
	if i == nil {
		return
	}
	i.installMu.Lock()
	defer i.installMu.Unlock()

	i.mu.Lock()
	winchStop := i.winchStop
	i.winchStop = nil
	scr := i.screen
	wasInstalled := i.installed
	origStdout := i.origStdout
	origStderr := i.origStderr
	if wasInstalled {
		i.origStdout = nil
		i.origStderr = nil
		i.installed = false
	}
	i.mu.Unlock()

	if winchStop != nil {
		winchStop()
	}
	if scr != nil {
		scr.DiscardTrace()
		scr.Clear()
	}
	u := i.ui()
	if u != nil {
		u.SetInputActiveFunc(nil)
		if wasInstalled {
			u.SwapWriters(origStdout, origStderr)
		}
	}
}

func (i *InputExtension) onKernelStart(_ *core.Call) error {
	i.install()
	return nil
}

func (i *InputExtension) wrapKernelSession(_ *core.Call, next func() error) error {
	defer i.uninstall()
	return next()
}

func (i *InputExtension) onAsking(call *core.Call) error {
	if call == nil {
		return nil
	}
	if isAskingSuppressed(call.Context) {
		call.Result = false
		return nil
	}
	call.Result = i.Asking()
	return nil
}

func (i *InputExtension) onRun(call *core.Call) error {
	if call == nil || call.HasResult() {
		return nil
	}
	if len(call.Args) == 0 {
		return nil
	}
	box, ok := call.Args[0].(*Box)
	if !ok || box == nil {
		return nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := i.Run(ctx, box)
	call.SetResult(res)
	return err
}

func (i *InputExtension) onChatChoose(call *core.Call) error {
	if call == nil || !i.Asking() {
		return nil
	}
	var chats []chat.ChatSummary
	if len(call.Args) > 0 {
		if list, ok := call.Args[0].([]chat.ChatSummary); ok {
			chats = list
		}
	}
	if len(chats) == 0 {
		return nil
	}
	slices.SortFunc(chats, func(a, b chat.ChatSummary) int {
		if c := cmp.Compare(b.Updated.UnixNano(), a.Updated.UnixNano()); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	now := time.Now()
	if i.Store != nil && i.Store.Now != nil {
		now = i.Store.Now()
	}
	choices := make([]Choice, len(chats))
	for idx, c := range chats {
		lbl := strings.TrimSpace(c.Title)
		if lbl == "" {
			lbl = strings.TrimSpace(c.LastInput)
		}
		if lbl == "" {
			lbl = c.Cwd
		}
		lbl = core.SanitizeTerminalText(strings.ReplaceAll(lbl, "\n", " "))
		choices[idx] = Choice{
			Value:       c.ID,
			Label:       sanitizeSingleLine(c.ID),
			Description: chat.Age(now.Sub(c.Updated)) + "  " + lbl,
		}
	}
	box := NewBox()
	box.Label = "Resume chat"
	box.Choices = choices

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	chosen, err := i.Run(ctx, box)
	if err != nil {
		if errors.Is(err, ErrDialogCancelled) {
			if len(call.Args) > 1 {
				if ab, ok := call.Args[1].(*bool); ok && ab != nil {
					*ab = true
				}
			}
			call.SetResult("")
			return nil
		}
		return err
	}
	call.SetResult(chosen)
	return nil
}

// RegisterHooks registriert die Hooks der InputExtension.
func (i *InputExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("kernel.start", -1, i.onKernelStart)
	hooks.Wrap("kernel.session", -1, i.wrapKernelSession)
	hooks.After("input.asking", 0, i.onAsking)
	hooks.Before("input.run", 0, i.onRun)
	hooks.Before("chat.choose", 0, i.onChatChoose)
}

// Register registriert Hooks der InputExtension.
func (i *InputExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	i.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte input-Plugin für die PluginRegistry.
func (i *InputExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "input",
		Meta: core.PluginMeta{
			Description: "Interaktive Scrollback-only Terminal-UI, Dialoge, History und Completions",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("kernel.start", -1, i.onKernelStart)
			reg.Wrap("kernel.session", -1, i.wrapKernelSession)
			reg.After("input.asking", 0, i.onAsking)
			reg.Before("input.run", 0, i.onRun)
			reg.Before("chat.choose", 0, i.onChatChoose)
		},
	}
}

// Dialog-Hilfsfunktionen für andere Extensions (funktionieren sowohl mit InputExtension
// als auch über gemockte input.asking / input.run Hooks).

type suppressAskingContextKey struct{}

// WithAskingSuppressed markiert ctx so, dass interaktive Rückfragen (input.asking) deaktiviert sind.
func WithAskingSuppressed(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, suppressAskingContextKey{}, true)
}

func isAskingSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(suppressAskingContextKey{}).(bool)
	return v
}

func asking(ctx context.Context, hooks *core.HookRegistry, ui *core.UI) bool {
	if isAskingSuppressed(ctx) {
		return false
	}
	if hooks == nil {
		return ui != nil && ui.TTY() && ui.StdinIsTTY()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := hooks.InvokeContext(ctx, "input.asking", func(_ context.Context, _ *core.Call) (any, error) {
		return false, nil
	}, ui)
	if err != nil {
		return false
	}
	b, _ := res.(bool)
	return b
}

func runDialog(ctx context.Context, hooks *core.HookRegistry, ui *core.UI, box *Box) (string, bool, error) {
	if hooks == nil || box == nil {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	box.ensureInit()
	res, err := hooks.InvokeContext(ctx, "input.run", func(_ context.Context, _ *core.Call) (any, error) {
		return "", ErrDialogCancelled
	}, box, ui)
	if err != nil {
		if errors.Is(err, ErrDialogCancelled) || errors.Is(err, io.EOF) {
			return "", true, nil
		}
		return "", false, err
	}
	s, _ := res.(string)
	return s, false, nil
}

// Asking prüft über den Hook "input.asking", ob interaktive Dialoge möglich sind.
func Asking(ctx context.Context, hooks *core.HookRegistry, ui *core.UI) bool {
	return asking(ctx, hooks, ui)
}

// RunDialog führt box über den Hook "input.run" aus und liefert (Ergebnis, Abgebrochen, Fehler).
func RunDialog(ctx context.Context, hooks *core.HookRegistry, ui *core.UI, box *Box) (string, bool, error) {
	return runDialog(ctx, hooks, ui, box)
}
