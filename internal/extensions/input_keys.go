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

var csiFinalKeys = map[byte]string{
	'A': "up",
	'B': "down",
	'C': "right",
	'D': "left",
	'H': "home",
	'F': "end",
	'P': "f1",
	'Q': "f2",
	'R': "f3",
	'S': "f4",
}

var csiTildeKeys = map[int]string{
	1:  "home",
	3:  "delete",
	4:  "end",
	7:  "home",
	8:  "end",
	11: "f1",
	12: "f2",
	13: "f3",
	14: "f4",
	15: "f5",
	17: "f6",
	18: "f7",
	19: "f8",
	20: "f9",
	21: "f10",
	23: "f11",
	24: "f12",
}

func csiModifier(params []int) int {
	if len(params) >= 2 && params[1] > 0 {
		return params[1]
	}
	return 1
}

func parseCSITilde(params []int, seq string) KeyEvent {
	if len(params) == 0 {
		return KeyEvent{Raw: seq}
	}
	if params[0] == 27 && len(params) >= 3 {
		// xterm modifyOtherKeys: ESC [ 27 ; mod ; code ~
		return keyFromCodepoint(params[2], params[1], seq)
	}
	mod := csiModifier(params)
	if name, ok := csiTildeKeys[params[0]]; ok {
		return KeyEvent{Name: modNamePrefix(mod) + name, Raw: seq}
	}
	return KeyEvent{Name: fmt.Sprintf("%scsi-%d", modNamePrefix(mod), params[0]), Raw: seq}
}

func isKittyReleaseFinal(final byte) bool {
	if _, ok := csiFinalKeys[final]; ok {
		return true
	}
	return final == 'Z' || final == '~' || final == 'u'
}

func parseCSISequence(seq string) (KeyEvent, bool) {
	if len(seq) < 3 {
		return KeyEvent{}, false
	}
	final := seq[len(seq)-1]
	paramRaw := seq[2 : len(seq)-1]
	repeat, release := parseKittyEventType(paramRaw)
	if release && isKittyReleaseFinal(final) {
		// Kitty-Release-Events (:3) verwerfen.
		return KeyEvent{Name: ""}, true
	}

	params := parseCSIParams(paramRaw)
	var ev KeyEvent
	if base, ok := csiFinalKeys[final]; ok {
		ev = KeyEvent{Name: modNamePrefix(csiModifier(params)) + base, Raw: seq}
	} else {
		switch final {
		case 'Z':
			ev = KeyEvent{Name: "shift+tab", Raw: seq}
		case '~':
			ev = parseCSITilde(params, seq)
		case 'u':
			if len(params) == 0 {
				return KeyEvent{Raw: seq}, true
			}
			ev = keyFromCodepoint(params[0], csiModifier(params), seq)
		default:
			return KeyEvent{Raw: seq}, true
		}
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
		code += 'a' - 'A'
	}
	if code >= 'a' && code <= 'z' {
		return KeyEvent{Name: modNamePrefix(mod) + string(rune(code)), Raw: raw}
	}
	return KeyEvent{Name: fmt.Sprintf("%scode-%d", modNamePrefix(mod), code), Raw: raw}
}

var controlByteKeys = map[byte]string{
	0x03: "ctrl+c",
	0x04: "ctrl+d",
	0x08: "backspace",
	0x09: "tab",
	0x0a: "ctrl+j",
	0x0d: "enter",
	0x7f: "backspace",
}

func ss3KeyName(ch byte) (string, bool) {
	if ch == 'M' {
		return "enter", true
	}
	name, ok := csiFinalKeys[ch]
	return name, ok
}

func parseBracketedPaste(rem []byte, flushESC bool) (ev KeyEvent, consumed int, matched bool, needMore bool) {
	const pasteStart = "\x1b[200~"
	const pasteEnd = "\x1b[201~"

	if len(rem) < len(pasteStart) && strings.HasPrefix(pasteStart, string(rem)) {
		if !flushESC {
			return KeyEvent{}, 0, true, true
		}
		return KeyEvent{}, 0, false, false
	}
	if len(rem) < len(pasteStart) || string(rem[:len(pasteStart)]) != pasteStart {
		return KeyEvent{}, 0, false, false
	}
	endIdx := strings.Index(string(rem[len(pasteStart):]), pasteEnd)
	if endIdx < 0 {
		if !flushESC {
			return KeyEvent{}, 0, true, true
		}
		// Bei EOF/Flush Rest als Paste verarbeiten
		payload := normalizePasteText(string(rem[len(pasteStart):]))
		return KeyEvent{Name: "paste", Text: payload, Raw: string(rem)}, len(rem), true, false
	}
	rawPayload := string(rem[len(pasteStart) : len(pasteStart)+endIdx])
	total := len(pasteStart) + endIdx + len(pasteEnd)
	return KeyEvent{
		Name: "paste",
		Text: normalizePasteText(rawPayload),
		Raw:  string(rem[:total]),
	}, total, true, false
}

func parseCSIBuffer(rem []byte, flushESC bool) (ev KeyEvent, hasEvent bool, consumed int, needMore bool) {
	if pasteEv, pasteConsumed, matched, more := parseBracketedPaste(rem, flushESC); matched {
		if more {
			return KeyEvent{}, false, 0, true
		}
		return pasteEv, true, pasteConsumed, false
	}
	j := 2
	for j < len(rem) && rem[j] >= 0x30 && rem[j] <= 0x3f {
		j++
	}
	for j < len(rem) && rem[j] >= 0x20 && rem[j] <= 0x2f {
		j++
	}
	if j >= len(rem) {
		if !flushESC {
			return KeyEvent{}, false, 0, true
		}
		return KeyEvent{Name: "esc", Raw: string(rem)}, true, len(rem), false
	}
	if rem[j] >= 0x40 && rem[j] <= 0x7e {
		parsed, ok := parseCSISequence(string(rem[:j+1]))
		return parsed, ok && parsed.Name != "", j + 1, false
	}
	return KeyEvent{}, false, 2, false
}

func parseEscapeSequence(rem []byte, flushESC bool) (ev KeyEvent, hasEvent bool, consumed int, needMore bool) {
	if len(rem) < 2 {
		if !flushESC {
			return KeyEvent{}, false, 0, true
		}
		return KeyEvent{Name: "esc", Raw: "\x1b"}, true, 1, false
	}
	switch next := rem[1]; next {
	case '[':
		return parseCSIBuffer(rem, flushESC)
	case 'O':
		if len(rem) < 3 {
			if !flushESC {
				return KeyEvent{}, false, 0, true
			}
			return KeyEvent{Name: "esc", Raw: string(rem)}, true, len(rem), false
		}
		ch := rem[2]
		seq := string(rem[:3])
		if name, ok := ss3KeyName(ch); ok {
			return KeyEvent{Name: name, Raw: seq}, true, 3, false
		}
		return KeyEvent{Name: "alt+" + strings.ToLower(string(ch)), Raw: seq}, true, 3, false
	case '\r', '\n':
		return KeyEvent{Name: "alt+enter", Raw: string(rem[:2])}, true, 2, false
	case 0x7f, 0x08:
		return KeyEvent{Name: "alt+backspace", Raw: string(rem[:2])}, true, 2, false
	default:
		if next >= 0x20 && next < 0x7f {
			return KeyEvent{
				Name: "alt+" + strings.ToLower(string(rune(next))),
				Raw:  string(rem[:2]),
			}, true, 2, false
		}
		return KeyEvent{Name: "esc", Raw: "\x1b"}, true, 1, false
	}
}

func parseSingleByteOrRune(rem []byte, flushESC bool) (ev KeyEvent, hasEvent bool, consumed int, needMore bool) {
	b := rem[0]
	if name, ok := controlByteKeys[b]; ok {
		return KeyEvent{Name: name, Raw: string(rem[:1])}, true, 1, false
	}
	if b >= 0x01 && b <= 0x1a {
		return KeyEvent{
			Name: "ctrl+" + string(rune('a'+b-1)),
			Raw:  string(rem[:1]),
		}, true, 1, false
	}
	if b < 0x20 {
		return KeyEvent{}, false, 1, false
	}
	if !utf8.FullRune(rem) && !flushESC {
		return KeyEvent{}, false, 0, true
	}
	r, size := utf8.DecodeRune(rem)
	if (r == utf8.RuneError && size == 1) || (r >= 0x80 && r <= 0x9f) {
		return KeyEvent{}, false, size, false
	}
	return KeyEvent{
		Name: "char",
		Rune: r,
		Raw:  string(rem[:size]),
	}, true, size, false
}

// ParseKeys parst rohe Terminal-Eingabebytes (ANSI, xterm modifyOtherKeys, kitty CSI u,
// Bracketed Paste, UTF-8) in KeyEvents. Bei flushESC == false bleiben unvollständige
// Escape-/Paste-/UTF-8-Sequenzen am Ende von buf für das nächste Chunk unkonsumiert.
func ParseKeys(buf []byte, flushESC bool) ([]KeyEvent, int) {
	var events []KeyEvent
	i := 0
	for i < len(buf) {
		var (
			ev       KeyEvent
			hasEvent bool
			consumed int
			needMore bool
		)
		if buf[i] == 0x1b {
			ev, hasEvent, consumed, needMore = parseEscapeSequence(buf[i:], flushESC)
		} else {
			ev, hasEvent, consumed, needMore = parseSingleByteOrRune(buf[i:], flushESC)
		}
		if needMore {
			return events, i
		}
		if hasEvent {
			events = append(events, ev)
		}
		i += consumed
	}
	return events, i
}

// Choice repräsentiert eine Auswahloption in Box-Dialogen.
