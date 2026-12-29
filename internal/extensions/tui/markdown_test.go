package tui

import (
	"bytes"
	"context"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestMarkdownBlocksHeadingsListsCodeQuotesRulesAndWrap(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return true })
	hooks := core.NewHookRegistry()
	md := NewMarkdownExtension(hooks, ui)

	// 1. Überschrift: bold highlight
	hOut := md.Render("# Titel eins\n", 40)
	wantH := "\x1b[1;" + core.ColorSGR("highlight") + "mTitel\x1b[0m \x1b[1;" + core.ColorSGR("highlight") + "meins\x1b[0m\n"
	if hOut != wantH {
		t.Fatalf("Überschrift = %q, erwartet %q", hOut, wantH)
	}

	// 2. Listen: '•'/'1.' in highlight mit eingerückten Folgezeilen
	listIn := "- Erster Punkt mit vielen Wörtern zum Umbruch\n1. Nummerierter Punkt mit langem Text\n"
	listOut := md.Render(listIn, 24)
	if !strings.Contains(listOut, "\x1b["+core.ColorSGR("highlight")+"m•\x1b[0m ") {
		t.Fatalf("Bullet '•' in highlight fehlt: %q", listOut)
	}
	if !strings.Contains(listOut, "\x1b["+core.ColorSGR("highlight")+"m1.\x1b[0m ") {
		t.Fatalf("Nummerierung '1.' in highlight fehlt: %q", listOut)
	}
	listLines := strings.Split(strings.TrimSuffix(listOut, "\n"), "\n")
	if len(listLines) < 4 {
		t.Fatalf("Listenumbruch erwartet >=4 Zeilen, bekam %d: %#v", len(listLines), listLines)
	}
	// Folgezeile des Bullet-Items muss um 2 Leerzeichen eingerückt sein und in Zielbreite bleiben.
	if !strings.HasPrefix(listLines[1], "  ") {
		t.Fatalf("Folgezeile Bullet nicht eingerückt: %q", listLines[1])
	}
	for _, l := range listLines {
		if termtext.Cells(l) > 24 {
			t.Fatalf("Listen-Zeile überschreitet Breite 24 (%d): %q", termtext.Cells(l), l)
		}
	}

	// 3. Fenced Code-Block: linke gefüllte 'bar'-Zelle ohne druckbares Zeichen
	codeIn := "```go\nfmt.Println(\"hi\")\n```\n"
	codeOut := md.Render(codeIn, 40)
	wantBar := "\x1b[" + core.ColorSGR("bar") + "m \x1b[0m "
	if !strings.HasPrefix(codeOut, wantBar+"fmt.Println") {
		t.Fatalf("Code-Block fehlt linke bar-Zelle ohne druckbares Zeichen: %q", codeOut)
	}
	for _, forbidden := range []string{"│", "▎", "▌", "┃"} {
		if strings.Contains(codeOut, forbidden) {
			t.Fatalf("Code-Block darf kein druckbares Rahmenzeichen %q enthalten: %q", forbidden, codeOut)
		}
	}

	// 4. Zitate ('muted' '│') und horizontale Regeln ('muted')
	quoteOut := md.Render("> Ein Zitat das umgebrochen werden soll\n\n---\n", 20)
	if !strings.Contains(quoteOut, "\x1b["+core.ColorSGR("muted")+"m│\x1b[0m ") {
		t.Fatalf("Zitat fehlt muted '│': %q", quoteOut)
	}
	if !strings.Contains(quoteOut, "\x1b["+core.ColorSGR("muted")+"m"+strings.Repeat("─", 20)+"\x1b[0m") {
		t.Fatalf("Horizontale Regel fehlt muted '─': %q", quoteOut)
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(quoteOut, "\n"), "\n") {
		if termtext.Cells(l) > 20 {
			t.Fatalf("Zitat/Regel überschreitet Breite 20 (%d): %q", termtext.Cells(l), l)
		}
	}

	// 5. Absätze innerhalb Zielbreite + Escape-Injection-Bereinigung
	paraOut := md.Render("Hallo\x1b]52;c;YWJj\x07\x1b[31m Welt mit langem Satz\n", 14)
	if strings.Contains(paraOut, "\x1b]52") || strings.Contains(paraOut, "\x1b[31m") {
		t.Fatalf("Unsichere Escape-Sequenzen wurden nicht bereinigt: %q", paraOut)
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(paraOut, "\n"), "\n") {
		if termtext.Cells(l) > 14 {
			t.Fatalf("Absatz überschreitet Breite 14 (%d): %q", termtext.Cells(l), l)
		}
	}
}

func TestMarkdownInlineStylesAcrossLineWraps(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	md := NewMarkdownExtension(nil, ui)

	// Wortweise gepaintete Styles: beim Umbruch behält jede Zeile eigenständige SGR-Codes.
	rendered := md.Render("**fettes wort eins zwei** *kursiv drei* `code vier` [Go Docs](https://go.dev)\n", 16)
	lines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("Erwartete Umbruch über mehrere Zeilen, bekam %#v", lines)
	}
	for _, l := range lines {
		if termtext.Cells(l) > 16 {
			t.Fatalf("Inline-Zeile überschreitet Breite 16 (%d): %q", termtext.Cells(l), l)
		}
		opens := strings.Count(l, "\x1b[1m") +
			strings.Count(l, "\x1b[3m") +
			strings.Count(l, "\x1b["+core.ColorSGR("highlight")+"m") +
			strings.Count(l, "\x1b["+core.ColorSGR("muted")+"m")
		if opens != strings.Count(l, "\x1b[0m") {
			t.Fatalf("Nicht geschlossener/balancierter SGR-Style auf umbrochener Zeile: %q", l)
		}
	}
	if !strings.Contains(rendered, "\x1b[1mfettes\x1b[0m \x1b[1mwort\x1b[0m") {
		t.Fatalf("Fett nicht wortweise gepaintet: %q", rendered)
	}
	if !strings.Contains(rendered, "\x1b[3mkursiv\x1b[0m \x1b[3mdrei\x1b[0m") {
		t.Fatalf("Kursiv nicht wortweise gepaintet: %q", rendered)
	}
	if !strings.Contains(rendered, "\x1b["+core.ColorSGR("highlight")+"mcode\x1b[0m") {
		t.Fatalf("Inline-Code nicht in highlight gepaintet: %q", rendered)
	}
	if !strings.Contains(rendered, "\x1b["+core.ColorSGR("muted")+"mhttps://go.dev\x1b[0m") {
		t.Fatalf("Link-URL nicht in muted gepaintet: %q", rendered)
	}
	// snake_case darf nicht als Kursiv zerstört werden.
	if got := renderInlineTop(core.ResolveUI(md.UI), "foo_bar_baz"); got != "foo_bar_baz" {
		t.Fatalf("snake_case wurde fälschlich geparst: %q", got)
	}
}

func TestMarkdownTablesNarrowReflowAndRecordFallback(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	if NARROW != 12 {
		t.Fatalf("NARROW = %d, erwartet 12", NARROW)
	}

	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return true })
	md := NewMarkdownExtension(nil, ui)

	// 1. Schmale Tabelle: 2 Leerzeichen Abstand, Header bold highlight, Trennlinie ━ in rule
	small := "| Name | Wert |\n| --- | --- |\n| eins | 1 |\n| zwei | 2 |\n"
	smallOut := md.Render(small, 60)
	if !strings.Contains(smallOut, "\x1b[1;"+core.ColorSGR("highlight")+"mName\x1b[0m  \x1b[1;"+core.ColorSGR("highlight")+"mWert\x1b[0m") {
		t.Fatalf("Tabellen-Header unerwartet: %q", smallOut)
	}
	if !strings.Contains(smallOut, "\x1b["+core.ColorSGR("rule")+"m━━━━━━━━━━\x1b[0m") {
		t.Fatalf("Tabellen-Trennlinie ━ in rule fehlt: %q", smallOut)
	}
	if strings.Contains(smallOut, "─") {
		t.Fatalf("Schmale Tabelle darf keine ─ Zeilentrenner enthalten: %q", smallOut)
	}

	// 2. Überbreite Tabelle (passt nach Kürzung bis NARROW=12): Umbruch + ─ Zeilentrennung
	wide := "| Key | Beschreibung |\n| --- | --- |\n| alpha | Dies ist eine lange Beschreibung fuer alpha |\n| beta | Dies ist eine lange Beschreibung fuer beta |\n"
	// Spalte 1 ("alpha") = 5 (< 12), Spalte 2 wird auf 21 gekürzt: 5 + 2 + 21 = 28 <= 28
	reflowOut := md.Render(wide, 28)
	if !strings.Contains(reflowOut, "━") || !strings.Contains(reflowOut, "─") {
		t.Fatalf("Reflow-Tabelle erwartet ━ Header- und ─ Zeilentrenner:\n%s", reflowOut)
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(reflowOut, "\n"), "\n") {
		if termtext.Cells(l) > 28 {
			t.Fatalf("Reflow-Tabellenzeile überschreitet 28 (%d): %q", termtext.Cells(l), l)
		}
	}

	// 3. Extrem schmale Breite -> Record-by-Record-Fallback (3 Spalten >= 12*3+4=40 > 24)
	threeCol := "| AlphaColumn | BetaColumn | GammaColumn |\n| --- | --- | --- |\n| first_long_val | second_long_val | third_long_val |\n| row2_a | row2_b | row2_c |\n"
	recOut := md.Render(threeCol, 24)
	if !strings.Contains(recOut, "AlphaColumn:") || !strings.Contains(recOut, "BetaColumn:") || !strings.Contains(recOut, "GammaColumn:") {
		t.Fatalf("Record-Fallback fehlt Spaltenlabels:\n%s", recOut)
	}
	if !strings.Contains(recOut, "─") || strings.Contains(recOut, "━") {
		t.Fatalf("Record-Fallback erwartet ─ zwischen Records statt ━ Tabellenlinie:\n%s", recOut)
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(recOut, "\n"), "\n") {
		if termtext.Cells(l) > 24 {
			t.Fatalf("Record-Zeile überschreitet 24 (%d): %q", termtext.Cells(l), l)
		}
	}
}

func TestMarkdownInputLayoutMarkAndClearInvalidatesCache(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLUMNS", "30")

	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	var termOut, termErr bytes.Buffer
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(pr, &termOut, &termErr, func() bool { return true })
	ui.Hooks = hooks
	ui.IsStdinTTY = func() bool { return true }

	inp := NewInputExtension(nil, hooks, cmds, nil, nil, ui)
	md := NewMarkdownExtension(hooks, ui)
	testutil.InitPlugin(md.Plugin(), hooks, nil)
	inp.install()
	defer inp.uninstall()

	// UI.Write mit Mark "md" läuft durch Screen -> input.layout -> MarkdownExtension
	ui.Write("# Hallo\n", core.WriteOptions{Mark: "md", Marked: true})
	got := termOut.String()
	if strings.Contains(got, "\x1b_md\x1b\\") {
		t.Fatalf("Mark-APC darf nach Layout nicht roh im Terminal landen: %q", got)
	}
	if !strings.Contains(got, "\x1b[1;"+core.ColorSGR("highlight")+"mHallo\x1b[0m") {
		t.Fatalf("Mark 'md' wurde nicht über input.layout gerendert: %q", got)
	}
	if len(md.cache) == 0 {
		t.Fatal("Breiten-Cache muss nach Render befüllt sein")
	}

	// Andere Marks fallen durch auf Standard-Layout (kein Markdown-Rendering)
	termOut.Reset()
	ui.Write("# KeinMD\n", core.WriteOptions{Mark: "other", Marked: true})
	if gotOther := termOut.String(); gotOther != "# KeinMD\n" {
		t.Fatalf("Fremd-Mark 'other' = %q, erwartet \"# KeinMD\\n\"", gotOther)
	}

	// UI.Clear() löst core.ui.clear aus und invalidiert den Breiten-Cache
	ui.Clear()
	if len(md.cache) != 0 {
		t.Fatalf("CacheLen nach UI.Clear() = %d, erwartet 0", len(md.cache))
	}

	// Auch direktes Hooks.Invoke("input.layout", ...) funktioniert
	res, err := hooks.InvokeContext(context.Background(), "input.layout", nil, "**ok**\n", "md", 20)
	if err != nil {
		t.Fatalf("input.layout Fehler: %v", err)
	}
	if s, _ := res.(string); !strings.Contains(s, "\x1b[1mok\x1b[0m") {
		t.Fatalf("Direktes input.layout Ergebnis unerwartet: %q", s)
	}
}
