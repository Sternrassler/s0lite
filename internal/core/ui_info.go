package core

import (
	"strings"
	"unicode/utf8"
)

// InfoSection beschreibt einen benannten Abschnitt der Diagnoseausgabe (z. B. /info).
type InfoSection struct {
	Title string
	Lines []string
}

func skipC1Sequence(s string, start int) int {
	if start+1 >= len(s) {
		return len(s)
	}
	switch s[start+1] {
	case 0x9b:
		return skipCSIPayload(s, start+2)
	case 0x9d:
		return skipStringTerminated(s, start+2, true)
	case 0x9f:
		return skipNestedAPC(s, start+2)
	case 0x90, 0x98, 0x9e:
		return skipStringTerminated(s, start+2, false)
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
			i, _, _ = skipEscapeSequence(text, i)
			continue
		}
		if text[i] == 0xc2 && i+1 < len(text) && text[i+1] >= 0x80 && text[i+1] <= 0x9f {
			i = skipC1Sequence(text, i)
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '\b' {
			w--
		} else {
			w += runeDisplayWidth(r)
		}
		i += size
	}
	return w
}

// WrapText bricht text an Wortgrenzen (Leerzeichen) auf höchstens width sichtbare Spalten um.
// Hinweis: Der Paketname core.Wrap ist bereits durch hooks.go (Wrap-Hook) belegt.
func WrapText(text string, width int) []string {
	if width <= 0 {
		width = 1
	}
	logicalLines := strings.Split(text, "\n")
	var out []string

	for _, logical := range logicalLines {
		if logical == "" {
			out = append(out, "")
			continue
		}

		segStartByte := 0
		lastSpaceByte := -1
		curWidth := 0

		for i := 0; i < len(logical); {
			if logical[i] == 0x1b {
				i, _, _ = skipEscapeSequence(logical, i)
				continue
			}
			if logical[i] == 0xc2 && i+1 < len(logical) && logical[i+1] >= 0x80 && logical[i+1] <= 0x9f {
				i = skipC1Sequence(logical, i)
				continue
			}
			r, size := utf8.DecodeRuneInString(logical[i:])
			rw := runeDisplayWidth(r)
			if rw < 0 {
				rw = 0
			}

			if curWidth+rw > width && curWidth > 0 {
				if r == ' ' && lastSpaceByte < segStartByte {
					if i+size < len(logical) {
						out = append(out, logical[segStartByte:i])
						segStartByte = i + size
						curWidth = 0
						lastSpaceByte = -1
						i += size
						continue
					}
					out = append(out, logical[segStartByte:i])
					segStartByte = i
					curWidth = rw
					lastSpaceByte = i
					i += size
					continue
				}
				if lastSpaceByte >= segStartByte {
					out = append(out, logical[segStartByte:lastSpaceByte])
					segStartByte = lastSpaceByte + 1
					lastSpaceByte = -1
					curWidth = Cells(logical[segStartByte:i])
					if curWidth+rw > width && curWidth > 0 {
						out = append(out, logical[segStartByte:i])
						segStartByte = i
						curWidth = 0
					}
				} else {
					out = append(out, logical[segStartByte:i])
					segStartByte = i
					curWidth = 0
				}
			}

			if r == ' ' {
				lastSpaceByte = i
			}
			curWidth += rw
			i += size
		}

		if segStartByte <= len(logical) {
			out = append(out, logical[segStartByte:])
		}
	}

	if len(out) == 0 {
		out = append(out, "")
	}
	return out
}

// Wrap bricht text an Wortgrenzen (Leerzeichen) auf höchstens width sichtbare Spalten um.
func (u *UI) Wrap(text string, width int) []string {
	return WrapText(text, width)
}
