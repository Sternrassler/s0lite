package tui

import (
	"context"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"strings"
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
var ErrDialogCancelled = core.ErrDialogCancelled

// KeyEvent beschreibt eine geparste Tastatur- oder Paste-Eingabe.
type KeyEvent = core.KeyEvent

// KeyHandler verarbeitet ein KeyEvent auf einer Box und meldet per Rückgabewert, ob es konsumiert wurde.
type KeyHandler func(ctx context.Context, box *Box, key KeyEvent) bool

// cut kürzt line auf höchstens width sichtbare Spalten (mit "…"),
// erhält ANSI-Sequenzen sowie Text nach CutSequence (ui.Cut).
func cut(line string, width int) string {
	if width <= 0 {
		return ""
	}
	head := line
	tail := ""
	if idx := strings.LastIndex(line, CutSequence); idx >= 0 {
		head = line[:idx]
		tail = line[idx:]
	}
	tailWidth := termtext.Cells(tail)
	if termtext.Cells(head)+tailWidth <= width {
		return line
	}
	avail := width - tailWidth
	if avail <= 0 {
		if strings.HasPrefix(tail, CutSequence) {
			return CutSequence + cut(tail[len(CutSequence):], width)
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
			end, isSGR, isReset := termtext.SkipEscapeSequence(head, i)
			seq := head[i:end]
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
			end := termtext.SkipC1Sequence(head, i)
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(head[i:])
		rw := termtext.RuneDisplayWidth(r)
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
