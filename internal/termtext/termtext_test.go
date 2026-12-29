package termtext

import (
	"reflect"
	"testing"
)

func TestSanitizeAndStripControlSequences(t *testing.T) {
	raw := "Hallo\x1b[31mRot\x1b[0m\x1b]0;Titel\x07\x1b_APC\x1b_nested\x1b\\end\x1b\\\nTab\tEnde\x00\x7f"
	if got := SanitizeTerminalText(raw); got != "HalloRot\nTab\tEnde" {
		t.Fatalf("SanitizeTerminalText = %q", got)
	}
	if got := StripControlSequences("A\x1b[1;32mB\x1b[0m\rC\x1b[2JD", true); got != "A\x1b[1;32mB\x1b[0m\rCD" {
		t.Fatalf("StripControlSequences(allowSGRAndCR) = %q", got)
	}
	if got := SanitizeSingleLineTrimmed("  \x1b[31mZeile1\nZeile2\tEnde\x1b[0m  "); got != "Zeile1 Zeile2 Ende" {
		t.Fatalf("SanitizeSingleLineTrimmed = %q", got)
	}
}

func TestCellsAndRuneDisplayWidth(t *testing.T) {
	if got := Cells("\x1b[32mHi 世界🚀\x1b[0m"); got != 9 {
		t.Fatalf("Cells = %d, want 9", got)
	}
	if got := Cells("ab\bc"); got != 2 {
		t.Fatalf("Cells backspace = %d, want 2", got)
	}
}

func TestWrapSpansAndWrapTextConsistency(t *testing.T) {
	input := "eins zwei drei\n\nlangeswort12345 ok"
	spans := WrapSpans(input, 10)
	lines := WrapText(input, 10)
	wantLines := []string{"eins zwei", "drei", "", "langeswort", "12345 ok"}
	if !reflect.DeepEqual(lines, wantLines) {
		t.Fatalf("WrapText = %#v, want %#v", lines, wantLines)
	}
	if len(spans) != len(wantLines) {
		t.Fatalf("len(WrapSpans) = %d, want %d", len(spans), len(wantLines))
	}
	runes := []rune(input)
	for i, sp := range spans {
		if got := string(runes[sp.RuneStart:sp.RuneEnd]); got != sp.Text {
			t.Fatalf("span[%d] rune slice %q != Text %q (%+v)", i, got, sp.Text, sp)
		}
	}
}
