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
