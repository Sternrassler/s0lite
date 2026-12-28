package terminal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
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
	testutil.InitPlugin(Plugin(mgr, nil), hooks, nil)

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
	for iter := range 50 {
		_ = mgr.maybeSpillOutput(large)
		mgr.mu.Lock()
		oldDir := mgr.spillDir
		mgr.mu.Unlock()
		if oldDir == "" {
			t.Fatalf("iter %d: erwartet gesetztes altes spillDir", iter)
		}

		// Parallele Operationen während ResetSession dürfen weder mit ENOENT scheitern
		// noch ihre neue Spill-Datei verlieren.
		start := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			<-start
			mgr.ResetSession()
		}()
		close(start)
		got := mgr.maybeSpillOutput(large)
		<-done

		if strings.HasPrefix(got, "[spill failed:") {
			t.Fatalf("iter %d: paralleler Spill während ResetSession fehlgeschlagen: %q", iter, got[:min(len(got), 160)])
		}
		spillPath := extractSpillPathForTest(t, got)
		if filepath.Dir(spillPath) != oldDir {
			if _, err := os.Stat(spillPath); err != nil {
				t.Fatalf("iter %d: neues Spill-File %q wurde von ResetSession fälschlich gelöscht: %v", iter, spillPath, err)
			}
		}
		if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
			t.Fatalf("iter %d: altes spillDir %q wurde nicht gelöscht (stat err=%v)", iter, oldDir, err)
		}
	}
}

func TestSpillOutput_InFlightWriteDrainsBeforeResetCleanup(t *testing.T) {
	mgr := NewManager(nil, nil)

	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"
	_ = mgr.maybeSpillOutput(large)
	mgr.mu.Lock()
	oldDir := mgr.spillDir
	mgr.mu.Unlock()
	if oldDir == "" {
		t.Fatal("erwartet initialisiertes oldDir")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)

	inOldWrite := make(chan struct{})
	var inOldOnce sync.Once
	releaseOldWrite := make(chan struct{})
	var releaseOnce sync.Once
	releaseWriter := func() {
		releaseOnce.Do(func() {
			close(releaseOldWrite)
		})
	}

	waitCtx := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-ctx.Done():
			return false
		}
	}
	t.Cleanup(func() {
		releaseWriter()
		done := make(chan struct{})
		go func() {
			mgr.CloseAll()
			close(done)
		}()
		if !waitCtx(done) {
			t.Errorf("Timeout beim Warten auf CloseAll im Test-Cleanup")
		}
	})

	mgr.mu.Lock()
	mgr.spillWriteFn = func(path string, data []byte, perm os.FileMode) error {
		if filepath.Dir(path) == oldDir {
			inOldOnce.Do(func() {
				close(inOldWrite)
			})
			<-releaseOldWrite
		}
		return os.WriteFile(path, data, perm)
	}
	mgr.mu.Unlock()

	oldSpillRes := make(chan string, 1)
	go func() {
		oldSpillRes <- mgr.maybeSpillOutput(large)
	}()

	if !waitCtx(inOldWrite) {
		t.Fatal("Timeout beim Warten auf Eintritt in spillWriteFn")
	}

	resetDone := make(chan struct{})
	go func() {
		defer close(resetDone)
		mgr.ResetSession()
	}()

	for {
		if mgr.mu.TryLock() {
			curDir := mgr.spillDir
			mgr.mu.Unlock()
			if curDir == "" {
				break
			}
		}
		if ctx.Err() != nil {
			releaseWriter()
			waitCtx(resetDone)
			t.Fatal("Timeout beim Warten auf Detach/Unlock von oldDir durch ResetSession")
		}
		time.Sleep(time.Millisecond)
	}

	select {
	case <-resetDone:
		t.Fatal("ResetSession kehrte zurück, bevor der In-Flight-Writer abgeschlossen war")
	default:
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("oldDir %q wurde gelöscht, während In-Flight-Writer noch aktiv war: %v", oldDir, err)
	}

	newSpillCh := make(chan string, 1)
	go func() {
		newSpillCh <- mgr.maybeSpillOutput(large)
	}()
	var newGot string
	select {
	case newGot = <-newSpillCh:
	case <-ctx.Done():
		releaseWriter()
		waitCtx(resetDone)
		t.Fatal("neuer Spill nach Detach blockierte auf In-Flight-Writer von oldDir")
	}
	newPath := extractSpillPathForTest(t, newGot)
	if filepath.Dir(newPath) == oldDir {
		t.Fatalf("neuer Spill nutzte abgetrenntes oldDir %q", oldDir)
	}

	releaseWriter()
	var oldGot string
	select {
	case oldGot = <-oldSpillRes:
	case <-ctx.Done():
		t.Fatal("Timeout beim Warten auf Abschluss des In-Flight-Writers")
	}
	if !waitCtx(resetDone) {
		t.Fatal("Timeout beim Warten auf Abschluss von ResetSession nach Drain")
	}

	if strings.HasPrefix(oldGot, "[spill failed:") {
		t.Fatalf("In-Flight-Spill schlug trotz Drain-Schutz fehl: %q", oldGot[:min(len(oldGot), 160)])
	}
	oldPath := extractSpillPathForTest(t, oldGot)
	if filepath.Dir(oldPath) == oldDir {
		t.Fatalf("überlappender In-Flight-Spill lieferte Pfad im gelöschten oldDir %q zurück: %q", oldDir, oldPath)
	}
	oldData, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatalf("Spill-Datei %q aus überlappendem In-Flight-Spill ist nach ResetSession nicht lesbar: %v", oldPath, err)
	}
	if string(oldData) != large {
		t.Fatalf("Inhalt von %q stimmt nicht überein (len=%d, erwartet %d)", oldPath, len(oldData), len(large))
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("oldDir %q wurde nach Drain nicht gelöscht (stat err=%v)", oldDir, err)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("neue Spill-Datei %q ging während ResetSession verloren: %v", newPath, err)
	}
}

func extractSpillPathForTest(t *testing.T, output string) string {
	t.Helper()
	const prefix = "[Output spilled to file: "
	if !strings.HasPrefix(output, prefix) {
		t.Fatalf("erwartet Spill-Header, bekam: %q", output[:min(len(output), 160)])
	}
	rest := strings.TrimPrefix(output, prefix)
	end := strings.Index(rest, " (")
	if end <= 0 {
		t.Fatalf("Spill-Pfad nicht parsbar aus: %q", output[:min(len(output), 160)])
	}
	return rest[:end]
}

func TestSpillOutput_ResetSessionResetsSpillSeq(t *testing.T) {
	mgr := NewManager(nil, nil)
	defer mgr.CloseAll()

	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"
	got1 := mgr.maybeSpillOutput(large)
	path1 := extractSpillPathForTest(t, got1)
	if filepath.Base(path1) != "out-1.txt" {
		t.Fatalf("erster Spill-Dateiname = %q, erwartet out-1.txt", filepath.Base(path1))
	}
	got2 := mgr.maybeSpillOutput(large)
	path2 := extractSpillPathForTest(t, got2)
	if filepath.Base(path2) != "out-2.txt" {
		t.Fatalf("zweiter Spill-Dateiname = %q, erwartet out-2.txt", filepath.Base(path2))
	}

	mgr.mu.Lock()
	dir1 := mgr.spillDir
	seqBeforeReset := mgr.spillSeq
	mgr.mu.Unlock()
	if dir1 == "" {
		t.Fatal("erwartet gesetztes spillDir vor ResetSession")
	}
	if seqBeforeReset != 2 {
		t.Fatalf("spillSeq vor ResetSession = %d, erwartet 2", seqBeforeReset)
	}

	mgr.ResetSession()

	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("altes spillDir %q wurde durch ResetSession nicht gelöscht (stat err=%v)", dir1, err)
	}
	mgr.mu.Lock()
	seqAfterReset := mgr.spillSeq
	dirAfterReset := mgr.spillDir
	closedAfterReset := mgr.closed
	mgr.mu.Unlock()
	if dirAfterReset != "" {
		t.Fatalf("spillDir nach ResetSession = %q, erwartet \"\"", dirAfterReset)
	}
	if seqAfterReset != 0 {
		t.Fatalf("spillSeq nach ResetSession = %d, erwartet 0", seqAfterReset)
	}
	if closedAfterReset {
		t.Fatal("Manager darf nach ResetSession nicht geschlossen sein")
	}

	got3 := mgr.maybeSpillOutput(large)
	if strings.HasPrefix(got3, "[spill failed:") {
		t.Fatalf("Spill nach ResetSession fehlgeschlagen: %q", got3[:min(len(got3), 160)])
	}
	path3 := extractSpillPathForTest(t, got3)
	if filepath.Base(path3) != "out-1.txt" {
		t.Fatalf("Spill-Dateiname nach ResetSession = %q, erwartet out-1.txt", filepath.Base(path3))
	}
	if filepath.Dir(path3) == dir1 {
		t.Fatalf("erwartet frisches spillDir nach ResetSession, bekam erneut %q", dir1)
	}
	data3, err := os.ReadFile(path3)
	if err != nil {
		t.Fatalf("neue Spill-Datei %q lesen fehlgeschlagen: %v", path3, err)
	}
	if string(data3) != large {
		t.Fatalf("Inhalt von %q stimmt nicht überein (len=%d, erwartet %d)", path3, len(data3), len(large))
	}
}

func TestSpillOutput_CloseAllThenResetSessionStaysClosed(t *testing.T) {
	mgr := NewManager(nil, nil)
	mgr.CloseAll()
	mgr.ResetSession()

	mgr.mu.Lock()
	closed := mgr.closed
	spillDir := mgr.spillDir
	spillSeq := mgr.spillSeq
	mgr.mu.Unlock()
	bucket, _, _, _, _, err := mgr.acquireSpillBucket()

	if !closed {
		t.Fatal("m.closed muss nach CloseAll() -> ResetSession() true bleiben")
	}
	if spillDir != "" {
		t.Fatalf("spillDir nach CloseAll() -> ResetSession() = %q, erwartet \"\"", spillDir)
	}
	if spillSeq != 0 {
		t.Fatalf("spillSeq nach CloseAll() -> ResetSession() = %d, erwartet 0", spillSeq)
	}
	if err == nil || err.Error() != "terminal manager closed" {
		t.Fatalf("acquireSpillBucket() Fehler = %v, erwartet \"terminal manager closed\"", err)
	}
	if bucket != nil {
		t.Fatalf("acquireSpillBucket() lieferte unerwarteten Bucket %+v", bucket)
	}

	large := strings.Repeat("x", DefaultSpillThresholdChars+500)
	got := mgr.maybeSpillOutput(large)
	if !strings.HasPrefix(got, "[spill failed: terminal manager closed]") {
		t.Fatalf("erwartet Fallback mit Präfix \"[spill failed: terminal manager closed]\", bekam: %q", got[:min(len(got), 160)])
	}
	mgr.mu.Lock()
	afterDir := mgr.spillDir
	mgr.mu.Unlock()
	if afterDir != "" {
		t.Fatalf("nach CloseAll() -> ResetSession() darf kein spillDir angelegt werden, bekam %q", afterDir)
	}
}

func TestSpillOutput_SlowDirInitDoesNotHoldMutexAndCleansUpOnReset(t *testing.T) {
	mgr := NewManager(nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)

	inFirstMkdir := make(chan struct{})
	releaseFirstMkdir := make(chan struct{})
	var releaseOnce sync.Once
	releaseMkdir := func() {
		releaseOnce.Do(func() {
			close(releaseFirstMkdir)
		})
	}
	waitCtx := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-ctx.Done():
			return false
		}
	}
	t.Cleanup(func() {
		releaseMkdir()
		done := make(chan struct{})
		go func() {
			mgr.CloseAll()
			close(done)
		}()
		if !waitCtx(done) {
			t.Errorf("Timeout beim Warten auf CloseAll im Test-Cleanup")
		}
	})

	var callMu sync.Mutex
	var mkCalls int
	var firstDir string
	mgr.spillDirFn = func() (string, error) {
		callMu.Lock()
		mkCalls++
		callNum := mkCalls
		callMu.Unlock()

		dir, err := os.MkdirTemp("", "s0lite-out-test-*")
		if err != nil {
			return "", err
		}
		if callNum == 1 {
			callMu.Lock()
			firstDir = dir
			callMu.Unlock()
			close(inFirstMkdir)
			<-releaseFirstMkdir
		}
		return dir, nil
	}

	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"
	firstResCh := make(chan string, 1)
	go func() {
		firstResCh <- mgr.maybeSpillOutput(large)
	}()

	if !waitCtx(inFirstMkdir) {
		t.Fatal("Timeout beim Warten auf ersten spillDirFn-Aufruf")
	}

	// m.mu darf während spillDirFn (os.MkdirTemp) NICHT gehalten werden.
	if !mgr.mu.TryLock() {
		t.Fatal("m.mu wird während langsamer Spill-Verzeichnisanlage (spillDirFn) gehalten")
	}
	mgr.mu.Unlock()

	resetDone := make(chan struct{})
	go func() {
		defer close(resetDone)
		mgr.ResetSession()
	}()

	for {
		if mgr.mu.TryLock() {
			curBucket := mgr.spillBucket
			mgr.mu.Unlock()
			if curBucket == nil {
				break
			}
		}
		if ctx.Err() != nil {
			releaseMkdir()
			waitCtx(resetDone)
			t.Fatal("Timeout beim Warten auf sofortigen Detach des initialisierenden Buckets durch ResetSession")
		}
		time.Sleep(time.Millisecond)
	}

	// Ein neuer Spill in der Folgesession darf nicht auf den noch blockierten ersten spillDirFn warten.
	secondResCh := make(chan string, 1)
	go func() {
		secondResCh <- mgr.maybeSpillOutput(large)
	}()
	var secondGot string
	select {
	case secondGot = <-secondResCh:
	case <-ctx.Done():
		releaseMkdir()
		waitCtx(resetDone)
		t.Fatal("Spill in Folgesession blockierte auf langsamer Verzeichnisanlage der abgelösten Session")
	}
	secondPath := extractSpillPathForTest(t, secondGot)

	releaseMkdir()
	var firstGot string
	select {
	case firstGot = <-firstResCh:
	case <-ctx.Done():
		t.Fatal("Timeout beim Warten auf Abschluss des ersten Spills nach Freigabe von spillDirFn")
	}
	if !waitCtx(resetDone) {
		t.Fatal("Timeout beim Warten auf ResetSession nach Abschluss von spillDirFn")
	}

	callMu.Lock()
	retiredFirstDir := firstDir
	callMu.Unlock()
	if retiredFirstDir == "" {
		t.Fatal("erwartet aufgezeichnetes firstDir")
	}
	if _, err := os.Stat(retiredFirstDir); !os.IsNotExist(err) {
		t.Fatalf("abgelöstes erstes spillDir %q wurde nach Drain nicht bereinigt (stat err=%v)", retiredFirstDir, err)
	}

	firstPath := extractSpillPathForTest(t, firstGot)
	if filepath.Dir(firstPath) == retiredFirstDir {
		t.Fatalf("erster Spill lieferte Pfad im bereinigten firstDir %q", retiredFirstDir)
	}
	for _, p := range []string{firstPath, secondPath} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("Spill-Datei %q im neuen Session-Verzeichnis nicht lesbar: %v", p, err)
		}
		if string(data) != large {
			t.Fatalf("Inhalt von %q stimmt nicht überein", p)
		}
	}
}

func TestSpillOutput_InFlightWriteDuringCloseAllFallsBackWithoutDanglingPath(t *testing.T) {
	mgr := NewManager(nil, nil)

	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"
	_ = mgr.maybeSpillOutput(large)
	mgr.mu.Lock()
	oldDir := mgr.spillDir
	mgr.mu.Unlock()
	if oldDir == "" {
		t.Fatal("erwartet initialisiertes oldDir")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)

	inWrite := make(chan struct{})
	var inWriteOnce sync.Once
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseWrite)
		})
	}
	t.Cleanup(release)

	mgr.mu.Lock()
	mgr.spillWriteFn = func(path string, data []byte, perm os.FileMode) error {
		inWriteOnce.Do(func() {
			close(inWrite)
		})
		<-releaseWrite
		return os.WriteFile(path, data, perm)
	}
	mgr.mu.Unlock()

	spillResCh := make(chan string, 1)
	go func() {
		spillResCh <- mgr.maybeSpillOutput(large)
	}()

	select {
	case <-inWrite:
	case <-ctx.Done():
		t.Fatal("Timeout beim Warten auf Eintritt in spillWriteFn")
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		mgr.CloseAll()
	}()

	for {
		if mgr.mu.TryLock() {
			isClosed := mgr.closed
			mgr.mu.Unlock()
			if isClosed {
				break
			}
		}
		if ctx.Err() != nil {
			release()
			t.Fatal("Timeout beim Warten auf CloseAll-Detach")
		}
		time.Sleep(time.Millisecond)
	}

	release()
	var got string
	select {
	case got = <-spillResCh:
	case <-ctx.Done():
		t.Fatal("Timeout beim Warten auf In-Flight-Spill während CloseAll")
	}
	select {
	case <-closeDone:
	case <-ctx.Done():
		t.Fatal("Timeout beim Warten auf CloseAll nach Drain")
	}

	if !strings.HasPrefix(got, "[spill failed: terminal manager closed]") {
		t.Fatalf("erwartet expliziten Fallback statt gelöschtem Spill-Pfad bei überlappendem CloseAll, bekam: %q", got[:min(len(got), 160)])
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("oldDir %q wurde durch CloseAll nicht gelöscht (stat err=%v)", oldDir, err)
	}
}

func TestSpillOutput_RetiredBucketWriteOrInitErrorRetriesInFreshSession(t *testing.T) {
	large := "HEAD\n" + strings.Repeat("line-0123456789\n", 400) + "TAIL"

	t.Run("Schreibfehler in abgelöstem Bucket wiederholt im neuen Session-Bucket", func(t *testing.T) {
		mgr := NewManager(nil, nil)
		_ = mgr.maybeSpillOutput(large)
		mgr.mu.Lock()
		oldDir := mgr.spillDir
		mgr.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.Cleanup(cancel)

		inOldWrite := make(chan struct{})
		releaseOldWrite := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseOldWrite) }) }
		t.Cleanup(func() {
			release()
			mgr.CloseAll()
		})

		mgr.mu.Lock()
		mgr.spillWriteFn = func(path string, data []byte, perm os.FileMode) error {
			if filepath.Dir(path) == oldDir {
				close(inOldWrite)
				<-releaseOldWrite
				return errors.New("stale write error on retired bucket")
			}
			return os.WriteFile(path, data, perm)
		}
		mgr.mu.Unlock()

		resCh := make(chan string, 1)
		go func() { resCh <- mgr.maybeSpillOutput(large) }()
		select {
		case <-inOldWrite:
		case <-ctx.Done():
			t.Fatal("Timeout beim Eintritt in alten spillWriteFn")
		}

		resetDone := make(chan struct{})
		go func() {
			defer close(resetDone)
			mgr.ResetSession()
		}()
		for {
			if mgr.mu.TryLock() {
				cur := mgr.spillBucket
				mgr.mu.Unlock()
				if cur == nil {
					break
				}
			}
			if ctx.Err() != nil {
				t.Fatal("Timeout beim Warten auf Detach")
			}
			time.Sleep(time.Millisecond)
		}

		release()
		var got string
		select {
		case got = <-resCh:
		case <-ctx.Done():
			t.Fatal("Timeout beim Warten auf Retry-Spill")
		}
		select {
		case <-resetDone:
		case <-ctx.Done():
			t.Fatal("Timeout beim Warten auf ResetSession")
		}

		newPath := extractSpillPathForTest(t, got)
		if filepath.Dir(newPath) == oldDir {
			t.Fatalf("erwartet Retry in neuem Verzeichnis statt %q", oldDir)
		}
		data, err := os.ReadFile(newPath)
		if err != nil || string(data) != large {
			t.Fatalf("Retry-Datei %q nicht lesbar oder Inhalt falsch: %v", newPath, err)
		}
	})

	t.Run("Init-Fehler in abgelöstem Bucket wiederholt im neuen Session-Bucket", func(t *testing.T) {
		mgr := NewManager(nil, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.Cleanup(cancel)

		inFirstInit := make(chan struct{})
		releaseFirstInit := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseFirstInit) }) }
		t.Cleanup(func() {
			release()
			mgr.CloseAll()
		})

		var mu sync.Mutex
		var calls int
		mgr.spillDirFn = func() (string, error) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				close(inFirstInit)
				<-releaseFirstInit
				return "", errors.New("transient init failure on retired bucket")
			}
			return os.MkdirTemp("", "s0lite-out-retry-*")
		}

		resCh := make(chan string, 1)
		go func() { resCh <- mgr.maybeSpillOutput(large) }()
		select {
		case <-inFirstInit:
		case <-ctx.Done():
			t.Fatal("Timeout beim Eintritt in ersten spillDirFn")
		}

		resetDone := make(chan struct{})
		go func() {
			defer close(resetDone)
			mgr.ResetSession()
		}()
		for {
			if mgr.mu.TryLock() {
				cur := mgr.spillBucket
				mgr.mu.Unlock()
				if cur == nil {
					break
				}
			}
			if ctx.Err() != nil {
				t.Fatal("Timeout beim Warten auf Detach während Init")
			}
			time.Sleep(time.Millisecond)
		}

		release()
		var got string
		select {
		case got = <-resCh:
		case <-ctx.Done():
			t.Fatal("Timeout beim Warten auf Retry nach Init-Fehler")
		}
		select {
		case <-resetDone:
		case <-ctx.Done():
			t.Fatal("Timeout beim Warten auf ResetSession nach Init-Fehler")
		}

		newPath := extractSpillPathForTest(t, got)
		data, err := os.ReadFile(newPath)
		if err != nil || string(data) != large {
			t.Fatalf("Retry-Datei %q nach Init-Fehler nicht lesbar: %v", newPath, err)
		}
	})
}
