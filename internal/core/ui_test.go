package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{-0.4, "0"},
		{-0.49, "0"},
		{-0.5, "-1"},
		{math.Copysign(0, -1), "0"},
		{-999.5, "-1.0K"},
	} {
		if got := Number(tc.in); got != tc.want {
			t.Errorf("Number(%v) = %q, erwartet %q", tc.in, got, tc.want)
		}
	}

	// uint64-Obergrenze ohne Additions-Überlauf prüfen
	if got := Number(uint64(math.MaxUint64)); got != "18447Q" {
		t.Fatalf("Number(MaxUint64) = %q, erwartet \"18447Q\"", got)
	}
	if got := Number(uint64(18446499999999999999)); got != "18446Q" {
		t.Fatalf("Number(18446499999999999999) = %q, erwartet \"18446Q\"", got)
	}
	if got := Number(uint64(18446500000000000000)); got != "18447Q" {
		t.Fatalf("Number(18446500000000000000) = %q, erwartet \"18447Q\"", got)
	}
	if got := Number(int64(math.MinInt64)); got != "-9223Q" {
		t.Fatalf("Number(MinInt64) = %q, erwartet \"-9223Q\"", got)
	}
}

func TestUIPaintWriteFailAndClear(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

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

	// Write mit Marked=true behält Mark und Cut bei und rahmt gefärbten Inhalt sauber ein
	stdout.Reset()
	ui.Write("inhalt", WriteOptions{Marked: true, Mark: "sec"})
	wantMarked := "\x1b_sec\x1b\\inhalt\x1b_\x1b\\"
	if stdout.String() != wantMarked {
		t.Fatalf("Write Marked=true = %q, erwartet %q", stdout.String(), wantMarked)
	}

	tty = true
	stdout.Reset()
	ui.Write("inhalt", WriteOptions{Color: "green", Bold: true, Marked: true, Mark: "sec"})
	wantMarkedColored := "\x1b_sec\x1b\\\x1b[1;38;2;166;227;161minhalt\x1b[0m\x1b_\x1b\\"
	if stdout.String() != wantMarkedColored {
		t.Fatalf("Write Marked+Color = %q, erwartet %q", stdout.String(), wantMarkedColored)
	}
	tty = false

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

func TestUIWriteStripsMalformedAndNestedAPC(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "unvollstaendiges APC vor Mark mit ANSI-Steuerzeichen",
			in:   "ok\x1b_unvollstaendig\x1b_mark\x1b\\\x1b[31minjected\x1b[0m\x1b_\x1b\\",
			want: "ok",
		},
		{
			name: "verschachteltes APC",
			in:   "A\x1b_outer\x1b_inner\x1b\\\x1b[31mhidden\x1b[0m\x1b\\B",
			want: "AB",
		},
		{
			name: "nicht terminiertes APC am Ende",
			in:   "vor\x1b_offen\x1b[31mrot\x1b[0m",
			want: "vor",
		},
		{
			name: "verwaistes ST",
			in:   "A\x1b\\B",
			want: "AB",
		},
	}

	for _, tc := range cases {
		stdout.Reset()
		ui.Write(tc.in, WriteOptions{Marked: false})
		got := stdout.String()
		if got != tc.want {
			t.Errorf("%s: Write = %q, erwartet %q", tc.name, got, tc.want)
		}
		if strings.Contains(got, "\x1b") {
			t.Errorf("%s: Ausgabe enthält unerlaubte ESC-Sequenz: %q", tc.name, got)
		}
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

func TestUIReadFallbackCancelPreservesSubsequentInput(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	ui := NewUI(pr, io.Discard, io.Discard, func() bool { return false })

	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel1()
	if _, err := ui.Read(ctx1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("erstes Read nach Timeout = %v, erwartet context.DeadlineExceeded", err)
	}

	// Nach dem Abbruch geschriebene Zeile darf nicht von einer verlassenen Goroutine verschluckt werden.
	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, "zeile-nach-abbruch\n")
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("Schreiben in Pipe fehlgeschlagen: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Schreiben in Pipe blockierte unerwartet")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	got1, err := ui.Read(ctx2)
	if err != nil {
		t.Fatalf("zweites Read Fehler: %v", err)
	}
	if got1 != "zeile-nach-abbruch" {
		t.Fatalf("zweites Read = %q, erwartet \"zeile-nach-abbruch\"", got1)
	}

	// Nachfolgende Zeile muss ebenfalls vollständig und geordnet ankommen.
	go func() {
		_, _ = io.WriteString(pw, "zweite-zeile\n")
	}()
	ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
	defer cancel3()
	got2, err := ui.Read(ctx3)
	if err != nil {
		t.Fatalf("drittes Read Fehler: %v", err)
	}
	if got2 != "zweite-zeile" {
		t.Fatalf("drittes Read = %q, erwartet \"zweite-zeile\"", got2)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) {
	return f(p)
}

type sliceReader []io.Reader

func (s sliceReader) Read(p []byte) (int, error) {
	if len(s) == 0 {
		return 0, io.EOF
	}
	return s[0].Read(p)
}

type interfaceWrapReader struct {
	r io.Reader
}

func (w interfaceWrapReader) Read(p []byte) (int, error) {
	return w.r.Read(p)
}

func TestUIReadNonComparableReadersAfterCancel(t *testing.T) {
	cases := []struct {
		name       string
		makeReader func(*io.PipeReader) io.Reader
	}{
		{
			name: "func-reader",
			makeReader: func(pr *io.PipeReader) io.Reader {
				return readerFunc(pr.Read)
			},
		},
		{
			name: "slice-reader",
			makeReader: func(pr *io.PipeReader) io.Reader {
				return sliceReader{pr}
			},
		},
		{
			name: "interface-wrap-reader",
			makeReader: func(pr *io.PipeReader) io.Reader {
				return interfaceWrapReader{r: readerFunc(pr.Read)}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr1, pw1 := io.Pipe()
			defer pr1.Close()
			defer pw1.Close()

			ui := NewUI(tc.makeReader(pr1), io.Discard, io.Discard, func() bool { return false })

			ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel1()
			if _, err := ui.Read(ctx1); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("erstes Read nach Timeout = %v, erwartet context.DeadlineExceeded", err)
			}

			writeDone := make(chan error, 1)
			go func() {
				_, err := io.WriteString(pw1, "nach-abbruch\n")
				writeDone <- err
			}()
			select {
			case err := <-writeDone:
				if err != nil {
					t.Fatalf("Schreiben in Pipe fehlgeschlagen: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Schreiben in Pipe blockierte unerwartet")
			}

			ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
			defer cancel2()
			got1, err := ui.Read(ctx2)
			if err != nil {
				t.Fatalf("zweites Read nach Abbruch Fehler: %v", err)
			}
			if got1 != "nach-abbruch" {
				t.Fatalf("zweites Read = %q, erwartet \"nach-abbruch\"", got1)
			}

			// Erneutes Timeout und Wechsel von ui.Stdin auf neuen nicht vergleichbaren Reader
			ctx3, cancel3 := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel3()
			if _, err := ui.Read(ctx3); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("drittes Read nach Timeout = %v, erwartet context.DeadlineExceeded", err)
			}

			pr2, pw2 := io.Pipe()
			defer pr2.Close()
			defer pw2.Close()
			ui.Stdin = tc.makeReader(pr2)

			writeErr := make(chan error, 1)
			go func() {
				_, err := io.WriteString(pw2, "neuer-reader\n")
				writeErr <- err
			}()

			ctx4, cancel4 := context.WithTimeout(context.Background(), time.Second)
			defer cancel4()
			got2, err := ui.Read(ctx4)
			if err != nil {
				t.Fatalf("Read nach Stdin-Wechsel Fehler: %v", err)
			}
			if got2 != "neuer-reader" {
				t.Fatalf("Read nach Stdin-Wechsel = %q, erwartet \"neuer-reader\"", got2)
			}
			if err := <-writeErr; err != nil {
				t.Fatalf("Schreiben in zweite Pipe fehlgeschlagen: %v", err)
			}
		})
	}
}

type countingReader struct {
	r     io.Reader
	calls atomic.Int32
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.calls.Add(1)
	return c.r.Read(p)
}

func TestUIReadSliceReaderReboxedDoesNotSpawnSecondWorker(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	cr := &countingReader{r: pr}
	sr := sliceReader{cr}
	ui := NewUI(interfaceWrapReader{r: sr}, io.Discard, io.Discard, func() bool { return false })

	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel1()
	if _, err := ui.Read(ctx1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("erstes Read nach Timeout = %v, erwartet context.DeadlineExceeded", err)
	}

	// Separat erzeugter Slice-Header/Wrapper auf demselben Slice darf keinen zweiten Worker starten.
	ui.Stdin = interfaceWrapReader{r: sr}

	writeDone := make(chan error, 1)
	go func() {
		_, err := io.WriteString(pw, "eine\n")
		writeDone <- err
	}()
	if err := <-writeDone; err != nil {
		t.Fatalf("Schreiben in Pipe fehlgeschlagen: %v", err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	got, err := ui.Read(ctx2)
	if err != nil {
		t.Fatalf("zweites Read Fehler: %v", err)
	}
	if got != "eine" {
		t.Fatalf("zweites Read = %q, erwartet \"eine\"", got)
	}
	// Es darf nur der eine gestartete Worker byteweise gelesen haben ("eine\n" = 5 Bytes -> <= 6 Reads inkl. initialem Block).
	if n := cr.calls.Load(); n > 6 {
		t.Fatalf("unerwartet viele Read-Aufrufe (%d), Hinweis auf doppelten Worker", n)
	}
}

func TestUIPaintAndClearRespectNoColorAndDumbTerm(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })

	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	if got := ui.Paint("warnung", "yellow", true); got != "warnung" {
		t.Fatalf("Paint mit NO_COLOR=1 = %q, erwartet \"warnung\"", got)
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	if got := ui.Paint("warnung", "yellow", true); got != "warnung" {
		t.Fatalf("Paint mit TERM=dumb = %q, erwartet \"warnung\"", got)
	}
	stdout.Reset()
	ui.Clear()
	if stdout.Len() != 0 {
		t.Fatalf("Clear mit TERM=dumb darf nichts schreiben, erhielt %q", stdout.String())
	}

	t.Setenv("TERM", "xterm-256color")
	if got := ui.Paint("ok", "green", false); !strings.HasPrefix(got, "\x1b[") {
		t.Fatalf("Paint ohne NO_COLOR und mit xterm-256color sollte ANSI-Farbe liefern: %q", got)
	}
}

func TestUIWriteAndFailSanitizeEscapeSequencesAndMark(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })

	// OSC 52, OSC 8, CSI, RIS, 8-Bit C1-CSI sowie deutsche Umlaute
	payload := "äöüß\x1b]52;c;YWJj\x07-\x1b]8;;https://example.org\x1b\\link\x1b]8;;\x1b\\-\x1b[31mrot\x1b[0m-\x1bc-\u009b31mX"
	ui.Write(payload, WriteOptions{Marked: false})
	want := "äöüß-link-rot--X"
	if got := stdout.String(); got != want {
		t.Fatalf("Write sanitized = %q, erwartet %q", got, want)
	}
	if strings.Contains(stdout.String(), "\x1b") {
		t.Fatalf("Write Ausgabe enthält verbleibendes ESC: %q", stdout.String())
	}

	ui.Fail(errors.New("kaputt\x1b]52;c;YWJj\x07 \x1b[31mrot\x1b[0m"))
	if got, wantErr := stderr.String(), "Error: kaputt rot\n"; got != wantErr {
		t.Fatalf("Fail sanitized = %q, erwartet %q", got, wantErr)
	}

	// Mark mit eingebettetem ESC \ und Steuerzeichen darf APC-Framing nicht aufbrechen
	stdout.Reset()
	ui.Write("inhalt", WriteOptions{Marked: true, Mark: "ok\x1b\\evil\n\x07"})
	wantMarked := "\x1b_okevil\x1b\\inhalt\x1b_\x1b\\"
	if got := stdout.String(); got != wantMarked {
		t.Fatalf("Write Marked mit bösem Mark = %q, erwartet %q", got, wantMarked)
	}

	// Reine 8-Bit-C1-Sequenzen ohne ESC sowie C0-Steuerzeichen (\r, \b, BEL)
	stdout.Reset()
	c1Payload := "§1 °C \u009b31mrot\u009b0m|\u009d52;c;YWJj\u009c|\u009fapc\u009c|\r\b\x07\x7fok\n\t2"
	ui.Write(c1Payload, WriteOptions{Marked: false})
	wantC1 := "§1 °C rot|||ok\n\t2"
	if got := stdout.String(); got != wantC1 {
		t.Fatalf("Write mit reinem C1/C0-Payload = %q, erwartet %q", got, wantC1)
	}

	// Auch bei Marked=true muss der Body vor dem Framing bereinigt werden
	stdout.Reset()
	ui.Write("ok\x1b_\x1b\\evil\x1b[31m\r\b", WriteOptions{Marked: true, Mark: "sec"})
	wantMarkedBody := "\x1b_sec\x1b\\okevil\x1b_\x1b\\"
	if got := stdout.String(); got != wantMarkedBody {
		t.Fatalf("Write Marked mit bösem Body = %q, erwartet %q", got, wantMarkedBody)
	}
}

func TestUISetStdinPointerIdentity(t *testing.T) {
	pr1, pw1 := io.Pipe()
	defer pr1.Close()
	defer pw1.Close()

	ui := NewUI(readerFunc(pr1.Read), io.Discard, io.Discard, func() bool { return false })
	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel1()
	if _, err := ui.Read(ctx1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("erstes Read = %v, erwartet context.DeadlineExceeded", err)
	}

	pr2, pw2 := io.Pipe()
	defer pr2.Close()
	defer pw2.Close()
	ui.SetStdin(readerFunc(pr2.Read))

	go func() {
		_, _ = io.WriteString(pw2, "via-setter\n")
	}()
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	got, err := ui.Read(ctx2)
	if err != nil || got != "via-setter" {
		t.Fatalf("Read nach SetStdin = (%q, %v), erwartet (\"via-setter\", nil)", got, err)
	}
}

type unexportedMixedReader struct {
	r    io.Reader
	tags []string
}

func (u unexportedMixedReader) Read(p []byte) (int, error) {
	return u.r.Read(p)
}

type arrayInterfaceReader [1]io.Reader

func (a arrayInterfaceReader) Read(p []byte) (int, error) {
	return a[0].Read(p)
}

type mapReader map[string]io.Reader

func (m mapReader) Read(p []byte) (int, error) {
	return m["in"].Read(p)
}

func TestSameRawReaderNoPanicOnDynamicUncomparableInterfaces(t *testing.T) {
	pr1, pw1 := io.Pipe()
	defer pr1.Close()
	defer pw1.Close()

	pr2, pw2 := io.Pipe()
	defer pr2.Close()
	defer pw2.Close()

	// Struct mit Interface-Feld und nicht vergleichbarem dynamischem Inhalt darf nicht paniken.
	if sameRawReader(interfaceWrapReader{r: readerFunc(pr1.Read)}, interfaceWrapReader{r: readerFunc(pr2.Read)}) {
		t.Fatal("zwei verschiedene func-Reader im Interface-Wrapper dürfen nicht als gleich gelten")
	}
	if sameRawReader(interfaceWrapReader{r: pr1}, interfaceWrapReader{r: readerFunc(pr2.Read)}) {
		t.Fatal("vergleichbarer und nicht vergleichbarer Inhalt im Interface-Wrapper dürfen nicht als gleich gelten")
	}
	if sameRawReader(interfaceWrapReader{r: nil}, interfaceWrapReader{r: pr1}) {
		t.Fatal("nil und nicht-nil im Interface-Wrapper dürfen nicht als gleich gelten")
	}
	if !sameRawReader(interfaceWrapReader{r: pr1}, interfaceWrapReader{r: pr1}) {
		t.Fatal("identischer vergleichbarer Reader im Interface-Wrapper muss als gleich gelten")
	}

	// Array mit Interface-Elementen und nicht vergleichbarem Inhalt.
	sr := sliceReader{pr1}
	if !sameRawReader(arrayInterfaceReader{sr}, arrayInterfaceReader{sr}) {
		t.Fatal("identischer Slice-Reader im Array-Wrapper muss als gleich gelten")
	}
	if sameRawReader(arrayInterfaceReader{readerFunc(pr1.Read)}, arrayInterfaceReader{readerFunc(pr2.Read)}) {
		t.Fatal("verschiedene func-Reader im Array-Wrapper dürfen nicht als gleich gelten")
	}

	// Struct mit unexportiertem vergleichbarem Feld und Slice-Feld.
	tags := []string{"a"}
	if !sameRawReader(unexportedMixedReader{r: pr1, tags: tags}, unexportedMixedReader{r: pr1, tags: tags}) {
		t.Fatal("identischer unexportedMixedReader muss als gleich gelten")
	}
	if sameRawReader(unexportedMixedReader{r: pr1, tags: tags}, unexportedMixedReader{r: pr2, tags: tags}) {
		t.Fatal("unexportedMixedReader mit verschiedenen Readern darf nicht als gleich gelten")
	}

	// Map-basierter Reader.
	m1 := mapReader{"in": pr1}
	m2 := mapReader{"in": pr1}
	if !sameRawReader(m1, m1) {
		t.Fatal("identische Map-Instanz muss als gleich gelten")
	}
	if sameRawReader(m1, m2) {
		t.Fatal("verschiedene Map-Instanzen dürfen nicht als gleich gelten")
	}
}

func TestUIWriteRawPreservesPaintAndCarriageReturn(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })

	painted := ui.Paint("fertig", "green", true)
	ui.Write(painted, WriteOptions{Raw: true})
	if got := stdout.String(); got != painted {
		t.Fatalf("Write mit Raw=true = %q, erwartet %q", got, painted)
	}

	stdout.Reset()
	ui.Write("50%\r100%", WriteOptions{Raw: true, Marked: true, Mark: "prog\n"})
	want := "\x1b_prog\x1b\\50%\r100%\x1b_\x1b\\"
	if got := stdout.String(); got != want {
		t.Fatalf("Write mit Raw=true und Marked=true = %q, erwartet %q", got, want)
	}

	// Standard ohne Raw bereinigt weiterhin SGR und \r
	stdout.Reset()
	ui.Write(painted+"\r", WriteOptions{})
	if got := stdout.String(); got != "fertig" {
		t.Fatalf("Write ohne Raw = %q, erwartet \"fertig\"", got)
	}

	// Raw=true mit Marked=false muss eingebettete Mark-/Cut-APC, OSC, nicht-SGR-CSI,
	// private SGR-Parameter, RIS, 8-Bit-C1 und unsichere C0-Zeichen dennoch entfernen.
	stdout.Reset()
	rawPayload := "\x1b_mark1\x1b\\A" + painted + "\x1b_\x1b\\\r\x1b]52;c;YWJj\x07\x1b[2J\x1b[?25l\x1b[>4;2m\x1bc\u009b31mB\u009b0m\x07\b\x7f"
	ui.Write(rawPayload, WriteOptions{Raw: true, Marked: false})
	wantRawSanitized := "A" + painted + "\rB"
	if got := stdout.String(); got != wantRawSanitized {
		t.Fatalf("Write Raw=true Marked=false = %q, erwartet %q", got, wantRawSanitized)
	}

	// Raw=true mit Marked=true darf Mark/Cut-Einrahmung nicht durch eingebettetes Cut/ST aufbrechen.
	stdout.Reset()
	ui.Write("ok\x1b_\x1b\\"+painted+"\x1b\\ende\r", WriteOptions{Raw: true, Marked: true, Mark: "sec"})
	wantRawMarked := "\x1b_sec\x1b\\ok" + painted + "ende\r\x1b_\x1b\\"
	if got := stdout.String(); got != wantRawMarked {
		t.Fatalf("Write Raw=true Marked=true = %q, erwartet %q", got, wantRawMarked)
	}
}

func TestUICutPreservesANSIAndHandlesWidth(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "10")

	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })

	if got := ui.Cut("hello", 5); got != "hello" {
		t.Fatalf("Cut exakt passend = %q, erwartet \"hello\"", got)
	}
	if got := ui.Cut("hello world", 5); got != "hell…" {
		t.Fatalf("Cut auf 5 = %q, erwartet \"hell…\"", got)
	}
	if got := ui.Cut("hello", 1); got != "…" {
		t.Fatalf("Cut auf 1 = %q, erwartet \"…\"", got)
	}
	if got := ui.Cut("äöüabcdef", 4); got != "äöü…" {
		t.Fatalf("Cut UTF-8 = %q, erwartet \"äöü…\"", got)
	}

	colored := ui.Paint("git", "blue", false) + " " + ui.Paint("status --long", "muted", false)
	gotColored := ui.Cut(colored, 10)
	wantColored := "\x1b[" + Colors["blue"] + "mgit\x1b[0m \x1b[" + Colors["muted"] + "mstatu…\x1b[0m"
	if gotColored != wantColored {
		t.Fatalf("Cut mit ANSI = %q, erwartet %q", gotColored, wantColored)
	}

	// width <= 0 nutzt COLUMNS-Umgebungsvariable
	if got := ui.Cut("1234567890abc", 0); got != "123456789…" {
		t.Fatalf("Cut mit width=0 (COLUMNS=10) = %q, erwartet \"123456789…\"", got)
	}

	// Mehrzeilige Kürzung
	if got := ui.Cut("abcdef\n123", 4); got != "abc…\n123" {
		t.Fatalf("Cut mehrzeilig = %q, erwartet \"abc…\\n123\"", got)
	}

	// Paketfunktion Cut delegiert an DefaultUI
	if got := Cut("abcdef", 4); got != "abc…" {
		t.Fatalf("Cut() = %q, erwartet \"abc…\"", got)
	}
}

func TestUICutUnicodeDisplayWidth(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })

	// CJK-Zeichen belegen 2 Spalten.
	if got := ui.Cut("日本語test", 5); got != "日本…" {
		t.Fatalf("Cut CJK Breite 5 = %q, erwartet \"日本…\"", got)
	}
	if got := ui.Cut("日本語", 4); got != "日…" {
		t.Fatalf("Cut CJK Breite 4 = %q, erwartet \"日…\"", got)
	}
	if got := ui.Cut("日本", 4); got != "日本" {
		t.Fatalf("Cut CJK exakt passend = %q, erwartet \"日本\"", got)
	}

	// Emoji belegt 2 Spalten.
	if got := ui.Cut("🚀abc", 4); got != "🚀a…" {
		t.Fatalf("Cut Emoji Breite 4 = %q, erwartet \"🚀a…\"", got)
	}
	if got := ui.Cut("🚀a", 2); got != "…" {
		t.Fatalf("Cut Emoji Breite 2 = %q, erwartet \"…\"", got)
	}

	// Kombinierende Zeichen belegen 0 Spalten und bleiben am Basiszeichen erhalten.
	if got := ui.Cut("e\u0301abcd", 3); got != "e\u0301a…" {
		t.Fatalf("Cut kombinierend Breite 3 = %q, erwartet \"e\\u0301a…\"", got)
	}
	if got := ui.Cut("e\u0301abcd", 2); got != "e\u0301…" {
		t.Fatalf("Cut kombinierend Breite 2 = %q, erwartet \"e\\u0301…\"", got)
	}
	if got := ui.Cut("e\u0301a", 2); got != "e\u0301a" {
		t.Fatalf("Cut kombinierend exakt passend = %q, erwartet \"e\\u0301a\"", got)
	}
}

func TestUIEraseLinesTTYAndNonTTY(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")

	var stdout, stderr bytes.Buffer
	ttyUI := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	if !ttyUI.EraseLines(0) {
		t.Fatal("EraseLines(0) im TTY-Modus muss true liefern")
	}
	if got := stdout.String(); got != "\r\x1b[J" {
		t.Fatalf("EraseLines(0) = %q, erwartet %q", got, "\r\x1b[J")
	}

	stdout.Reset()
	if !ttyUI.EraseLines(2) {
		t.Fatal("EraseLines(2) im TTY-Modus muss true liefern")
	}
	if got := stdout.String(); got != "\x1b[2A\r\x1b[J" {
		t.Fatalf("EraseLines(2) = %q, erwartet %q", got, "\x1b[2A\r\x1b[J")
	}

	stdout.Reset()
	pipeUI := NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	if pipeUI.EraseLines(1) {
		t.Fatal("EraseLines im Nicht-TTY-Modus muss false liefern")
	}
	if stdout.Len() != 0 {
		t.Fatalf("EraseLines im Nicht-TTY-Modus darf nichts schreiben, erhielt %q", stdout.String())
	}

	t.Setenv("TERM", "dumb")
	if ttyUI.EraseLines(1) {
		t.Fatal("EraseLines bei TERM=dumb muss false liefern")
	}
}

type testUnwrapWriter struct {
	w io.Writer
}

func (u testUnwrapWriter) Write(p []byte) (int, error) {
	return u.w.Write(p)
}

func (u testUnwrapWriter) Unwrap() io.Writer {
	return u.w
}

func TestUIMarkedSizeStdinTTYAndReadFuncTakeover(t *testing.T) {
	t.Setenv("COLUMNS", "105")
	t.Setenv("LINES", "33")

	var stdout, stderr bytes.Buffer
	ui := NewUI(strings.NewReader("fallback-line\n"), &stdout, &stderr, func() bool { return false })

	// Terminal-Größe via ENV-Fallback und Rows/Columns/Size
	cols, rows := ui.Size()
	if cols != 105 || rows != 33 || ui.Columns() != 105 || ui.Rows() != 33 {
		t.Fatalf("Size = (%d, %d), Columns=%d Rows=%d, erwartet (105, 33)", cols, rows, ui.Columns(), ui.Rows())
	}

	// Non-TTY Stdin-Prüfung und injizierbares IsStdinTTY
	if ui.StdinIsTTY() {
		t.Fatal("strings.NewReader darf nicht als Stdin-TTY gelten")
	}
	ui.IsStdinTTY = func() bool { return true }
	if !ui.StdinIsTTY() {
		t.Fatal("injiziertes IsStdinTTY=true sollte true liefern")
	}

	// UI.Marked aktiviert Mark-Framing auch bei opts.Marked == false
	ui.Marked = true
	ui.Write("msg", WriteOptions{Mark: "box"})
	if got := stdout.String(); got != "\x1b_box\x1b\\msg\x1b_\x1b\\" {
		t.Fatalf("Write mit UI.Marked=true = %q", got)
	}
	if !ui.InputActive() {
		t.Fatal("InputActive() muss bei UI.Marked=true true liefern")
	}

	// StdoutFile erkennt *os.File auch über Unwrap()
	tmpFile, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer tmpFile.Close()
	ui.Stdout = testUnwrapWriter{w: tmpFile}
	if f, ok := ui.StdoutFile(); !ok || f != tmpFile {
		t.Fatalf("StdoutFile über Unwrap = (%v, %v), erwartet (%v, true)", f, ok, tmpFile)
	}

	// ReadFunc-Übernahme und ReadLine-Fallback
	line, err := ui.ReadLine(context.Background())
	if err != nil || line != "fallback-line" {
		t.Fatalf("ReadLine = (%q, %v), erwartet (\"fallback-line\", nil)", line, err)
	}

	ui.Marked = false
	if ui.InputActive() {
		t.Fatal("InputActive() sollte false sein vor SetReadFunc")
	}
	ui.SetReadFunc(func(_ context.Context) (string, error) {
		return "via-read-func", nil
	})
	if !ui.HasReadFunc() || !ui.InputActive() {
		t.Fatal("HasReadFunc/InputActive muss nach SetReadFunc true sein")
	}
	got, err := ui.Read(context.Background())
	if err != nil || got != "via-read-func" {
		t.Fatalf("Read nach SetReadFunc = (%q, %v), erwartet (\"via-read-func\", nil)", got, err)
	}

	// SetInputActiveFunc steuert InputActive unabhängig von Marked/ReadFunc und fällt bei nil zurück
	ui.SetInputActiveFunc(func() bool { return false })
	if ui.InputActive() {
		t.Fatal("InputActive() muss false liefern, wenn InputActiveFunc false zurückgibt")
	}
	ui.SetInputActiveFunc(nil)
	if !ui.InputActive() {
		t.Fatal("InputActive() muss nach Zurücksetzen von InputActiveFunc wieder auf Marked/ReadFunc zurückfallen")
	}
}

func TestUIConcurrentWriteAndSwapWritersRaceFree(t *testing.T) {
	ui := NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			ui.Write("line\n", WriteOptions{Mark: "m"})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			ui.SetMarked(i%2 == 0)
			_, _ = ui.StdoutFile()
			_, _ = ui.Writers()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			var prevOut, prevErr io.Writer
			ui.WrapWriters(func(stdout, stderr io.Writer) (io.Writer, io.Writer) {
				prevOut, prevErr = stdout, stderr
				return testUnwrapWriter{w: stdout}, stderr
			})
			ui.SwapWriters(prevOut, prevErr)
		}
	}()
	wg.Wait()
}

func TestRefreshAndResetBottomBar(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	t.Setenv("LINES", "24")
	hooks := NewHookRegistry()
	var stdout bytes.Buffer
	ui := NewUI(strings.NewReader(""), &stdout, io.Discard, func() bool { return true })
	ui.Hooks = hooks

	lines := []string{"status-a", "router-b"}
	hooks.After("ui.bottom_lines", 0, func(c *Call) error {
		for _, arg := range c.Args {
			if dst, ok := arg.(*[]string); ok && dst != nil {
				*dst = append(*dst, lines...)
			}
		}
		return nil
	})

	ui.RefreshBottomBar()
	first := stdout.String()
	if !strings.Contains(first, "[1;22r") || !strings.Contains(first, "status-a") || !strings.Contains(first, "router-b") {
		t.Fatalf("erwartete DECSTBM-Region 1..22 und beide Zeilen, bekam: %q", first)
	}

	// Unveränderter Inhalt darf keinen Redraw auslösen (kein Flackern).
	stdout.Reset()
	ui.RefreshBottomBar()
	if stdout.Len() != 0 {
		t.Fatalf("unveränderte Bottom-Bar darf nichts neu zeichnen, bekam: %q", stdout.String())
	}

	// ResetBottomBar setzt DECSTBM zurück, löscht reservierte Zeilen und leert den Cache.
	ui.ResetBottomBar()
	if got := stdout.String(); !strings.Contains(got, "\x1b[r") || !strings.Contains(got, "\x1b[23;1H\x1b[2K") || !strings.Contains(got, "\x1b[24;1H\x1b[2K") {
		t.Fatalf("ResetBottomBar hätte \\x1b[r und Zeilen-Clear (23,24) schreiben müssen, bekam: %q", got)
	}
	stdout.Reset()
	ui.RefreshBottomBar()
	if !strings.Contains(stdout.String(), "\x1b[1;22r") {
		t.Fatalf("RefreshBottomBar nach Reset hätte neu zeichnen müssen, bekam: %q", stdout.String())
	}

	// Beim Schrumpfen (2 -> 1 Zeile) wird die freigegebene Zeile gelöscht.
	lines = []string{"status-only"}
	stdout.Reset()
	ui.RefreshBottomBar()
	if got := stdout.String(); !strings.Contains(got, "\x1b[1;23r") || !strings.Contains(got, "\x1b[23;1H\x1b[2K") {
		t.Fatalf("RefreshBottomBar beim Schrumpfen hätte Zeile 23 löschen müssen, bekam: %q", got)
	}

	// Beim vollständigen Entfernen (1 -> 0 Zeilen) wird DECSTBM zurückgesetzt und die Zeile gelöscht.
	lines = nil
	stdout.Reset()
	ui.RefreshBottomBar()
	if got := stdout.String(); !strings.Contains(got, "\x1b[r") || !strings.Contains(got, "\x1b[24;1H\x1b[2K") {
		t.Fatalf("RefreshBottomBar mit 0 Zeilen hätte \\x1b[r und Zeilen-Clear (24) schreiben müssen, bekam: %q", got)
	}
}
