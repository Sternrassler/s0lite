package core

import (
	"github.com/Sternrassler/s0lite/internal/termtext"
	"slices"
	"testing"
)

func TestInfoSectionAndCellsWrap(t *testing.T) {
	sec := InfoSection{
		Title: "Memory",
		Lines: []string{"Enabled: true"},
	}
	if sec.Title != "Memory" || !slices.Equal(sec.Lines, []string{"Enabled: true"}) {
		t.Fatalf("InfoSection unerwartet: %#v", sec)
	}

	// Cells: ANSI/OSC/APC/C1 = 0, CJK/Emoji = 2, Combining = 0, Backspace = -1
	if got := termtext.Cells("abc"); got != 3 {
		t.Fatalf("termtext.Cells(abc) = %d, erwartet 3", got)
	}
	if got := termtext.Cells("\x1b[31mrot\x1b[0m\x1b]8;;https://example.org\x1b\\x\x1b]8;;\x1b\\"); got != 4 {
		t.Fatalf("Cells mit ANSI/OSC = %d, erwartet 4", got)
	}
	if got := termtext.Cells("\x1b_mark\x1b\\hi\x1b_\x1b\\"); got != 2 {
		t.Fatalf("Cells mit APC = %d, erwartet 2", got)
	}
	if got := termtext.Cells("\u009b31mrot\u009b0m\u009d52;c;YWJj\u009c\u009fapc\u009c"); got != 3 {
		t.Fatalf("Cells mit C1 = %d, erwartet 3", got)
	}
	if got := termtext.Cells("日本🚀"); got != 6 {
		t.Fatalf("termtext.Cells(日本🚀) = %d, erwartet 6", got)
	}
	if got := termtext.Cells("e\u0301"); got != 1 {
		t.Fatalf("termtext.Cells(e\\u0301) = %d, erwartet 1", got)
	}
	if got := termtext.Cells("abc\b"); got != 2 {
		t.Fatalf("termtext.Cells(abc\\b) = %d, erwartet 2", got)
	}
	if got := termtext.Cells("\b"); got != -1 {
		t.Fatalf("termtext.Cells(\\b) = %d, erwartet -1", got)
	}

	// WrapText & UI.Wrap: Wortumbruch, Überlange Wörter, Leerzeilen, ANSI und breite Zeichen
	if got := termtext.WrapText("", 10); !slices.Equal(got, []string{""}) {
		t.Fatalf("termtext.WrapText(\"\", 10) = %#v", got)
	}
	if got := termtext.WrapText("ab", 0); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("termtext.WrapText(ab, 0) = %#v", got)
	}
	if got := termtext.WrapText("hello world foo", 7); !slices.Equal(got, []string{"hello", "world", "foo"}) {
		t.Fatalf("termtext.WrapText(hello world foo, 7) = %#v", got)
	}
	if got := termtext.WrapText("abcdefgh", 5); !slices.Equal(got, []string{"abcde", "fgh"}) {
		t.Fatalf("termtext.WrapText(abcdefgh, 5) = %#v", got)
	}
	if got := termtext.WrapText("a\n\nb", 10); !slices.Equal(got, []string{"a", "", "b"}) {
		t.Fatalf("termtext.WrapText(a\\n\\nb, 10) = %#v", got)
	}
	if got := termtext.WrapText("日本語test", 5); !slices.Equal(got, []string{"日本", "語tes", "t"}) {
		t.Fatalf("termtext.WrapText(日本語test, 5) = %#v", got)
	}
	if got := termtext.WrapText("\x1b[31mhello\x1b[0m world", 7); !slices.Equal(got, []string{"\x1b[31mhello\x1b[0m", "world"}) {
		t.Fatalf("WrapText mit ANSI = %#v", got)
	}
	var nilUI *UI
	if got := nilUI.Wrap("hello world", 7); !slices.Equal(got, []string{"hello", "world"}) {
		t.Fatalf("(*UI)(nil).Wrap(hello world, 7) = %#v", got)
	}
}
