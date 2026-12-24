package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SessionResponse beschreibt die JSON-Line-IPC-Antwort des Socket-Servers.
type SessionResponse struct {
	OK     bool   `json:"ok"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
	Code   int    `json:"code"`
}

// SessionPort definiert den schmalen Kernvertrag für Session-IPC-Claiming und -Cleanup.
type SessionPort interface {
	Claim(chatID string) error
	Close()
}

func resolveSessionHomePath(home string) string {
	clean := filepath.Clean(home)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

// IsValidSessionChatID prüft strikt auf sichere Chat-IDs ohne Pfadbestandteile.
func IsValidSessionChatID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 64 {
		return false
	}
	if strings.TrimSpace(id) != id {
		return false
	}
	if strings.ContainsAny(id, `/\:`+"\x00") || filepath.Base(id) != id {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// SessionSocketDir liefert /tmp/s0lite-<euid>-<sha256(resolvedHome)[:12]>.
func SessionSocketDir() string {
	resolved := resolveSessionHomePath(Home())
	sum := sha256.Sum256([]byte(resolved))
	hash := hex.EncodeToString(sum[:])[:12]
	return filepath.Join("/tmp", fmt.Sprintf("s0lite-%d-%s", os.Geteuid(), hash))
}

// SessionSocketPath validiert chatID strikt und liefert den vollständigen Socket-Pfad.
func SessionSocketPath(chatID string) (string, error) {
	if !IsValidSessionChatID(chatID) {
		return "", fmt.Errorf("ungültige Chat-ID %q", chatID)
	}
	return filepath.Join(SessionSocketDir(), chatID+".sock"), nil
}
