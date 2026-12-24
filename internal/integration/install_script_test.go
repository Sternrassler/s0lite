package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestInstallScriptCurlIndependentGuards(t *testing.T) {
	root := findRepoRoot(t)
	scriptPath := filepath.Join(root, "scripts", "install.sh")
	tmpDir := t.TempDir()

	var plainHTTPHits atomic.Int32
	plainHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHTTPHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer plainHTTP.Close()

	// Build a minimal PATH without curl, containing a fake wget sentinel that must never be invoked.
	noCurlBin := filepath.Join(tmpDir, "no-curl-bin")
	if err := os.MkdirAll(noCurlBin, 0o755); err != nil {
		t.Fatalf("MkdirAll no-curl-bin: %v", err)
	}
	for _, tool := range []string{"uname", "mktemp", "rm", "awk", "sed", "cp", "chmod", "mv", "mkdir", "sha256sum", "shasum"} {
		if p, lookErr := exec.LookPath(tool); lookErr == nil {
			_ = os.Symlink(p, filepath.Join(noCurlBin, tool))
		}
	}
	fakeWget := filepath.Join(noCurlBin, "wget")
	if err := os.WriteFile(fakeWget, []byte("#!/usr/bin/env sh\necho wget-invoked >&2\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile fake wget: %v", err)
	}

	runNoCurl := func(manifestURL, installDir string) (string, error) {
		cmd := exec.Command("sh", scriptPath)
		cmd.Env = envWithOverrides(os.Environ(), map[string]string{
			"PATH":                 noCurlBin,
			"S0LITE_OS_OVERRIDE":   "Darwin",
			"S0LITE_ARCH_OVERRIDE": "arm64",
			"S0LITE_MANIFEST_URL":  manifestURL,
			"S0LITE_INSTALL_DIR":   installDir,
		})
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Missing curl in PATH (with wget available): must fail closed with 'curl erforderlich' and never invoke wget.
	outNoCurl, errNoCurl := runNoCurl("https://example.invalid/release.json", filepath.Join(tmpDir, "no-curl"))
	if errNoCurl == nil || !strings.Contains(outNoCurl, "curl erforderlich") || strings.Contains(outNoCurl, "wget-invoked") {
		t.Fatalf("expected 'curl erforderlich' without invoking wget, err=%v out:\n%s", errNoCurl, outNoCurl)
	}

	// 2. Direct non-HTTPS URLs (http:// and file://): rejected before reaching any downloader.
	if out, err := runNoCurl(plainHTTP.URL+"/release.json", filepath.Join(tmpDir, "http-direct")); err == nil {
		t.Fatalf("expected failure for http:// manifest URL, got success:\n%s", out)
	}
	if out, err := runNoCurl("file://"+fakeWget, filepath.Join(tmpDir, "file-direct")); err == nil {
		t.Fatalf("expected failure for file:// manifest URL, got success:\n%s", out)
	}
	if plainHTTPHits.Load() != 0 {
		t.Fatalf("plain HTTP server must not be contacted on direct http:// rejection, hits=%d", plainHTTPHits.Load())
	}
}

func TestInstallScriptAllPlatformsAndGuards(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed in test environment")
	}

	root := findRepoRoot(t)
	scriptPath := filepath.Join(root, "scripts", "install.sh")
	tmpDir := t.TempDir()

	type platformEntry struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	}

	targets := []struct {
		key  string
		file string
	}{
		{key: "linux/amd64", file: "s0lite_linux_amd64"},
		{key: "linux/arm64", file: "s0lite_linux_arm64"},
		{key: "darwin/amd64", file: "s0lite_darwin_amd64"},
		{key: "darwin/arm64", file: "s0lite_darwin_arm64"},
	}

	payloads := make(map[string][]byte, len(targets))
	hashes := make(map[string]string, len(targets))
	for _, tc := range targets {
		content := []byte("#!/usr/bin/env sh\necho s0lite-mock-" + tc.key + "\n")
		sum := sha256.Sum256(content)
		payloads[tc.file] = content
		hashes[tc.key] = hex.EncodeToString(sum[:])
	}

	// Plain HTTP server that must NEVER be contacted by install.sh / curl across HTTPS -> HTTP redirects.
	var plainHTTPHits atomic.Int32
	plainHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHTTPHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"version":"0.3.1","platforms":{}}`))
	}))
	defer plainHTTP.Close()

	var (
		prettyManifestBytes     []byte
		compactManifestBytes    []byte
		signedManifestBytes     []byte
		badSHAManifestBytes     []byte
		trailingGarbageManifest []byte
		nulURLManifest          []byte
		redirAssetManifest      []byte
		redirManifestHits       atomic.Int32
		redirAssetHits          atomic.Int32
		signedAssetHits         atomic.Int32
	)

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/release-pretty.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(prettyManifestBytes)
		case r.URL.Path == "/release-compact.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(compactManifestBytes)
		case r.URL.Path == "/release-signed.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(signedManifestBytes)
		case r.URL.Path == "/release-bad-sha.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(badSHAManifestBytes)
		case r.URL.Path == "/release-trailing-garbage.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(trailingGarbageManifest)
		case r.URL.Path == "/release-nul-url.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(nulURLManifest)
		case r.URL.Path == "/release-redir-asset.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(redirAssetManifest)
		case r.URL.Path == "/redirect-manifest":
			redirManifestHits.Add(1)
			http.Redirect(w, r, plainHTTP.URL+"/release.json", http.StatusFound)
		case r.URL.Path == "/redirect-asset":
			redirAssetHits.Add(1)
			http.Redirect(w, r, plainHTTP.URL+"/s0lite_darwin_arm64", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/signed/"):
			name := strings.TrimPrefix(r.URL.Path, "/signed/")
			body, ok := payloads[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			// Require accurate JSON escape decoding of \u0026 (&), \u003D (=), and \/ (/).
			if r.URL.RawQuery != "sig=ab%2Bcd&exp=1735084800" || r.URL.Query().Get("sig") != "ab+cd" || r.URL.Query().Get("exp") != "1735084800" {
				http.Error(w, fmt.Sprintf("invalid query params: raw=%q", r.URL.RawQuery), http.StatusForbidden)
				return
			}
			signedAssetHits.Add(1)
			_, _ = w.Write(body)
		case strings.HasPrefix(r.URL.Path, "/dist/"):
			name := strings.TrimPrefix(r.URL.Path, "/dist/")
			body, ok := payloads[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tlsSrv.Close()

	// Export ephemeral TLS server certificate so curl validates TLS cleanly without -k.
	caPath := filepath.Join(tmpDir, "test-ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("WriteFile ca.pem: %v", err)
	}
	curlHome := filepath.Join(tmpDir, "curl-home")
	if err := os.MkdirAll(curlHome, 0o700); err != nil {
		t.Fatalf("MkdirAll curl-home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(curlHome, ".curlrc"), []byte(fmt.Sprintf("cacert = %q\n", caPath)), 0o600); err != nil {
		t.Fatalf("WriteFile .curlrc: %v", err)
	}

	platforms := make(map[string]platformEntry, len(targets))
	for _, tc := range targets {
		platforms[tc.key] = platformEntry{
			URL:    tlsSrv.URL + "/dist/" + tc.file,
			SHA256: hashes[tc.key],
		}
	}
	manifestObj := map[string]any{
		"version":   "0.3.1",
		"notes":     []any{"compact,check", map[string]any{"emoji": "🚀"}},
		"platforms": platforms,
	}
	var err error
	prettyManifestBytes, err = json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	prettyManifestBytes = append(prettyManifestBytes, '\n')
	compactManifestBytes, err = json.Marshal(manifestObj)
	if err != nil {
		t.Fatalf("Marshal compact: %v", err)
	}

	// Build a manifest containing JSON escapes (\u0026 from Go json.Marshal, uppercase \u003D, escaped \/,
	// surrogate pairs, AND legal RFC 8259 \u0000 escapes in unknown metadata keys/values).
	signedRawURL, err := json.Marshal(tlsSrv.URL + "/signed/s0lite_darwin_arm64?sig=ab%2Bcd&exp=1735084800")
	if err != nil {
		t.Fatalf("Marshal signed URL: %v", err)
	}
	if !bytes.Contains(signedRawURL, []byte(`\u0026`)) {
		t.Fatalf("expected Go json.Marshal to emit \\u0026 in %s", signedRawURL)
	}
	escapedSignedURL := strings.Replace(string(signedRawURL), "/signed/", `\/signed\/`, 1)
	escapedSignedURL = strings.Replace(escapedSignedURL, "exp=", `exp\u003D`, 1)
	signedManifestBytes = []byte(fmt.Sprintf(
		`{"version":"0.3.1\u002Brc1","extra\u0000key":"val\u0000ok","meta":{"\u0000":"line1\nline2\t\"quoted\"\\slash\uD83D\uDE80"},"platforms":{"\u0000ignored":{"url":"https://example.invalid/bin","sha256":"00"},"darwin\/arm64":{"\u0000meta":"ok","url":%s,"sha256":%q}}}`,
		escapedSignedURL,
		strings.ToUpper(hashes["darwin/arm64"]),
	))

	// Valid root object followed by an unterminated string on a new line -> must be rejected as malformed JSON.
	trailingGarbageManifest = append(append([]byte{}, compactManifestBytes...), []byte("\n\"unterminated")...)

	// NUL escape inside required asset URL -> must fail closed.
	nulURLManifest = []byte(fmt.Sprintf(
		`{"version":"0.3.1","platforms":{"darwin/arm64":{"url":"%s/dist/s0lite_darwin_arm64\u0000","sha256":%q}}}`,
		tlsSrv.URL,
		hashes["darwin/arm64"],
	))

	badSHAManifestBytes, err = json.Marshal(map[string]any{
		"version": "0.3.1",
		"platforms": map[string]platformEntry{
			"darwin/arm64": {
				URL:    tlsSrv.URL + "/dist/s0lite_darwin_arm64",
				SHA256: strings.Repeat("0", 64),
			},
		},
	})
	if err != nil {
		t.Fatalf("Marshal bad SHA: %v", err)
	}

	redirAssetManifest, err = json.Marshal(map[string]any{
		"version": "0.3.1",
		"platforms": map[string]platformEntry{
			"darwin/arm64": {
				URL:    tlsSrv.URL + "/redirect-asset",
				SHA256: hashes["darwin/arm64"],
			},
		},
	})
	if err != nil {
		t.Fatalf("Marshal redirAssetManifest: %v", err)
	}

	runInstall := func(osOverride, archOverride, manifestURL, installDir string) (string, error) {
		cmd := exec.Command("sh", scriptPath)
		cmd.Env = envWithOverrides(os.Environ(), map[string]string{
			"CURL_CA_BUNDLE":       caPath,
			"SSL_CERT_FILE":        caPath,
			"CURL_HOME":            curlHome,
			"S0LITE_OS_OVERRIDE":   osOverride,
			"S0LITE_ARCH_OVERRIDE": archOverride,
			"S0LITE_MANIFEST_URL":  manifestURL,
			"S0LITE_INSTALL_DIR":   installDir,
		})
		out, runErr := cmd.CombinedOutput()
		return string(out), runErr
	}

	cases := []struct {
		name        string
		os          string
		arch        string
		manifestURL string
		wantKey     string
		wantVer     string
	}{
		{name: "linux_amd64_pretty", os: "Linux", arch: "x86_64", manifestURL: tlsSrv.URL + "/release-pretty.json", wantKey: "linux/amd64", wantVer: "(0.3.1)"},
		{name: "linux_arm64_compact", os: "Linux", arch: "aarch64", manifestURL: tlsSrv.URL + "/release-compact.json", wantKey: "linux/arm64", wantVer: "(0.3.1)"},
		{name: "darwin_amd64_pretty", os: "Darwin", arch: "x86_64", manifestURL: tlsSrv.URL + "/release-pretty.json", wantKey: "darwin/amd64", wantVer: "(0.3.1)"},
		{name: "darwin_arm64_compact", os: "Darwin", arch: "arm64", manifestURL: tlsSrv.URL + "/release-compact.json", wantKey: "darwin/arm64", wantVer: "(0.3.1)"},
		{name: "darwin_arm64_signed_escaped_url", os: "Darwin", arch: "arm64", manifestURL: tlsSrv.URL + "/release-signed.json", wantKey: "darwin/arm64", wantVer: "(0.3.1+rc1)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installDir := filepath.Join(tmpDir, "bin-"+tc.name)
			out, err := runInstall(tc.os, tc.arch, tc.manifestURL, installDir)
			if err != nil {
				t.Fatalf("install.sh failed for %s: %v\nOutput:\n%s", tc.name, err, out)
			}
			if !strings.Contains(out, tc.wantVer) {
				t.Fatalf("expected output to contain %q, got:\n%s", tc.wantVer, out)
			}
			binPath := filepath.Join(installDir, "s0lite")
			info, err := os.Stat(binPath)
			if err != nil {
				t.Fatalf("installed binary missing: %v", err)
			}
			if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
				t.Fatalf("unexpected binary mode: isDir=%v mode=%v", info.IsDir(), info.Mode())
			}
			gotBytes, err := os.ReadFile(binPath)
			if err != nil {
				t.Fatalf("ReadFile installed binary: %v", err)
			}
			wantMarker := "s0lite-mock-" + tc.wantKey
			if !strings.Contains(string(gotBytes), wantMarker) {
				t.Fatalf("installed binary content %q does not contain %q", string(gotBytes), wantMarker)
			}
		})
	}
	if signedAssetHits.Load() != 1 {
		t.Fatalf("expected signed asset endpoint to be hit once, got %d", signedAssetHits.Load())
	}

	// Negative 1: target path is an existing directory -> must fail closed, not place s0lite inside it.
	dirCollision := filepath.Join(tmpDir, "collision")
	if err := os.MkdirAll(filepath.Join(dirCollision, "s0lite"), 0o755); err != nil {
		t.Fatalf("MkdirAll collision: %v", err)
	}
	if out, err := runInstall("Darwin", "arm64", tlsSrv.URL+"/release-compact.json", dirCollision); err == nil {
		t.Fatalf("expected failure when target path is a directory, got success:\n%s", out)
	}

	// Negative 2: HTTPS -> HTTP 302 downgrade redirect on manifest download -> curl must reject redirect fail-closed.
	if out, err := runInstall("Darwin", "arm64", tlsSrv.URL+"/redirect-manifest", filepath.Join(tmpDir, "redir-manifest")); err == nil {
		t.Fatalf("expected failure on HTTPS -> HTTP manifest redirect, got success:\n%s", out)
	}
	if redirManifestHits.Load() != 1 {
		t.Fatalf("expected HTTPS /redirect-manifest endpoint to be reached once by curl, hits=%d", redirManifestHits.Load())
	}
	if plainHTTPHits.Load() != 0 {
		t.Fatalf("plain HTTP target must NEVER be contacted across HTTPS -> HTTP manifest redirect, hits=%d", plainHTTPHits.Load())
	}

	// Negative 3: HTTPS -> HTTP 302 downgrade redirect on binary asset download -> curl must reject redirect fail-closed.
	if out, err := runInstall("Darwin", "arm64", tlsSrv.URL+"/release-redir-asset.json", filepath.Join(tmpDir, "redir-asset")); err == nil {
		t.Fatalf("expected failure on HTTPS -> HTTP asset redirect, got success:\n%s", out)
	}
	if redirAssetHits.Load() != 1 {
		t.Fatalf("expected HTTPS /redirect-asset endpoint to be reached once by curl, hits=%d", redirAssetHits.Load())
	}
	if plainHTTPHits.Load() != 0 {
		t.Fatalf("plain HTTP target must NEVER be contacted across HTTPS -> HTTP asset redirect, hits=%d", plainHTTPHits.Load())
	}

	// Negative 4: trailing unterminated JSON token after valid root object -> must fail closed (single-process awk).
	if out, err := runInstall("Darwin", "arm64", tlsSrv.URL+"/release-trailing-garbage.json", filepath.Join(tmpDir, "trailing-garbage")); err == nil {
		t.Fatalf("expected failure on trailing malformed JSON after root object, got success:\n%s", out)
	}

	// Negative 5: NUL escape inside required asset URL -> must fail closed.
	if out, err := runInstall("Darwin", "arm64", tlsSrv.URL+"/release-nul-url.json", filepath.Join(tmpDir, "nul-url")); err == nil {
		t.Fatalf("expected failure on NUL escape in asset URL, got success:\n%s", out)
	}

	// Negative 6: tampered SHA-256 -> must fail closed.
	if out, err := runInstall("Darwin", "arm64", tlsSrv.URL+"/release-bad-sha.json", filepath.Join(tmpDir, "bad-sha")); err == nil {
		t.Fatalf("expected failure on SHA-256 mismatch, got success:\n%s", out)
	}
}
