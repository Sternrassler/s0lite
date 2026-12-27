package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const gitResolveTimeout = 5 * time.Second

// ResolveProjectID berechnet die deterministische 16-Hex-Zeichen-Projekt-ID
// aus dem kanonischen Git-Root oder (falls kein Git-Repo) dem kanonischen cwd.
// Sonstige Git-Fehler werden explizit als MemoryError (unavailable) zurückgegeben.
func ResolveProjectID(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return "", &Error{Code: ErrUnavailable, Message: "project cwd is empty"}
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return "", &Error{Code: ErrUnavailable, Message: fmt.Sprintf("resolve abs cwd: %v", err)}
	}
	basePath := absCwd

	ctx, cancel := context.WithTimeout(context.Background(), gitResolveTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", absCwd, "rev-parse", "--show-toplevel")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.Is(err, exec.ErrNotFound) {
			// git nicht installiert -> Fallback auf cwd
			basePath = absCwd
		} else if errors.As(err, &exitErr) && strings.Contains(strings.ToLower(stderr.String()), "not a git repository") {
			// regulärer Non-Repo-Fall -> Fallback auf cwd
			basePath = absCwd
		} else {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = err.Error()
			}
			return "", &Error{Code: ErrUnavailable, Message: fmt.Sprintf("git rev-parse failed: %s", detail)}
		}
	} else {
		top := strings.TrimSpace(stdout.String())
		if top != "" {
			basePath = top
		}
	}

	resolved, err := filepath.EvalSymlinks(basePath)
	if err != nil {
		return "", &Error{Code: ErrUnavailable, Message: fmt.Sprintf("canonicalize path: %v", err)}
	}
	cleaned := filepath.Clean(resolved)
	if cleaned != string(filepath.Separator) {
		cleaned = strings.TrimRight(cleaned, string(filepath.Separator))
	}

	sum := sha256.Sum256([]byte(cleaned))
	return hex.EncodeToString(sum[:])[:16], nil
}
