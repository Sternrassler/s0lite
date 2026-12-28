package gitscope

import (
	"errors"
	"path"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// DefaultMaxReadBytesTotal ist das Standard-Lese-Byte-Limit für Snapshots (2 MiB).
	DefaultMaxReadBytesTotal = 2 * 1024 * 1024
	// DefaultMaxFilesScanned ist das Standard-Scan-Limit für Snapshots.
	DefaultMaxFilesScanned = 500
)

func ValidateGlob(pattern string) error {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return errors.New("leeres Glob-Muster")
	}
	if strings.ContainsRune(trimmed, 0) {
		return errors.New("NUL-Byte im Glob-Muster unzulässig")
	}
	cleaned := strings.ReplaceAll(filepath.ToSlash(trimmed), "**", "*")
	if _, err := path.Match(cleaned, "a"); err != nil {
		return err
	}
	for seg := range strings.SplitSeq(filepath.ToSlash(trimmed), "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, "a"); err != nil {
			return err
		}
	}
	return nil
}

// MatchGlob prüft, ob target auf das Glob-Muster pattern (inkl. "**"-Segmenten) passt.
func MatchGlob(pattern, target string) bool {
	pat := normalizeSlashPath(pattern)
	tgt := NormalizeRepoPath(target)
	if pat == "" || tgt == "" {
		return false
	}
	if !strings.Contains(pat, "**") {
		ok, err := path.Match(pat, tgt)
		return err == nil && ok
	}
	patSegs := strings.Split(pat, "/")
	tgtSegs := strings.Split(tgt, "/")
	return core.MatchGlobSegments(patSegs, tgtSegs)
}

// MatchAnyGlob meldet, ob target mindestens auf ein Muster in patterns passt.
func MatchAnyGlob(patterns []string, target string) bool {
	for _, pat := range patterns {
		if MatchGlob(pat, target) {
			return true
		}
	}
	return false
}

func normalizeSlashPath(p string) string {
	s := strings.TrimSpace(filepath.ToSlash(p))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.Trim(s, "/")
	if s == "." {
		return ""
	}
	return s
}

// NormalizeRepoPath normalisiert echte Git- und Dateisystempfade verlustfrei,
// ohne führende oder nachgestellte Leerzeichen in Dateinamen zu entfernen.
func NormalizeRepoPath(p string) string {
	s := filepath.ToSlash(p)
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.Trim(s, "/")
	if s == "." {
		return ""
	}
	return s
}

func SameCanonicalPath(a, b string) bool {
	ca := filepath.Clean(strings.TrimSpace(a))
	cb := filepath.Clean(strings.TrimSpace(b))
	if ca == "" || cb == "" {
		return false
	}
	if aa, err := filepath.Abs(ca); err == nil {
		ca = filepath.Clean(aa)
	}
	if ab, err := filepath.Abs(cb); err == nil {
		cb = filepath.Clean(ab)
	}
	if ra, err := filepath.EvalSymlinks(ca); err == nil && strings.TrimSpace(ra) != "" {
		ca = filepath.Clean(ra)
	}
	if rb, err := filepath.EvalSymlinks(cb); err == nil && strings.TrimSpace(rb) != "" {
		cb = filepath.Clean(rb)
	}
	return ca == cb
}
