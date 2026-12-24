//go:build linux

package terminal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestSpillOutput_SmallInlineUnchanged(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()

	small := strings.Repeat("a", DefaultSpillThresholdChars)
	got := mgr.maybeSpillOutput(small)
	if got != small {
		t.Fatalf("expected inline output unchanged, got len=%d", len(got))
	}
	if mgr.spillDir != "" {
		t.Fatalf("expected no spillDir created for inline output, got %q", mgr.spillDir)
	}
}

func TestSpillOutput_LargeSpillsToFileAndCleansUp(t *testing.T) {
	mgr := NewManager(nil, nil)

	headMarker := "HEAD-START-MARKER\n"
	tailMarker := "\nTAIL-END-MARKER"
	middle := strings.Repeat("line-middle-0123456789\n", 400) // > 9000 chars
	large := headMarker + middle + tailMarker

	got := mgr.maybeSpillOutput(large)
	if !strings.HasPrefix(got, "[Output spilled to file: ") {
		t.Fatalf("expected spill header, got: %q", got[:min(len(got), 120)])
	}
	if !strings.Contains(got, "HEAD-START-MARKER") || !strings.Contains(got, "TAIL-END-MARKER") {
		t.Fatalf("expected head and tail markers in preview, got:\n%s", got)
	}
	if strings.Contains(got, strings.Repeat("line-middle-0123456789\n", 50)) {
		t.Fatalf("expected middle lines to be omitted from preview")
	}

	// Dateipfad aus Header extrahieren und vollständigen Inhalt prüfen.
	start := strings.Index(got, "[Output spilled to file: ") + len("[Output spilled to file: ")
	end := strings.Index(got[start:], " (")
	if end <= 0 {
		t.Fatalf("failed to parse spill path from %q", got)
	}
	spillPath := got[start : start+end]
	data, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("read spill file %q: %v", spillPath, err)
	}
	if string(data) != large {
		t.Fatalf("spill file content mismatch: got len=%d want len=%d", len(data), len(large))
	}
	if !strings.HasPrefix(spillPath, mgr.spillDir+string(filepath.Separator)) {
		t.Fatalf("expected spillPath %q under spillDir %q", spillPath, mgr.spillDir)
	}

	spillDir := mgr.spillDir
	mgr.CloseAll()
	if _, err := os.Stat(spillDir); !os.IsNotExist(err) {
		t.Fatalf("expected spillDir %q removed after CloseAll, stat err=%v", spillDir, err)
	}
}

func TestSpillOutput_DisabledViaNegativeThreshold(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()
	mgr.SetSpillThreshold(-1)

	large := strings.Repeat("x", DefaultSpillThresholdChars+500)
	got := mgr.maybeSpillOutput(large)
	if got != large {
		t.Fatalf("expected spill disabled when threshold < 0")
	}
}

func TestSpillOutput_ErrorFallsBackToLimitOutput(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()
	mgr.spillDirFn = func() (string, error) {
		return "", errors.New("disk full")
	}

	large := strings.Repeat("z", MaxOutputChars+500)
	got := mgr.maybeSpillOutput(large)
	if !strings.HasPrefix(got, "[spill failed: disk full]\n") {
		t.Fatalf("expected explicit spill failure prefix, got: %q", got[:min(len(got), 120)])
	}
	if !strings.Contains(got, "...[truncated]...") {
		t.Fatalf("expected truncated fallback output")
	}
}

func TestExecute_SpillsLargeCommandOutput(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()
	mgr.SetSpillThreshold(500)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res := mgr.Execute(ctx, Request{
		Session: 0,
		Command: `printf 'START\n'; seq 1 300; printf 'FINISH\n'`,
	})
	if res.OK == nil || !*res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}
	if !strings.HasPrefix(res.Output, "[Output spilled to file: ") {
		t.Fatalf("expected spilled output from Execute, got:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "START") || !strings.Contains(res.Output, "FINISH") {
		t.Fatalf("expected START and FINISH in preview, got:\n%s", res.Output)
	}
}

func TestDrainEnded_SpillsLargeBackgroundOutput(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()
	mgr.SetSpillThreshold(500)

	large := "BG-HEAD\n" + strings.Repeat("bg-line-0123456789\n", 100) + "BG-TAIL"
	mgr.pushEnded(BackgroundCompletion{
		Session: 1,
		Output:  large,
	})

	items := mgr.DrainEnded()
	if len(items) != 1 {
		t.Fatalf("expected 1 ended item, got %d", len(items))
	}
	if !strings.HasPrefix(items[0].Output, "[Output spilled to file: ") {
		t.Fatalf("expected spilled background output, got: %q", items[0].Output[:min(len(items[0].Output), 120)])
	}
	if !strings.Contains(items[0].Output, "BG-HEAD") || !strings.Contains(items[0].Output, "BG-TAIL") {
		t.Fatalf("expected BG-HEAD and BG-TAIL in background preview")
	}
}

func TestSpillOutput_AfterCloseAllDoesNotCreateSpillDir(t *testing.T) {
	mgr := NewManager(nil, nil)
	mgr.CloseAll()

	large := strings.Repeat("x", DefaultSpillThresholdChars+500)
	got := mgr.maybeSpillOutput(large)
	if !strings.HasPrefix(got, "[spill failed: terminal manager closed]") {
		t.Fatalf("expected closed manager fallback, got: %q", got[:min(len(got), 120)])
	}
	if mgr.spillDir != "" {
		t.Fatalf("expected no spillDir created after CloseAll, got %q", mgr.spillDir)
	}
}

func TestSpillOutput_WorksAfterChatEndSessionReset(t *testing.T) {
	hooks := core.NewHookRegistry()
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()
	RegisterHooks(hooks, mgr)

	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"
	got1 := mgr.maybeSpillOutput(large)
	if !strings.HasPrefix(got1, "[Output spilled to file: ") {
		t.Fatalf("erster Spill fehlgeschlagen: %q", got1[:min(len(got1), 120)])
	}
	mgr.mu.Lock()
	dir1 := mgr.spillDir
	mgr.mu.Unlock()
	if dir1 == "" {
		t.Fatal("erwartet gesetztes spillDir in Session 1")
	}

	// Simuliert /new oder /resume via chat.end Hook.
	if _, err := hooks.Invoke("chat.end", nil); err != nil {
		t.Fatalf("chat.end Hook fehlgeschlagen: %v", err)
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("altes spillDir %q wurde bei chat.end nicht aufgeräumt (stat err=%v)", dir1, err)
	}

	// Folgesession muss wieder problemlos spillen können (kein "terminal manager closed").
	got2 := mgr.maybeSpillOutput(large)
	if strings.HasPrefix(got2, "[spill failed:") {
		t.Fatalf("Spill in Folgesession fehlgeschlagen: %q", got2[:min(len(got2), 160)])
	}
	if !strings.HasPrefix(got2, "[Output spilled to file: ") {
		t.Fatalf("erwartet Spill-Header in Folgesession, bekam: %q", got2[:min(len(got2), 120)])
	}
	mgr.mu.Lock()
	dir2 := mgr.spillDir
	mgr.mu.Unlock()
	if dir2 == "" || dir2 == dir1 {
		t.Fatalf("erwartet neues spillDir in Folgesession, bekam %q (alt: %q)", dir2, dir1)
	}
}

func TestSpillOutput_ResetSessionDetachesOldDirBeforeCleanup(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()

	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"
	_ = mgr.maybeSpillOutput(large)
	mgr.mu.Lock()
	oldDir := mgr.spillDir
	mgr.mu.Unlock()
	if oldDir == "" {
		t.Fatal("erwartet gesetztes altes spillDir")
	}

	// Parallele Operationen während ResetSession dürfen ihre neue Spill-Datei nicht verlieren.
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.ResetSession()
	}()
	got := mgr.maybeSpillOutput(large)
	<-done

	if strings.HasPrefix(got, "[spill failed:") {
		t.Fatalf("paralleler Spill während ResetSession fehlgeschlagen: %q", got[:min(len(got), 160)])
	}
	// Extrahiere den ausgegebenen Spill-Pfad und prüfe: entweder gehört er zur alten Session (vor Reset)
	// oder die neue Datei existiert nach Reset noch vollständig (kein Löschen des neuen Verzeichnisses).
	const prefix = "[Output spilled to file: "
	if !strings.HasPrefix(got, prefix) {
		t.Fatalf("erwartet Spill-Header, bekam: %q", got[:min(len(got), 120)])
	}
	rest := strings.TrimPrefix(got, prefix)
	pathEnd := strings.Index(rest, " (")
	if pathEnd <= 0 {
		t.Fatalf("Spill-Pfad nicht parsbar: %q", got[:min(len(got), 160)])
	}
	spillPath := rest[:pathEnd]
	if filepath.Dir(spillPath) != oldDir {
		if _, err := os.Stat(spillPath); err != nil {
			t.Fatalf("neues Spill-File %q wurde von ResetSession fälschlich gelöscht: %v", spillPath, err)
		}
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("altes spillDir %q wurde nicht gelöscht (stat err=%v)", oldDir, err)
	}
}
