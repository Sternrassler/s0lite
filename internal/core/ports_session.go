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
	resolved := CanonicalPath(Home())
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
