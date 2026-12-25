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
	dir           string
	writers       int
	retired       bool
	drained       chan struct{}
	drainedClosed bool
}

// ensureSpillBucketLocked initialisiert das Session-Spill-Verzeichnis genau einmal pro Session
// unter m.mu, damit parallele Erst-Spills kein zweites Temp-Verzeichnis anlegen (Single-Init-Invariante).
func (m *Manager) ensureSpillBucketLocked() (*spillBucket, error) {
	if m.closed {
		return nil, errors.New("terminal manager closed")
	}
	if m.spillDir != "" {
		if m.spillBucket == nil || m.spillBucket.dir != m.spillDir {
			m.spillBucket = &spillBucket{dir: m.spillDir}
		}
		return m.spillBucket, nil
	}
	mk := m.spillDirFn
	if mk == nil {
		mk = func() (string, error) {
			return os.MkdirTemp("", "s0lite-out-*")
		}
	}
	dir, err := mk()
	if err != nil {
		return nil, err
	}
	m.spillDir = dir
	m.spillBucket = &spillBucket{dir: dir}
	return m.spillBucket, nil
}

func (m *Manager) ensureSpillDirLocked() (string, error) {
	bucket, err := m.ensureSpillBucketLocked()
	if err != nil {
		return "", err
	}
	return bucket.dir, nil
}

func (m *Manager) detachSpillDirLocked() (string, <-chan struct{}) {
	dir := m.spillDir
	bucket := m.spillBucket
	m.spillDir = ""
	m.spillBucket = nil
	if bucket == nil || bucket.dir != dir || bucket.writers <= 0 {
		return dir, nil
	}
	bucket.retired = true
	if bucket.drained == nil {
		bucket.drained = make(chan struct{})
	}
	return dir, bucket.drained
}

func (m *Manager) releaseSpillBucket(bucket *spillBucket) {
	if m == nil || bucket == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if bucket.writers > 0 {
		bucket.writers--
	}
	if bucket.retired && bucket.writers == 0 && bucket.drained != nil && !bucket.drainedClosed {
		bucket.drainedClosed = true
		close(bucket.drained)
	}
}

func (m *Manager) writeSpillFile(bucket *spillBucket, fn func(string, []byte, os.FileMode) error, path string, data []byte) error {
	defer m.releaseSpillBucket(bucket)
	if fn == nil {
		fn = os.WriteFile
	}
	return fn(path, data, 0o600)
}

func (m *Manager) cleanupSpillDir() {
	if m == nil {
		return
	}
	m.mu.Lock()
	dir, wait := m.detachSpillDirLocked()
	m.mu.Unlock()
	if wait != nil {
		<-wait
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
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

	m.mu.Lock()
	bucket, err := m.ensureSpillBucketLocked()
	if err == nil {
		bucket.writers++
		m.spillSeq++
		seq := m.spillSeq
		dir := bucket.dir
		writeFn := m.spillWriteFn
		m.mu.Unlock()

		path := filepath.Join(dir, fmt.Sprintf("out-%d.txt", seq))
		if writeErr := m.writeSpillFile(bucket, writeFn, path, []byte(out)); writeErr == nil {
			return formatSpillPreview(out, path, totalRunes)
		} else {
			err = writeErr
		}
	} else {
		m.mu.Unlock()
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
