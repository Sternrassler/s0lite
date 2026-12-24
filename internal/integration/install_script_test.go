package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestInstallScriptPlatformsAndFailClosed(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("repoRoot: %v", err)
	}
	scriptPath := filepath.Join(repoRoot, "scripts", "install.sh")

	tmpDir := t.TempDir()
	distDir := filepath.Join(tmpDir, "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	type platformEntry struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	}
	platforms := map[string]platformEntry{}
	for _, key := range []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"} {
		fname := "s0lite_" + filepath.Base(filepath.Dir(key)) + "_" + filepath.Base(key)
		payload := []byte("#!/usr/bin/env sh\necho s0lite-mock-" + key + "\n")
		binPath := filepath.Join(distDir, fname)
		if err := os.WriteFile(binPath, payload, 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", fname, err)
		}
		sum := sha256.Sum256(payload)
		platforms[key] = platformEntry{
			URL:    "file://" + binPath,
			SHA256: hex.EncodeToString(sum[:]),
		}
	}

	manifestObj := map[string]any{
		"version":   "0.3.1",
		"published": "2026-12-24T14:00:00Z",
		"platforms": platforms,
	}
	prettyBytes, err := json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	compactBytes, err := json.Marshal(manifestObj)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	prettyManifest := filepath.Join(distDir, "release-pretty.json")
	compactManifest := filepath.Join(distDir, "release-compact.json")
	if err := os.WriteFile(prettyManifest, append(prettyBytes, '\n'), 0o644); err != nil {
		t.Fatalf("WriteFile pretty: %v", err)
	}
	if err := os.WriteFile(compactManifest, compactBytes, 0o644); err != nil {
		t.Fatalf("WriteFile compact: %v", err)
	}

	runInstall := func(osOverride, archOverride, manifestURL, installDir string) (string, error) {
		cmd := exec.Command("sh", scriptPath)
		cmd.Env = append(os.Environ(),
			"S0LITE_OS_OVERRIDE="+osOverride,
			"S0LITE_ARCH_OVERRIDE="+archOverride,
			"S0LITE_MANIFEST_URL="+manifestURL,
			"S0LITE_INSTALL_DIR="+installDir,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	cases := []struct {
		name     string
		os       string
		arch     string
		manifest string
		wantKey  string
	}{
		{name: "linux_amd64_pretty", os: "Linux", arch: "x86_64", manifest: prettyManifest, wantKey: "linux/amd64"},
		{name: "linux_arm64_compact", os: "Linux", arch: "aarch64", manifest: compactManifest, wantKey: "linux/arm64"},
		{name: "darwin_amd64_pretty", os: "Darwin", arch: "x86_64", manifest: prettyManifest, wantKey: "darwin/amd64"},
		{name: "darwin_arm64_compact", os: "Darwin", arch: "arm64", manifest: compactManifest, wantKey: "darwin/arm64"},
	}

	for _, tc := range cases {
		instDir := filepath.Join(tmpDir, tc.name)
		out, err := runInstall(tc.os, tc.arch, "file://"+tc.manifest, instDir)
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", tc.name, err, out)
		}
		installed := filepath.Join(instDir, "s0lite")
		info, err := os.Stat(installed)
		if err != nil || info.IsDir() {
			t.Fatalf("%s: expected installed file at %s (err=%v)", tc.name, installed, err)
		}
		got, err := os.ReadFile(installed)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Contains(got, []byte("s0lite-mock-"+tc.wantKey)) {
			t.Fatalf("%s: unexpected binary content %q", tc.name, string(got))
		}
	}

	// Negative 1: target path is an existing directory -> must fail closed.
	dirCollision := filepath.Join(tmpDir, "dir-collision")
	if err := os.MkdirAll(filepath.Join(dirCollision, "s0lite"), 0o755); err != nil {
		t.Fatalf("MkdirAll collision: %v", err)
	}
	if out, err := runInstall("Darwin", "arm64", "file://"+prettyManifest, dirCollision); err == nil {
		t.Fatalf("expected failure when target s0lite is a directory, got success:\n%s", out)
	}

	// Negative 2: insecure http:// URL -> must fail closed.
	if out, err := runInstall("Darwin", "arm64", "http://example.com/release.json", filepath.Join(tmpDir, "http")); err == nil {
		t.Fatalf("expected failure for http:// manifest URL, got success:\n%s", out)
	}

	// Negative 3: tampered SHA-256 -> must fail closed.
	badPlatforms := map[string]platformEntry{
		"darwin/arm64": {
			URL:    platforms["darwin/arm64"].URL,
			SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		},
	}
	badBytes, _ := json.Marshal(map[string]any{"version": "0.3.1", "platforms": badPlatforms})
	badManifest := filepath.Join(distDir, "release-bad.json")
	if err := os.WriteFile(badManifest, badBytes, 0o644); err != nil {
		t.Fatalf("WriteFile bad: %v", err)
	}
	if out, err := runInstall("Darwin", "arm64", "file://"+badManifest, filepath.Join(tmpDir, "bad")); err == nil {
		t.Fatalf("expected failure on SHA-256 mismatch, got success:\n%s", out)
	}
}
