package extensions

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Sternrassler/s0lite/internal/core"
)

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
