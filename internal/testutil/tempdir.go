package testutil

import (
	"path/filepath"
	"testing"
)

// CanonicalTempDir liefert ein TempDir mit aufgeloesten Symlinks (z. B. /var -> /private/var auf macOS).
func CanonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != "" {
		return resolved
	}
	return dir
}
