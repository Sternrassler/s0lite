package tips

import (
	"bytes"
	"context"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestTipsLoadingOrderDeduplicationAndCommand(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	proj := filepath.Join(base, "proj")
	sub := filepath.Join(proj, "sub")
	localDir := filepath.Join(base, "local")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Projekt-Root (.s0lite) zuerst untrusted -> darf NICHT geladen werden.
	projDot := filepath.Join(proj, ".s0lite")
	if err := os.MkdirAll(projDot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDot, "tips.txt"), []byte("  projekt-tipp  \n\ndoppel-tipp\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Personal-Root für sub (nächstgelegener Root).
	subPersonal := core.Personal(sub)
	if err := os.MkdirAll(subPersonal, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subPersonal, "tips.txt"), []byte("sub-tipp\ndoppel-tipp\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// LocalDir-Tipps.
	if err := os.WriteFile(filepath.Join(localDir, "tips.txt"), []byte("local-tipp\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Aktives Disk-Plugin mit tips.txt.
	plugDir := filepath.Join(core.Personal("/"), "plugins", "acme", "tipplug")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(`{"name":"acme/tipplug"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "tips.txt"), []byte("plugin-tipp\nsub-tipp\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(sub, localDir, hooks)
	if err != nil {
		t.Fatal(err)
	}
	plugins.Load(sub, cfg)

	var out, errOut bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &out, &errOut, func() bool { return false })
	ext := NewExtension(cfg, hooks, plugins, ui)
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	// Vor Trust darf projekt-tipp nicht auftauchen.
	before := ext.Tips()
	joinedBefore := strings.Join(before, "\n")
	if strings.Contains(joinedBefore, "projekt-tipp") {
		t.Fatalf("Untrusted Projekt-Tipps dürfen nicht geladen werden: %v", before)
	}

	// Nach Trust wird projekt-tipp geladen; Reihenfolge und Deduplizierung prüfen.
	if err := core.SetTrust(proj, true); err != nil {
		t.Fatal(err)
	}
	list := ext.Tips()

	// Prüfe Reihenfolge: local-tipp -> sub-tipp -> doppel-tipp -> projekt-tipp -> plugin-tipp -> embedded tips.txt
	idxLocal := indexOf(list, "local-tipp")
	idxSub := indexOf(list, "sub-tipp")
	idxDup := indexOf(list, "doppel-tipp")
	idxProj := indexOf(list, "projekt-tipp")
	idxPlug := indexOf(list, "plugin-tipp")
	if idxLocal < 0 || idxSub < 0 || idxDup < 0 || idxProj < 0 || idxPlug < 0 {
		t.Fatalf("Erwartete Tipps fehlen: %v", list)
	}
	if !(idxLocal < idxSub && idxSub < idxDup && idxDup < idxProj && idxProj < idxPlug) {
		t.Fatalf("Ladereihenfolge unerwartet: %v", list)
	}
	if countOf(list, "doppel-tipp") != 1 || countOf(list, "sub-tipp") != 1 {
		t.Fatalf("Deduplizierung fehlgeschlagen: %v", list)
	}

	// /tips gibt alle Tipps zeilenweise aus.
	out.Reset()
	if code, err := cmds.Run(context.Background(), "/tips"); err != nil || code != 0 {
		t.Fatalf("/tips Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(out.String(), "local-tipp\n") || !strings.Contains(out.String(), "plugin-tipp\n") {
		t.Fatalf("/tips Ausgabe unerwartet: %q", out.String())
	}
}

func TestTipsRotationMaxTwoLinesAndMutedPaint(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &out, &errOut, func() bool { return true })
	ext := NewExtension(cfg, hooks, plugins, ui)
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	// 10s-Rotation testen.
	t0 := time.Unix(1000, 0)
	t1 := time.Unix(1009, 0)
	t2 := time.Unix(1010, 0)

	var rows0, rows1, rows2 []string
	if _, err := hooks.Invoke("progress.rows", nil, &rows0, t0, 80); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.Invoke("progress.rows", nil, &rows1, t1, 80); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.Invoke("progress.rows", nil, &rows2, t2, 80); err != nil {
		t.Fatal(err)
	}
	if len(rows0) == 0 || rows0[0] != rows1[0] {
		t.Fatalf("Innerhalb eines 10s-Fensters muss der Tipp stabil bleiben: %v vs %v", rows0, rows1)
	}
	if rows0[0] == rows2[0] {
		t.Fatalf("Nach 10s hätte der Tipp rotieren müssen: %v vs %v", rows0, rows2)
	}

	// Max 2 Zeilen, muted-Farbe und korrekte Breite.
	longTip := strings.Repeat("Wort ", 40) + "\x1b[31mEvil\x1b[0m"
	rendered := ext.RenderRows(longTip, 30)
	if len(rendered) != 2 {
		t.Fatalf("Erwartete exakt 2 umbrochene Zeilen, bekam %d: %#v", len(rendered), rendered)
	}
	for i, r := range rendered {
		if !strings.HasPrefix(r, "\x1b[2m") || !strings.HasSuffix(r, "\x1b[0m") {
			t.Fatalf("Zeile %d ist nicht in muted gefärbt: %q", i, r)
		}
		if w := termtext.Cells(r); w > 30 {
			t.Fatalf("Zeile %d überschreitet Breite 30 (%d): %q", i, w, r)
		}
		if strings.Contains(r, "\x1b[31m") {
			t.Fatalf("Rohe Escape-Sequenz nicht bereinigt: %q", r)
		}
	}
	if !strings.Contains(rendered[0], "└ Tip: ") {
		t.Fatalf("Erste Zeile fehlt '└ Tip: ': %q", rendered[0])
	}
}

func indexOf(list []string, target string) int {
	for i, item := range list {
		if item == target {
			return i
		}
	}
	return -1
}

func countOf(list []string, target string) int {
	c := 0
	for _, item := range list {
		if item == target {
			c++
		}
	}
	return c
}
