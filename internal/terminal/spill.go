package terminal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultSpillThresholdChars ist die Standard-Schwelle in Runes, ab der Terminal-Ausgaben
	// in eine temporäre Datei ausgelagert werden (Spill-to-File).
	DefaultSpillThresholdChars = 4000

	// DefaultSpillPreviewChars ist die Anzahl Runes, die jeweils vom Anfang und Ende
	// einer ausgelagerten Ausgabe inline im Kontext verbleiben.
	DefaultSpillPreviewChars = 1000

	// spillCaptureLimit begrenzt die Erfassung vor dem Auslagern, um OOM bei Endlosausgaben zu verhindern.
	spillCaptureLimit = 128 * 1024

	// maxSpillAttempts erlaubt Wiederholungen in einem frischen Session-Bucket, falls ein
	// überlappender ResetSession-Aufruf den aktuellen Bucket während eines In-Flight-Spills ablöst.
	maxSpillAttempts = 3
)

// SetSpillThreshold setzt die Schwelle für Spill-to-File in Runes.
// Werte < 0 deaktivieren Spill-to-File; 0 stellt DefaultSpillThresholdChars wieder her.
func (m *Manager) SetSpillThreshold(chars int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if chars == 0 {
		m.spillThreshold = DefaultSpillThresholdChars
		return
	}
	m.spillThreshold = chars
}

// SpillThreshold liefert die aktive Spill-to-File-Schwelle in Runes (< 0 = deaktiviert).
func (m *Manager) SpillThreshold() int {
	if m == nil {
		return DefaultSpillThresholdChars
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.spillThreshold == 0 {
		return DefaultSpillThresholdChars
	}
	return m.spillThreshold
}

func (m *Manager) captureMaxOutput() int {
	maxOut := m.MaxOutput()
	if m.SpillThreshold() > 0 && maxOut == MaxOutputChars {
		return spillCaptureLimit
	}
	return maxOut
}

type spillBucket struct {
	ready         chan struct{}
	dir           string
	initErr       error
	seq           uint64
	writers       int
	retired       bool
	drained       chan struct{}
	drainedClosed bool
}

// acquireSpillBucket reserviert den aktiven Session-Bucket mit Single-Flight-Initialisierung,
// ohne m.mu während os.MkdirTemp oder beim Warten auf eine laufende Initialisierung zu halten.
func (m *Manager) acquireSpillBucket() (
	bucket *spillBucket,
	seq uint64,
	writeFn func(string, []byte, os.FileMode) error,
	retired bool,
	closed bool,
	err error,
) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, 0, nil, false, true, errors.New("terminal manager closed")
	}
	writeFn = m.spillWriteFn
	if m.spillBucket != nil && (m.spillDir == "" || m.spillBucket.dir == "" || m.spillBucket.dir == m.spillDir) {
		b := m.spillBucket
		b.writers++
		b.seq++
		seq = b.seq
		m.spillSeq = seq
		ready := b.ready
		m.mu.Unlock()

		if ready != nil {
			<-ready
		}
		if b.initErr != nil {
			ret, cls := m.releaseSpillBucket(b)
			return nil, 0, nil, ret, cls, b.initErr
		}
		return b, seq, writeFn, false, false, nil
	}
	if m.spillDir != "" {
		b := &spillBucket{
			dir:     m.spillDir,
			seq:     m.spillSeq + 1,
			writers: 1,
		}
		m.spillBucket = b
		m.spillSeq = b.seq
		seq = b.seq
		m.mu.Unlock()
		return b, seq, writeFn, false, false, nil
	}

	mk := m.spillDirFn
	if mk == nil {
		mk = func() (string, error) {
			return os.MkdirTemp("", "s0lite-out-*")
		}
	}
	b := &spillBucket{
		ready:   make(chan struct{}),
		seq:     1,
		writers: 1,
	}
	m.spillBucket = b
	m.spillSeq = 1
	m.mu.Unlock()

	dir, mkErr := mk()

	m.mu.Lock()
	b.dir = dir
	b.initErr = mkErr
	if mkErr == nil {
		if m.spillBucket == b && !b.retired && !m.closed {
			m.spillDir = dir
		}
	} else if m.spillBucket == b {
		m.spillBucket = nil
		m.spillSeq = 0
	}
	close(b.ready)
	m.mu.Unlock()

	if mkErr != nil {
		ret, cls := m.releaseSpillBucket(b)
		return nil, 0, nil, ret, cls, mkErr
	}
	return b, 1, writeFn, false, false, nil
}

func (m *Manager) detachSpillDirLocked() (string, *spillBucket, <-chan struct{}) {
	dir := m.spillDir
	bucket := m.spillBucket
	m.spillDir = ""
	m.spillBucket = nil
	if bucket == nil {
		return dir, nil, nil
	}
	bucket.retired = true
	if bucket.writers <= 0 {
		if dir == "" {
			dir = bucket.dir
		}
		return dir, nil, nil
	}
	if bucket.drained == nil {
		bucket.drained = make(chan struct{})
	}
	return dir, bucket, bucket.drained
}

func drainAndRemoveSpillDir(oldDir string, retiredBucket *spillBucket, wait <-chan struct{}) {
	if wait != nil {
		<-wait
	}
	if oldDir == "" && retiredBucket != nil {
		oldDir = retiredBucket.dir
	}
	if oldDir != "" {
		_ = os.RemoveAll(oldDir)
	}
}

func (m *Manager) isSpillBucketRetired(bucket *spillBucket) bool {
	if m == nil || bucket == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return bucket.retired || m.closed
}

func (m *Manager) releaseSpillBucket(bucket *spillBucket) (retired bool, closed bool) {
	if m == nil || bucket == nil {
		return false, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if bucket.writers > 0 {
		bucket.writers--
	}
	retired = bucket.retired
	closed = m.closed
	if bucket.retired && bucket.writers == 0 && bucket.drained != nil && !bucket.drainedClosed {
		bucket.drainedClosed = true
		close(bucket.drained)
	}
	return retired, closed
}

// finishSpillAttempt schreibt die Spill-Datei und formatiert die Erfolgsvorschau, solange die
// Writer-Reservierung den Drain-Schutz hält. Erst die abschließende Freigabe linearisiert gegen
// ResetSession/CloseAll und verwirft die Vorschau, falls der Bucket bis dahin abgelöst wurde.
func (m *Manager) finishSpillAttempt(
	bucket *spillBucket,
	fn func(string, []byte, os.FileMode) error,
	path string,
	out string,
	totalRunes int,
) (preview string, writeErr error, retired bool, closed bool) {
	defer func() {
		retired, closed = m.releaseSpillBucket(bucket)
		if retired {
			preview = ""
		}
	}()
	if m.isSpillBucketRetired(bucket) {
		return "", nil, true, false
	}
	if fn == nil {
		fn = os.WriteFile
	}
	if err := fn(path, []byte(out), 0o600); err != nil {
		return "", err, false, false
	}
	return formatSpillPreview(out, path, totalRunes), nil, false, false
}

func (m *Manager) cleanupSpillDir() {
	if m == nil {
		return
	}
	m.mu.Lock()
	dir, bucket, wait := m.detachSpillDirLocked()
	m.spillSeq = 0
	m.mu.Unlock()
	drainAndRemoveSpillDir(dir, bucket, wait)
}

// maybeSpillOutput lagert große Terminal-Ausgaben in eine Session-Tempdatei aus
// und liefert eine kompakte Vorschau (Kopf + Fuß + Dateipfad) für den LLM-Kontext zurück.
func (m *Manager) maybeSpillOutput(out string) string {
	if m == nil || out == "" {
		return out
	}
	threshold := m.SpillThreshold()
	if threshold <= 0 {
		return out
	}
	totalRunes := utf8.RuneCountInString(out)
	if totalRunes <= threshold {
		return out
	}

	var err error
	for attempt := 0; attempt < maxSpillAttempts; attempt++ {
		bucket, seq, writeFn, acqRetired, acqClosed, acqErr := m.acquireSpillBucket()
		if acqErr != nil {
			if acqRetired && !acqClosed {
				err = errors.New("spill directory retired during session reset")
				continue
			}
			if acqClosed {
				err = errors.New("terminal manager closed")
			} else {
				err = acqErr
			}
			break
		}
		path := filepath.Join(bucket.dir, fmt.Sprintf("out-%d.txt", seq))
		preview, writeErr, retired, closed := m.finishSpillAttempt(bucket, writeFn, path, out, totalRunes)
		if retired {
			if closed {
				err = errors.New("terminal manager closed")
				break
			}
			err = errors.New("spill directory retired during session reset")
			continue
		}
		if writeErr != nil {
			err = writeErr
			break
		}
		return preview
	}

	// Expliziter Fallback: Ausfallsicherheit ohne stillen Datenverlust-Anspruch.
	fallback := limitOutput(out, m.MaxOutput())
	return fmt.Sprintf("[spill failed: %v]\n%s", err, fallback)
}

func formatSpillPreview(out, path string, totalRunes int) string {
	lines := strings.Count(out, "\n") + 1
	runes := []rune(out)

	headCount := DefaultSpillPreviewChars
	tailCount := DefaultSpillPreviewChars
	if headCount+tailCount > len(runes) {
		headCount = len(runes) / 2
		tailCount = len(runes) - headCount
	}
	head := string(runes[:headCount])
	tail := string(runes[len(runes)-tailCount:])

	return fmt.Sprintf(
		"[Output spilled to file: %s (%d lines, %d chars, %d bytes)]\n--- head (%d chars) ---\n%s\n--- tail (%d chars) ---\n%s",
		path, lines, totalRunes, len(out), headCount, head, tailCount, tail,
	)
}
