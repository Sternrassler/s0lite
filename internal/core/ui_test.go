package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestColorsPalette(t *testing.T) {
	want := map[string]string{
		"primary":   "39",
		"highlight": "38;2;180;190;254",
		"muted":     "2",
		"success":   "38;2;166;227;161",
		"error":     "38;2;243;139;168",
		"warning":   "33",
		"red":       "38;2;243;139;168",
		"orange":    "38;2;250;179;135",
		"yellow":    "38;2;249;226;175",
		"green":     "38;2;166;227;161",
		"blue":      "38;2;137;180;250",
		"purple":    "38;2;203;166;247",
		"rule":      "38;2;88;91;112",
		"userbg":    "48;2;52;57;70",
		"bar":       "48;5;243",
	}
	if len(Colors) != len(want) {
		t.Fatalf("Colors Anzahl = %d, erwartet %d", len(Colors), len(want))
	}
	for k, v := range want {
		if Colors[k] != v {
			t.Fatalf("Colors[%q] = %q, erwartet %q", k, Colors[k], v)
		}
	}
}

func TestNumberFormattingAndPromotion(t *testing.T) {
	intCases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{42, "42"},
		{999, "999"},
		{1000, "1.0K"},
		{1049, "1.0K"},
		{1050, "1.1K"},
		{1150, "1.2K"},
		{9949, "9.9K"},
		{9950, "10K"},
		{12345, "12K"},
		{999499, "999K"},
		{999500, "1.0M"},
		{1500000, "1.5M"},
		{999500000, "1.0B"},
		{999500000000, "1.0T"},
		{999500000000000, "1.0Q"},
		{-1050, "-1.1K"},
	}

	for _, tc := range intCases {
		if got := Number(tc.in); got != tc.want {
			t.Errorf("Number(%d) = %q, erwartet %q", tc.in, got, tc.want)
		}
	}

	if got := Number(999.5); got != "1.0K" {
		t.Fatalf("Number(999.5) = %q, erwartet \"1.0K\"", got)
	}
	if got := Number(999.4); got != "999" {
		t.Fatalf("Number(999.4) = %q, erwartet \"999\"", got)
	}
}

func TestUIPaintWriteFailAndClear(t *testing.T) {
	var stdout, stderr bytes.Buffer
	tty := false
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return tty })

	if got := ui.Paint("hallo", "green", true); got != "hallo" {
		t.Fatalf("Paint ohne TTY = %q, erwartet \"hallo\"", got)
	}

	tty = true
	gotTTY := ui.Paint("hallo", "green", true)
	wantTTY := "\x1b[1;38;2;166;227;161mhallo\x1b[0m"
	if gotTTY != wantTTY {
		t.Fatalf("Paint mit TTY = %q, erwartet %q", gotTTY, wantTTY)
	}

	// Write mit Marked=false entfernt Mark-/Cut-Sequenzen
	tty = false
	stdout.Reset()
	ui.Write("\x1b_mark1\x1b\\sichtbar\x1b_\x1b\\", WriteOptions{Marked: false})
	if stdout.String() != "sichtbar" {
		t.Fatalf("Write Marked=false = %q, erwartet \"sichtbar\"", stdout.String())
	}

	// Write mit Marked=true behält Mark und Cut bei
	stdout.Reset()
	ui.Write("inhalt", WriteOptions{Marked: true, Mark: "sec"})
	wantMarked := "\x1b_sec\x1b\\inhalt\x1b_\x1b\\"
	if stdout.String() != wantMarked {
		t.Fatalf("Write Marked=true = %q, erwartet %q", stdout.String(), wantMarked)
	}

	// Fail auf Stderr
	ui.Fail(errors.New("kaputt"))
	if stderr.String() != "Error: kaputt\n" {
		t.Fatalf("Fail Ausgabe = %q, erwartet \"Error: kaputt\\n\"", stderr.String())
	}

	// Clear im TTY-Modus
	tty = true
	stdout.Reset()
	ui.Clear()
	if stdout.String() != "\x1b[2J\x1b[H" {
		t.Fatalf("Clear Ausgabe = %q", stdout.String())
	}
}

func TestUIReadPipeWithoutReadAheadAndCancel(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe fehlgeschlagen: %v", err)
	}
	defer r.Close()
	defer w.Close()

	if _, err := io.WriteString(w, "erste zeile\nzweite zeile\n"); err != nil {
		t.Fatal(err)
	}

	ui := NewUI(r, io.Discard, io.Discard, func() bool { return false })
	line1, err := ui.Read(context.Background())
	if err != nil {
		t.Fatalf("Read(1) Fehler: %v", err)
	}
	if line1 != "erste zeile" {
		t.Fatalf("Read(1) = %q, erwartet \"erste zeile\"", line1)
	}

	// Direktes Lesen aus r muss noch exakt "zweite zeile\n" vorfinden (kein Vorauspuffern).
	rest := make([]byte, len("zweite zeile\n"))
	if _, err := io.ReadFull(r, rest); err != nil {
		t.Fatalf("direktes Lesen der Folgezeile aus Pipe fehlgeschlagen: %v", err)
	}
	if string(rest) != "zweite zeile\n" {
		t.Fatalf("Rest in Pipe = %q, erwartet \"zweite zeile\\n\"", string(rest))
	}

	// Context-Abbruch während blockierendem Read
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = ui.Read(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Read nach Timeout = %v, erwartet context.DeadlineExceeded", err)
	}
}
