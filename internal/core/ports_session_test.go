package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsValidSessionChatID(t *testing.T) {
	for _, valid := range []string{"a", "chat01", "chat-1_2", strings.Repeat("x", 64)} {
		if !IsValidSessionChatID(valid) {
			t.Fatalf("IsValidSessionChatID(%q) = false, erwartet true", valid)
		}
	}
	for _, invalid := range []string{"", ".", "..", "../evil", "a/b", "a\\b", "a:b", "bad id", " bad", "bad ", "bad\x00id", strings.Repeat("a", 65)} {
		if IsValidSessionChatID(invalid) {
			t.Fatalf("IsValidSessionChatID(%q) = true, erwartet false", invalid)
		}
	}
}

func TestSessionSocketDirAndPath(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)

	resolved := resolveSessionHomePath(s0Home)
	sum := sha256.Sum256([]byte(resolved))
	wantDir := filepath.Join("/tmp", fmt.Sprintf("s0lite-%d-%s", os.Geteuid(), hex.EncodeToString(sum[:])[:12]))
	if got := SessionSocketDir(); got != wantDir {
		t.Fatalf("SessionSocketDir() = %q, erwartet %q", got, wantDir)
	}

	gotPath, err := SessionSocketPath("chat_42")
	if err != nil {
		t.Fatalf("SessionSocketPath(chat_42) Fehler: %v", err)
	}
	wantPath := filepath.Join(wantDir, "chat_42.sock")
	if gotPath != wantPath {
		t.Fatalf("SessionSocketPath(chat_42) = %q, erwartet %q", gotPath, wantPath)
	}

	if _, err := SessionSocketPath("../escape"); err == nil {
		t.Fatal("SessionSocketPath(../escape) hätte fehlschlagen müssen")
	}
}

func TestSessionResponseJSONTags(t *testing.T) {
	raw, err := json.Marshal(SessionResponse{OK: true, Code: 0})
	if err != nil {
		t.Fatalf("Marshal Fehler: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal Fehler: %v", err)
	}
	if decoded["ok"] != true || decoded["code"] != float64(0) {
		t.Fatalf("JSON-Felder unerwartet: %s", string(raw))
	}
	if _, exists := decoded["output"]; exists {
		t.Fatalf("output sollte omitempty sein: %s", string(raw))
	}
	if _, exists := decoded["error"]; exists {
		t.Fatalf("error sollte omitempty sein: %s", string(raw))
	}

	fullRaw, err := json.Marshal(SessionResponse{OK: false, Output: "out", Error: "boom", Code: 2})
	if err != nil {
		t.Fatalf("Marshal(full) Fehler: %v", err)
	}
	var back SessionResponse
	if err := json.Unmarshal(fullRaw, &back); err != nil {
		t.Fatalf("Unmarshal(full) Fehler: %v", err)
	}
	if back.OK || back.Output != "out" || back.Error != "boom" || back.Code != 2 {
		t.Fatalf("Roundtrip unerwartet: %+v", back)
	}
}
