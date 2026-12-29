package termtext

import "strings"

func needsControlSequenceStrip(s string, allowCR bool) bool {
	for i := range len(s) {
		b := s[i]
		if (b < 0x20 && b != '\n' && b != '\t' && (!allowCR || b != '\r')) || b == 0x7f || b == 0xc2 {
			return true
		}
	}
	return false
}

func isSafeSGRSequence(seq string) bool {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' || seq[len(seq)-1] != 'm' {
		return false
	}
	for i := 2; i < len(seq)-1; i++ {
		ch := seq[i]
		if (ch < '0' || ch > '9') && ch != ';' {
			return false
		}
	}
	return true
}

// StripControlSequences entfernt Terminal-Steuersequenzen (CSI, OSC, DCS, PM, SOS,
// verschachtelte/unvollständige APC, 2-Byte-/nF-ESC-Sequenzen, 8-Bit-C1-Steuerzeichen
// in UTF-8 sowie C0-Steuerzeichen außer \n und \t und DEL). Wenn allowSGRAndCR gesetzt
// ist, bleiben reine SGR-Farbsequenzen und \r erhalten.
func StripControlSequences(s string, allowSGRAndCR bool) string {
	if !needsControlSequenceStrip(s, allowSGRAndCR) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if i+1 >= len(s) {
				break
			}
			end := skipEscForStrip(s, i, allowSGRAndCR, &b)
			i = end
			continue
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			i = SkipC1Sequence(s, i)
			continue
		}
		if (s[i] < 0x20 && s[i] != '\n' && s[i] != '\t' && (!allowSGRAndCR || s[i] != '\r')) || s[i] == 0x7f {
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func skipEscForStrip(s string, i int, allowSGR bool, b *strings.Builder) int {
	end, isSGR, _ := SkipEscapeSequence(s, i)
	if allowSGR && isSGR && isSafeSGRSequence(s[i:end]) {
		b.WriteString(s[i:end])
	}
	return end
}

// SkipEscapeSequence überspringt eine bei start (s[start] == 0x1b) beginnende ESC-Sequenz
// und meldet zusätzlich, ob es sich um eine SGR-Sequenz bzw. einen SGR-Reset handelt.
func SkipEscapeSequence(s string, start int) (end int, isSGR bool, isResetSGR bool) {
	if start+1 >= len(s) {
		return len(s), false, false
	}
	switch s[start+1] {
	case '[':
		end = SkipCSIPayload(s, start+2)
		if end > start+2 && s[end-1] == 'm' {
			seq := s[start:end]
			return end, true, seq == "\x1b[0m" || seq == "\x1b[m"
		}
		return end, false, false
	case ']':
		return SkipStringTerminated(s, start+2, true), false, false
	case '_':
		return SkipNestedAPC(s, start+2), false, false
	case 'P', 'X', '^':
		return SkipStringTerminated(s, start+2, false), false, false
	default:
		j := start + 1
		for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
			j++
		}
		if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
			return j + 1, false, false
		}
		return start + 2, false, false
	}
}

// SkipC1Sequence überspringt eine 8-Bit-C1-Steuersequenz in UTF-8 (0xC2 0x80..0x9F).
func SkipC1Sequence(s string, start int) int {
	if start+1 >= len(s) {
		return len(s)
	}
	switch s[start+1] {
	case 0x9b:
		return SkipCSIPayload(s, start+2)
	case 0x9d:
		return SkipStringTerminated(s, start+2, true)
	case 0x9f:
		return SkipNestedAPC(s, start+2)
	case 0x90, 0x98, 0x9e:
		return SkipStringTerminated(s, start+2, false)
	default:
		return start + 2
	}
}

// SkipNestedAPC überspringt den Payload einer APC-Sequenz inkl. verschachtelter Blöcke.
func SkipNestedAPC(s string, start int) int {
	depth := 1
	for i := start; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) {
			switch s[i+1] {
			case '_':
				depth++
				i += 2
				continue
			case '\\':
				depth--
				i += 2
				if depth == 0 {
					return i
				}
				continue
			}
		}
		if s[i] == 0xc2 && i+1 < len(s) {
			switch s[i+1] {
			case 0x9f:
				depth++
				i += 2
				continue
			case 0x9c:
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
}

// SkipCSIPayload überspringt Parameter-, Intermediate- und Final-Bytes einer CSI-Sequenz.
func SkipCSIPayload(s string, start int) int {
	i := start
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
}

// SkipStringTerminated überspringt String-terminierte Escape-Payloads (OSC, DCS, SOS, PM).
func SkipStringTerminated(s string, start int, allowBEL bool) int {
	for i := start; i < len(s); i++ {
		if allowBEL && s[i] == 0x07 {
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
}

// SanitizeTerminalText entfernt Terminal-Steuersequenzen außer \n und \t.
func SanitizeTerminalText(s string) string {
	return StripControlSequences(s, false)
}

// SanitizeSingleLine entfernt Terminal-Steuersequenzen und ersetzt \n sowie \t durch Leerzeichen.
func SanitizeSingleLine(s string) string {
	cleaned := SanitizeTerminalText(s)
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\t", " ")
	return cleaned
}

// SanitizeSingleLineTrimmed bereinigt s einzeilig via SanitizeSingleLine und entfernt Rand-Leerzeichen.
func SanitizeSingleLineTrimmed(s string) string {
	return strings.TrimSpace(SanitizeSingleLine(s))
}
