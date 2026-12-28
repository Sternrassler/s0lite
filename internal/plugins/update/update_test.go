package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func setupUpdateTestEnv(t *testing.T) (base string, home string, cfg *core.Config, hooks *core.HookRegistry, cmds *core.CommandRegistry, ui *core.UI, stdout *bytes.Buffer, stderr *bytes.Buffer) {
	t.Helper()
	base = t.TempDir()
	home = filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	hooks = core.NewHookRegistry()
	cmds = core.NewCommandRegistry()
	var err error
	cfg, err = core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	stdout = &bytes.Buffer{}
	stderr = &bytes.Buffer{}
	ui = core.NewUI(strings.NewReader(""), stdout, stderr, func() bool { return false })
	ui.IsStdinTTY = func() bool { return false }
	ui.Hooks = hooks
	return
}

func TestKindAndModeDetection(t *testing.T) {
	base, home, cfg, hooks, _, ui, _, _ := setupUpdateTestEnv(t)

	// 1. Binary unter <S0LITE_HOME>/bin -> "binary", Mode Default "on".
	homeBin := filepath.Join(home, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(homeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(homeBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	ext := NewExtension(cfg, hooks, nil, nil, nil, nil, ui)
	ext.ExecutableFunc = func() (string, error) { return homeBin, nil }
	if got := ext.Kind(); got != KindBinary {
		t.Fatalf("Kind() unter HOME/bin = %q, erwartet %q", got, KindBinary)
	}
	if got := ext.Mode(); got != ModeOn {
		t.Fatalf("Mode() Default = %q, erwartet %q", got, ModeOn)
	}

	// Config "update": "off" -> Mode() == "off".
	if err := cfg.Save(map[string]any{"update": "off"}, true); err != nil {
		t.Fatal(err)
	}
	if got := ext.Mode(); got != ModeOff {
		t.Fatalf("Mode() nach config update=off = %q, erwartet %q", got, ModeOff)
	}
	if err := cfg.Save(map[string]any{"update": "on"}, true); err != nil {
		t.Fatal(err)
	}
	if got := ext.Mode(); got != ModeOn {
		t.Fatalf("Mode() nach config update=on = %q, erwartet %q", got, ModeOn)
	}
	// Unbekannter Wert in config.json -> fail-closed ModeOff.
	if err := cfg.Save(map[string]any{"update": "auto"}, true); err != nil {
		t.Fatal(err)
	}
	if got := ext.Mode(); got != ModeOff {
		t.Fatalf("Mode() bei unbekanntem Wert \"auto\" = %q, erwartet %q", got, ModeOff)
	}
	if err := cfg.Save(map[string]any{"update": "on"}, true); err != nil {
		t.Fatal(err)
	}

	// 2. Binary außerhalb eines Git-/Go-Checkouts -> "binary".
	outsideBin := filepath.Join(base, "opt", "s0lite")
	if err := os.MkdirAll(filepath.Dir(outsideBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	ext.ExecutableFunc = func() (string, error) { return outsideBin, nil }
	if got := ext.Kind(); got != KindBinary {
		t.Fatalf("Kind() außerhalb Checkout = %q, erwartet %q", got, KindBinary)
	}

	// 3. Dev-Checkout mit go.mod -> Kind() == "" und Mode() == "off" (trotz update=on).
	goRepo := filepath.Join(base, "repo-gomod")
	subBin := filepath.Join(goRepo, "cmd", "s0lite", "s0lite")
	if err := os.MkdirAll(filepath.Dir(subBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "go.mod"), []byte("module example.com/test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subBin, []byte("dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	ext.ExecutableFunc = func() (string, error) { return subBin, nil }
	if got := ext.Kind(); got != "" {
		t.Fatalf("Kind() im go.mod-Checkout = %q, erwartet \"\"", got)
	}
	if got := ext.Mode(); got != ModeOff {
		t.Fatalf("Mode() im go.mod-Checkout = %q, erwartet %q", got, ModeOff)
	}

	// 4. Dev-Checkout mit .git-Datei (Worktree) -> Kind() == "" und Mode() == "off".
	gitRepo := filepath.Join(base, "repo-gitfile")
	gitBin := filepath.Join(gitRepo, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(gitBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitRepo, ".git"), []byte("gitdir: /tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitBin, []byte("dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	ext.ExecutableFunc = func() (string, error) { return gitBin, nil }
	if got := ext.Kind(); got != "" {
		t.Fatalf("Kind() im .git-Checkout = %q, erwartet \"\"", got)
	}
	if got := ext.Mode(); got != ModeOff {
		t.Fatalf("Mode() im .git-Checkout = %q, erwartet %q", got, ModeOff)
	}

	// 5. Temporäres go run / go test Binary unter $TMPDIR/go-build* -> "" und ModeOff.
	goBuildBin := filepath.Join(os.TempDir(), "go-build999999", "b001", "exe", "s0lite")
	ext.ExecutableFunc = func() (string, error) { return goBuildBin, nil }
	if got := ext.Kind(); got != "" {
		t.Fatalf("Kind() für go-build-Binary = %q, erwartet \"\"", got)
	}
	if got := ext.Mode(); got != ModeOff {
		t.Fatalf("Mode() für go-build-Binary = %q, erwartet %q", got, ModeOff)
	}

	// 6. Fehler bei ExecutableFunc -> "".
	ext.ExecutableFunc = func() (string, error) { return "", errors.New("boom") }
	if got := ext.Kind(); got != "" {
		t.Fatalf("Kind() bei Executable-Fehler = %q, erwartet \"\"", got)
	}
}

func TestSemVerComparison(t *testing.T) {
	cases := []struct {
		current string
		latest  string
		wantNew bool
	}{
		{"0.1.0", "0.2.0", true},
		{"0.1.0", "v0.10.0", true},
		{"v0.1.0", "0.1.0", false},
		{"0.2.0", "0.1.9", false},
		{"0.2.0-rc.1", "0.2.0", true},
		{"0.2.0", "0.2.0-rc.1", false},
		{"0.2.0-rc.1", "0.2.0-rc.2", true},
		{"0.1.0+build1", "0.1.1+build2", true},
		{"0.1.0", "invalid", false},
		{"invalid", "0.2.0", false},
	}
	for _, tc := range cases {
		if got := IsNewerVersion(tc.current, tc.latest); got != tc.wantNew {
			t.Errorf("IsNewerVersion(%q, %q) = %v, erwartet %v", tc.current, tc.latest, got, tc.wantNew)
		}
	}

	// Strikte SemVer-Zeichenklassenprüfung für Pre-Release- und Build-Identifier.
	invalidVersions := []string{
		"0.2.0-rc\n1",
		"0.2.0-rc1\x1b[31m",
		"0.2.0-rc\t1",
		"0.2.0-",
		"0.2.0+",
		"0.2.0+build\n1",
		"0.2.0+build_1",
		"0.2.0-alpha..1",
	}
	for _, raw := range invalidVersions {
		if _, err := ParseSemVer(raw); err == nil {
			t.Errorf("ParseSemVer(%q) hätte Fehler liefern müssen", raw)
		}
	}
	if got := sanitizeSingleLineVersion("v0.2.0-rc\n\r\t1\x1b[31m"); got != "0.2.0-rc1" {
		t.Fatalf("sanitizeSingleLineVersion = %q, erwartet %q", got, "0.2.0-rc1")
	}
}

func TestLatestManifestFormatsAndValidation(t *testing.T) {
	_, _, cfg, hooks, _, ui, _, _ := setupUpdateTestEnv(t)

	payload := []byte("binary-payload-v0.2.0")
	sumHex := sha256HexBytes(payload)
	platformKey := runtime.GOOS + "/" + runtime.GOARCH

	// 1. release.json Format mit relativer Asset-URL.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest/download/release.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":   "v0.2.0",
				"published": "2026-03-01T10:00:00Z",
				"notice":    "Wichtiges Update",
				"assets": map[string]any{
					platformKey: map[string]any{
						"url":    "s0lite-" + runtime.GOOS + "-" + runtime.GOARCH,
						"sha256": strings.ToUpper(sumHex),
					},
				},
			})
		case "/repos/Sternrassler/s0lite/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v0.3.0",
				"published_at": "2026-04-01T10:00:00Z",
				"body":         "GitHub API Release",
				"assets": []map[string]any{
					{
						"name":                 "s0lite-" + runtime.GOOS + "-" + runtime.GOARCH + ".sha256",
						"browser_download_url": "https://example.invalid/ignore.sha256",
						"digest":               "sha256:" + sumHex,
					},
					{
						"name":                 "s0lite-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz",
						"browser_download_url": "https://example.invalid/ignore.tar.gz",
						"digest":               "sha256:" + sumHex,
					},
					{
						"name":                 "s0lite-" + runtime.GOOS + "-" + runtime.GOARCH + ".zip",
						"browser_download_url": "https://example.invalid/ignore.zip",
						"digest":               "sha256:" + sumHex,
					},
					{
						"name":                 "s0lite-" + runtime.GOOS + "-" + runtime.GOARCH,
						"browser_download_url": "https://example.invalid/bin",
						"digest":               "sha256:" + sumHex,
					},
				},
			})
		case "/bad-checksum/releases/latest/download/release.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "0.2.0",
				"assets": map[string]any{
					platformKey: map[string]any{
						"url":    "https://example.invalid/bin",
						"sha256": "abc",
					},
				},
			})
		case "/missing-checksum/releases/latest/download/release.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "0.2.0",
				"assets": map[string]any{
					platformKey: map[string]any{
						"url": "https://example.invalid/bin",
					},
				},
			})
		case "/bad-version/releases/latest/download/release.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "0.2.0-rc\n1",
				"assets": map[string]any{
					platformKey: map[string]any{
						"url":    "https://example.invalid/bin",
						"sha256": sumHex,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ext := NewExtension(cfg, hooks, nil, nil, nil, nil, ui)
	ext.HTTPClient = srv.Client()
	ext.ReleaseBaseURL = srv.URL

	rel, err := ext.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest(release.json) Fehler: %v", err)
	}
	if rel.Version != "0.2.0" || rel.Published != "2026-03-01T10:00:00Z" || rel.Notice != "Wichtiges Update" {
		t.Fatalf("Release-Metadaten unerwartet: %#v", rel)
	}
	wantURL := srv.URL + "/releases/latest/download/s0lite-" + runtime.GOOS + "-" + runtime.GOARCH
	if rel.AssetURL != wantURL {
		t.Fatalf("AssetURL = %q, erwartet %q", rel.AssetURL, wantURL)
	}
	if rel.SHA256 != sumHex {
		t.Fatalf("SHA256 = %q, erwartet %q", rel.SHA256, sumHex)
	}
	if !ext.IsNewer(rel.Version) {
		t.Fatalf("IsNewer(%q) gegen %q sollte true sein", rel.Version, core.Version)
	}

	// 2. GitHub Releases API Format.
	ext.ReleaseBaseURL = srv.URL + "/repos/Sternrassler/s0lite/releases/latest"
	relAPI, err := ext.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest(GitHub API) Fehler: %v", err)
	}
	if relAPI.Version != "0.3.0" || relAPI.Notice != "GitHub API Release" {
		t.Fatalf("GitHub API Release unerwartet: %#v", relAPI)
	}
	if relAPI.AssetURL != "https://example.invalid/bin" {
		t.Fatalf("GitHub API AssetURL = %q, erwartet https://example.invalid/bin (.sha256 muss ignoriert werden)", relAPI.AssetURL)
	}

	// 3. Ungültige Checksumme im Manifest wird strikt abgelehnt.
	ext.ReleaseBaseURL = srv.URL + "/bad-checksum"
	if _, err := ext.Latest(context.Background()); err == nil {
		t.Fatal("Latest() hätte ungültige SHA-256-Checksumme ablehnen müssen")
	}

	// 4. Fehlende Checksumme im Manifest wird strikt abgelehnt.
	ext.ReleaseBaseURL = srv.URL + "/missing-checksum"
	if _, err := ext.Latest(context.Background()); err == nil {
		t.Fatal("Latest() hätte fehlende SHA-256-Checksumme ablehnen müssen")
	}

	// 5. Ungültige Version mit Steuerzeichen/Zeilenumbruch wird abgelehnt.
	ext.ReleaseBaseURL = srv.URL + "/bad-version"
	if _, err := ext.Latest(context.Background()); err == nil {
		t.Fatal("Latest() hätte Version mit Zeilenumbruch ablehnen müssen")
	}

	// 6. HTTP-Fehler nennt abgefragte Manifest-URL und Handlungsempfehlung.
	ext.ReleaseBaseURL = srv.URL + "/not-found"
	_, err = ext.Latest(context.Background())
	if err == nil || !strings.Contains(err.Error(), srv.URL+"/not-found") || !strings.Contains(err.Error(), "/update check") {
		t.Fatalf("HTTP-Fehler sollte URL und Handlungsempfehlung enthalten, bekam: %v", err)
	}

	// 7. HTTPS-Manifest darf nicht auf unsichere HTTP- oder Nicht-HTTP(S)-Asset-URLs herabstufen.
	if _, err := resolveRelativeAssetURL("https://example.invalid/releases/latest/download/release.json", "http://example.invalid/bin", ""); err == nil {
		t.Fatal("HTTPS->HTTP-Downgrade in Asset-URL hätte abgelehnt werden müssen")
	}
	if _, err := resolveRelativeAssetURL("http://127.0.0.1/release.json", "file:///etc/passwd", ""); err == nil {
		t.Fatal("file://-Asset-URL hätte abgelehnt werden müssen")
	}
}

func TestUpdateCommandsModesDialogChecksumAndAtomicReload(t *testing.T) {
	base, home, cfg, hooks, cmds, ui, stdout, _ := setupUpdateTestEnv(t)

	binPath := filepath.Join(home, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBytes := []byte("old-binary-v0.1.0")
	if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}

	newBytes := []byte("new-binary-v0.2.0-content")
	goodSum := sha256HexBytes(newBytes)
	badSum := strings.Repeat("0", 64)
	platformKey := runtime.GOOS + "/" + runtime.GOARCH

	var serveSum atomic.Value
	serveSum.Store(goodSum)
	var downloadHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest/download/release.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":   "0.2.0",
				"published": "2026-03-01",
				"notice":    "Sicherheitsupdate\nZeile 2\t\x1b[31mrot\x1b[0m",
				"assets": map[string]any{
					platformKey: map[string]any{
						"url":    "/releases/latest/download/s0lite-bin",
						"sha256": serveSum.Load().(string),
					},
				},
			})
		case "/releases/latest/download/s0lite-bin":
			downloadHits.Add(1)
			_, _ = w.Write(newBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := chat.NewStore(cfg, hooks, cmds, ui)
	ext := NewExtension(cfg, hooks, nil, store, nil, nil, ui)
	ext.HTTPClient = srv.Client()
	ext.ReleaseBaseURL = srv.URL
	ext.Version = "0.1.0"
	ext.ExecutableFunc = func() (string, error) { return binPath, nil }
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	var reloadCalls atomic.Int32
	ext.ReloadFunc = func(_ context.Context) error {
		reloadCalls.Add(1)
		return nil
	}

	// 1. /update off und /update on persistieren in config.json.
	if code, err := cmds.Run(context.Background(), "/update off"); err != nil || code != 0 {
		t.Fatalf("/update off Fehler (%d, %v)", code, err)
	}
	if got, _ := cfg.Get("update"); got != ModeOff {
		t.Fatalf("config update = %#v, erwartet %q", got, ModeOff)
	}
	if ext.Mode() != ModeOff {
		t.Fatalf("Mode() = %q, erwartet %q", ext.Mode(), ModeOff)
	}
	if code, err := cmds.Run(context.Background(), "/update on"); err != nil || code != 0 {
		t.Fatalf("/update on Fehler (%d, %v)", code, err)
	}
	if got, _ := cfg.Get("update"); got != ModeOn {
		t.Fatalf("config update = %#v, erwartet %q", got, ModeOn)
	}

	// 2. /update check tauscht Binary nicht aus.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/update check"); err != nil || code != 0 {
		t.Fatalf("/update check Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "0.2.0") || !strings.Contains(stdout.String(), "Sicherheitsupdate Zeile 2 rot") {
		t.Fatalf("/update check Ausgabe fehlt normalisierte Version/Notice: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "\x1b") {
		t.Fatalf("/update check Ausgabe enthält unbereinigte ANSI-Sequenz: %q", stdout.String())
	}
	if downloadHits.Load() != 0 || reloadCalls.Load() != 0 {
		t.Fatalf("/update check darf nichts herunterladen oder neu laden (dl=%d reload=%d)", downloadHits.Load(), reloadCalls.Load())
	}

	// 2b. Ungültiger Konfigurationswert für "update" gibt Hinweis bei /update check aus.
	if err := cfg.Save(map[string]any{"update": "auto"}, true); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/update check"); err != nil || code != 0 {
		t.Fatalf("/update check bei ungültiger Config Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), `Ungültiger Konfigurationswert für "update"`) || !strings.Contains(stdout.String(), "auto") {
		t.Fatalf("Warnhinweis für ungültigen update-Config-Wert fehlt: %q", stdout.String())
	}
	if err := cfg.Save(map[string]any{"update": ModeOn}, true); err != nil {
		t.Fatal(err)
	}

	// 3. Non-TTY /update ohne -y tauscht Binary nicht aus.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/update"); err != nil || code != 0 {
		t.Fatalf("/update Non-TTY Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "/update -y") {
		t.Fatalf("/update Non-TTY Hinweis fehlt: %q", stdout.String())
	}
	if downloadHits.Load() != 0 {
		t.Fatal("Non-TTY /update ohne -y darf nicht herunterladen")
	}

	// 4. Dev-Checkout-Schutz: /update -y tauscht Binary im Checkout nicht aus.
	repoBin := filepath.Join(base, "devrepo", "s0lite")
	if err := os.MkdirAll(filepath.Dir(repoBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "devrepo", "go.mod"), []byte("module example.com/dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoBin, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	ext.ExecutableFunc = func() (string, error) { return repoBin, nil }
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/update -y"); err != nil || code != 0 {
		t.Fatalf("/update -y im Dev-Checkout Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "Dev-Checkout") {
		t.Fatalf("Dev-Checkout Hinweis fehlt: %q", stdout.String())
	}
	if downloadHits.Load() != 0 {
		t.Fatal("Dev-Checkout /update -y darf nicht herunterladen")
	}

	// Zurück zum Binary unter HOME/bin.
	ext.ExecutableFunc = func() (string, error) { return binPath, nil }

	// 5. Box-Dialog: "Update now?" ("Update"/"Not now") -> "Not now" bricht ohne Tausch ab.
	var askEnabled atomic.Bool
	askEnabled.Store(true)
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = askEnabled.Load()
		return nil
	})
	var dialogAnswer string
	var seenDialogLabel string
	var seenDialogNote string
	var seenDialogChoices []string
	var seenDialogDescriptions []string
	hooks.Before("input.run", 0, func(c *core.Call) error {
		box := c.Args[0].(*core.DialogBox)
		seenDialogLabel = box.Label
		seenDialogNote = box.Note
		seenDialogChoices = nil
		seenDialogDescriptions = nil
		for _, ch := range box.Choices {
			seenDialogChoices = append(seenDialogChoices, ch.Label)
			seenDialogDescriptions = append(seenDialogDescriptions, ch.Description)
		}
		c.SetResult(dialogAnswer)
		return nil
	})

	dialogAnswer = "Not now"
	if code, err := cmds.Run(context.Background(), "/update"); err != nil || code != 0 {
		t.Fatalf("/update Dialog Not now Fehler (%d, %v)", code, err)
	}
	if seenDialogLabel != "Update now?" {
		t.Fatalf("Dialog Label = %q, erwartet %q", seenDialogLabel, "Update now?")
	}
	if strings.ContainsAny(seenDialogNote, "\r\n\t\x1b") || !strings.Contains(seenDialogNote, "Sicherheitsupdate Zeile 2 rot") {
		t.Fatalf("Dialog Note nicht einzeilig bereinigt: %q", seenDialogNote)
	}
	if !slices.Equal(seenDialogChoices, []string{"Update", "Not now"}) {
		t.Fatalf("Dialog Choices = %v, erwartet [Update, Not now]", seenDialogChoices)
	}
	if !slices.Equal(seenDialogDescriptions, []string{"v0.2.0 installieren und neu starten", "Aktuelle Version behalten"}) {
		t.Fatalf("Dialog Descriptions = %v, erwartet deutsche Beschreibungen", seenDialogDescriptions)
	}
	if downloadHits.Load() != 0 || reloadCalls.Load() != 0 {
		t.Fatal("Not now darf Binary nicht tauschen")
	}

	// 6a. Fehlende Checksumme direkt in installRelease verhindert Download und Binary-Änderung.
	if err := ext.installRelease(context.Background(), Release{
		Version:  "0.2.0",
		AssetURL: srv.URL + "/releases/latest/download/s0lite-bin",
		SHA256:   "",
	}); err == nil {
		t.Fatal("installRelease hätte leere SHA-256-Checksumme ablehnen müssen")
	}
	if downloadHits.Load() != 0 {
		t.Fatal("installRelease darf bei fehlender Checksumme keinen Download starten")
	}

	// 6b. Checksum-Fehler verhindert Austausch und hinterlässt keine Temp-Datei.
	serveSum.Store(badSum)
	code, err := cmds.Run(context.Background(), "/update -y")
	if err == nil || code == 0 {
		t.Fatal("/update -y hätte bei Checksum-Mismatch fehlschlagen müssen")
	}
	if !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("unerwarteter Fehler bei Checksum-Mismatch: %v", err)
	}
	gotDisk, _ := os.ReadFile(binPath)
	if !bytes.Equal(gotDisk, oldBytes) {
		t.Fatalf("Binary wurde trotz Checksum-Fehler verändert: %q", string(gotDisk))
	}
	if reloadCalls.Load() != 0 {
		t.Fatal("Reload darf bei Checksum-Fehler nicht ausgelöst werden")
	}
	entries, _ := os.ReadDir(filepath.Dir(binPath))
	if len(entries) != 1 || entries[0].Name() != "s0lite" {
		t.Fatalf("Temp-Dateien wurden nach Checksum-Fehler nicht aufgeräumt: %v", entries)
	}

	// 7. Erfolgreicher Dialog ("Update") -> atomarer Tausch (0755) + Reload.
	serveSum.Store(goodSum)
	dialogAnswer = "Update"
	if code, err := cmds.Run(context.Background(), "/update"); err != nil || code != 0 {
		t.Fatalf("/update Dialog Update Fehler (%d, %v)", code, err)
	}
	gotDisk, err = os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDisk, newBytes) {
		t.Fatalf("Binary-Inhalt nach Update = %q, erwartet %q", string(gotDisk), string(newBytes))
	}
	info, err := os.Stat(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("Binary-Dateimodus = %04o, erwartet 0755", info.Mode().Perm())
	}
	if reloadCalls.Load() != 1 {
		t.Fatalf("ReloadFunc Aufrufe = %d, erwartet 1", reloadCalls.Load())
	}

	// 8. Default-Reload-Pfad via extensions.ReloadProcess (ExecFunc) bei /update -y.
	if err := os.WriteFile(binPath, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	ext.ReloadFunc = nil
	var execExe string
	var execArgv []string
	ext.ExecFunc = func(argv0 string, argv []string, _ []string) error {
		execExe = argv0
		execArgv = append([]string(nil), argv...)
		return nil
	}
	if code, err := cmds.Run(context.Background(), "/update -y"); err != nil || code != 0 {
		t.Fatalf("/update -y mit ReloadProcess Fehler (%d, %v)", code, err)
	}
	if execExe != binPath || len(execArgv) == 0 || execArgv[0] != binPath {
		t.Fatalf("ReloadProcess Exec = (%q, %v), erwartet %q", execExe, execArgv, binPath)
	}

	// 9. Symlink-Ziel wird aktualisiert ohne den Symlink selbst zu überschreiben.
	realBin := filepath.Join(home, "bin", "s0lite-real")
	linkBin := filepath.Join(home, "bin", "s0lite-link")
	if err := os.WriteFile(realBin, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBin, linkBin); err != nil {
		t.Fatal(err)
	}
	ext.ExecutableFunc = func() (string, error) { return linkBin, nil }
	ext.ReloadFunc = func(_ context.Context) error { return nil }
	if code, err := cmds.Run(context.Background(), "/update -y"); err != nil || code != 0 {
		t.Fatalf("/update -y über Symlink Fehler (%d, %v)", code, err)
	}
	linkInfo, err := os.Lstat(linkBin)
	if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Symlink %q wurde ersetzt statt Ziel zu aktualisieren: info=%v err=%v", linkBin, linkInfo, err)
	}
	gotReal, err := os.ReadFile(realBin)
	if err != nil || !bytes.Equal(gotReal, newBytes) {
		t.Fatalf("Symlink-Ziel wurde nicht aktualisiert: got=%q err=%v", string(gotReal), err)
	}

	// 10. Reload-Fehler nach erfolgreichem Tausch nennt manuellen Neustart.
	if err := os.WriteFile(realBin, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	ext.ReloadFunc = func(_ context.Context) error { return errors.New("exec fehlgeschlagen") }
	stdout.Reset()
	code, err = cmds.Run(context.Background(), "/update -y")
	if err == nil || code == 0 {
		t.Fatal("Reload-Fehler hätte als Fehler zurückgegeben werden müssen")
	}
	if !strings.Contains(err.Error(), "manuell neu starten") || !strings.Contains(stdout.String(), "manuell neu starten") {
		t.Fatalf("Hinweis auf manuellen Neustart fehlt: err=%v stdout=%q", err, stdout.String())
	}
}

func TestBackgroundCheckNotesSanitizationAndF8Passthrough(t *testing.T) {
	_, home, cfg, hooks, cmds, ui, _, _ := setupUpdateTestEnv(t)

	binPath := filepath.Join(home, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	var manifestHits atomic.Int32
	var badManifestHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ansi-version/releases/latest/download/release.json":
			badManifestHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "0.2.0-rc1\x1b[31m",
				"assets": map[string]any{
					runtime.GOOS + "/" + runtime.GOARCH: map[string]any{
						"url":    "https://example.invalid/bin",
						"sha256": sha256HexBytes([]byte("x")),
					},
				},
			})
		case "/releases/latest/download/release.json":
			manifestHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "0.2.0-rc1",
				"assets": map[string]any{
					runtime.GOOS + "/" + runtime.GOARCH: map[string]any{
						"url":    "https://example.invalid/bin",
						"sha256": sha256HexBytes([]byte("x")),
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Manifest-Version mit ANSI-Steuerzeichen ("0.2.0-rc1\x1b[31m") wird im Hintergrundpfad
	// abgewiesen und darf keinen input.notes-Eintrag erzeugen.
	badHooks := core.NewHookRegistry()
	badCmds := core.NewCommandRegistry()
	badUI := core.NewUI(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, func() bool { return false })
	badUI.IsStdinTTY = func() bool { return false }
	badUI.Hooks = badHooks
	badStore := chat.NewStore(cfg, badHooks, badCmds, badUI)
	badKernel := core.NewKernel(cfg, badHooks, badCmds, core.NewPluginRegistry(), badUI)
	badKernel.Plugins = nil
	badInp := extensions.NewInputExtension(cfg, badHooks, badCmds, badKernel, badStore, badUI)
	badInp.AskingFunc = func() bool { return true }
	badInp.RegisterHooks(badHooks)

	badExt := NewExtension(cfg, badHooks, badKernel, badStore, nil, badInp, badUI)
	badExt.HTTPClient = srv.Client()
	badExt.ReleaseBaseURL = srv.URL + "/ansi-version"
	badExt.Version = "0.1.0"
	badExt.ExecutableFunc = func() (string, error) { return binPath, nil }
	testutil.InitPlugin(badExt.Plugin(), badHooks, badCmds)
	defer badExt.Stop()

	if err := badKernel.Start(context.Background()); err != nil {
		t.Fatalf("badKernel.Start Fehler: %v", err)
	}
	badExt.bgWG.Wait()
	if badManifestHits.Load() != 1 {
		t.Fatalf("Hintergrundprüfung für Steuerzeichen-Manifest wurde nicht ausgeführt (hits=%d)", badManifestHits.Load())
	}
	if notes := badInp.Notes(); len(notes) != 0 {
		t.Fatalf("Manifest mit ANSI-Steuerzeichen darf keinen input.notes-Eintrag erzeugen: %#v", notes)
	}

	// 2. Gültige Manifest-Version erzeugt exakten Hinweis in input.notes und F8-Dismiss + Passthrough.
	store := chat.NewStore(cfg, hooks, cmds, ui)
	kernel := core.NewKernel(cfg, hooks, cmds, core.NewPluginRegistry(), ui)
	kernel.Plugins = nil
	inpExt := extensions.NewInputExtension(cfg, hooks, cmds, kernel, store, ui)
	inpExt.AskingFunc = func() bool { return true }
	inpExt.RegisterHooks(hooks)

	ext := NewExtension(cfg, hooks, kernel, store, nil, inpExt, ui)
	ext.HTTPClient = srv.Client()
	ext.ReleaseBaseURL = srv.URL
	ext.Version = "0.1.0"
	ext.ExecutableFunc = func() (string, error) { return binPath, nil }
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)
	defer ext.Stop()

	// Erster kernel.start löst Hintergrundprüfung nicht-blockierend aus.
	if err := kernel.Start(context.Background()); err != nil {
		t.Fatalf("kernel.Start Fehler: %v", err)
	}

	wantNote := "▲ Update available: v0.1.0 -> v0.2.0-rc1, run /update (F8 dismiss)"
	deadline := time.Now().Add(3 * time.Second)
	foundNote := false
	for time.Now().Before(deadline) {
		notes := inpExt.Notes()
		if slices.Contains(notes, wantNote) {
			foundNote = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !foundNote {
		t.Fatalf("Update-Hinweis nicht in input.notes erschienen; notes=%#v", inpExt.Notes())
	}

	// Zweiter kernel.start darf keine erneute Hintergrundprüfung starten.
	if err := kernel.Start(context.Background()); err != nil {
		t.Fatalf("zweiter kernel.Start Fehler: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if manifestHits.Load() != 1 {
		t.Fatalf("Hintergrundprüfung hätte nur beim ersten kernel.start laufen dürfen (hits=%d)", manifestHits.Load())
	}

	// F8 muss Hinweis ausblenden UND durchgereicht werden (Passthrough / false).
	var downstreamF8 atomic.Bool
	hooks.Before("input.key", 50, func(c *core.Call) error {
		if len(c.Args) >= 2 {
			if k, ok := c.Args[1].(extensions.KeyEvent); ok && k.Name == "f8" {
				downstreamF8.Store(true)
			}
		}
		return nil
	})

	events, consumed := extensions.ParseKeys([]byte("\x1b[19~"), true)
	if consumed != len("\x1b[19~") || len(events) != 1 || events[0].Name != "f8" {
		t.Fatalf("ParseKeys F8 unerwartet: events=%#v consumed=%d", events, consumed)
	}

	box := extensions.NewBox()
	box.Session = true
	done, _, err := inpExt.ProcessKey(context.Background(), box, events[0], 80)
	if err != nil || done {
		t.Fatalf("ProcessKey(F8) unerwartet: done=%v err=%v", done, err)
	}
	if !downstreamF8.Load() {
		t.Fatal("F8 wurde verschluckt statt durchgereicht (Passthrough erwartet)")
	}
	for _, note := range inpExt.Notes() {
		if strings.Contains(note, "Update available") {
			t.Fatalf("Update-Hinweis hätte nach F8 ausgeblendet sein müssen: %#v", inpExt.Notes())
		}
	}
}

func TestBackgroundCheckSkippedWhenDevOffOrNonAsking(t *testing.T) {
	base, home, cfg, hooks, cmds, ui, _, _ := setupUpdateTestEnv(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	binPath := filepath.Join(home, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	inpExt := extensions.NewInputExtension(cfg, hooks, cmds, nil, nil, ui)
	inpExt.AskingFunc = func() bool { return false }
	inpExt.RegisterHooks(hooks)

	newTestExt := func(exe string) *Extension {
		ext := NewExtension(cfg, hooks, nil, nil, nil, inpExt, ui)
		ext.HTTPClient = srv.Client()
		ext.ReleaseBaseURL = srv.URL
		ext.ExecutableFunc = func() (string, error) { return exe, nil }
		return ext
	}
	wasStarted := func(ext *Extension) bool {
		ext.mu.Lock()
		defer ext.mu.Unlock()
		return ext.startedOnce
	}

	// Fall 1: Asking == false -> keine Prüfung (eigene Extension-Instanz).
	ext1 := newTestExt(binPath)
	_ = ext1.onKernelStart(&core.Call{Context: context.Background()})
	if wasStarted(ext1) {
		t.Fatal("Fall 1 (Asking=false): Hintergrundprüfung hätte nicht gestartet werden dürfen")
	}
	ext1.Stop()
	if hits.Load() != 0 {
		t.Fatalf("Fall 1 (Asking=false): unerwartete Manifest-Anfragen (hits=%d)", hits.Load())
	}

	// Fall 2: Mode == "off" trotz Asking == true -> keine Prüfung (frische Extension-Instanz).
	inpExt.AskingFunc = func() bool { return true }
	if err := cfg.Save(map[string]any{"update": "off"}, true); err != nil {
		t.Fatal(err)
	}
	ext2 := newTestExt(binPath)
	_ = ext2.onKernelStart(&core.Call{Context: context.Background()})
	if wasStarted(ext2) {
		t.Fatal("Fall 2 (update=off): Hintergrundprüfung hätte nicht gestartet werden dürfen")
	}
	ext2.Stop()
	if hits.Load() != 0 {
		t.Fatalf("Fall 2 (update=off): unerwartete Manifest-Anfragen (hits=%d)", hits.Load())
	}

	// Fall 3: Dev-Checkout (Kind() == "") trotz update=on und Asking == true -> keine Prüfung (frische Extension-Instanz).
	if err := cfg.Save(map[string]any{"update": "on"}, true); err != nil {
		t.Fatal(err)
	}
	devBin := filepath.Join(base, "dev", "s0lite")
	if err := os.MkdirAll(filepath.Dir(devBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "dev", "go.mod"), []byte("module example.com/dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(devBin, []byte("dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	ext3 := newTestExt(devBin)
	_ = ext3.onKernelStart(&core.Call{Context: context.Background()})
	if wasStarted(ext3) {
		t.Fatal("Fall 3 (Dev-Checkout): Hintergrundprüfung hätte nicht gestartet werden dürfen")
	}
	ext3.Stop()
	if hits.Load() != 0 {
		t.Fatalf("Fall 3 (Dev-Checkout): unerwartete Manifest-Anfragen (hits=%d)", hits.Load())
	}

	// Fall 4 (Positiv-Kontrolle): Dieselbe Konstellation mit Kind()=="binary", Mode()=="on"
	// und Asking()==true muss tatsächlich einen Manifest-Hit erzeugen.
	ext4 := newTestExt(binPath)
	defer ext4.Stop()
	_ = ext4.onKernelStart(&core.Call{Context: context.Background()})
	if !wasStarted(ext4) {
		t.Fatal("Positivfall: Hintergrundprüfung hätte gestartet werden müssen")
	}
	ext4.bgWG.Wait()
	if hits.Load() != 1 {
		t.Fatalf("Positivfall: erwartete genau 1 Manifest-Hit, bekam %d", hits.Load())
	}
}

type failRoundTripper struct {
	t *testing.T
}

func (f failRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Fatalf("unerwarteter HTTP-Aufruf an %s", req.URL.String())
	return nil, errors.New("unexpected network call")
}

func TestInstallReleaseRejectsNonLoopbackHTTPAssetURL(t *testing.T) {
	base, _, cfg, hooks, _, ui, _, _ := setupUpdateTestEnv(t)
	binPath := filepath.Join(base, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	ext := NewExtension(cfg, hooks, nil, nil, nil, nil, ui)
	ext.ExecutableFunc = func() (string, error) { return binPath, nil }
	ext.HTTPClient = &http.Client{Transport: failRoundTripper{t: t}}

	rel := Release{
		Version:   "v9.9.9",
		AssetName: "s0lite_linux_amd64",
		AssetURL:  "http://downloads.example.com/s0lite_linux_amd64",
		SHA256:    sha256HexBytes([]byte("new-binary")),
	}
	err := ext.installRelease(context.Background(), rel)
	if err == nil {
		t.Fatal("unsichere Remote-HTTP-Asset-URL hätte abgelehnt werden müssen")
	}
	if !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("Fehlermeldung sollte HTTPS erwähnen, bekam: %v", err)
	}

	for _, host := range []string{"127.0.0.1", "::1", "localhost"} {
		if !isLoopbackAssetHost(host) {
			t.Fatalf("isLoopbackAssetHost(%q) = false, erwartet true", host)
		}
	}
	for _, host := range []string{"example.com", "192.168.1.10", ""} {
		if isLoopbackAssetHost(host) {
			t.Fatalf("isLoopbackAssetHost(%q) = true, erwartet false", host)
		}
	}
}

func TestInstallReleaseBlocksLoopbackRedirectToRemoteHTTP(t *testing.T) {
	base, _, cfg, hooks, _, ui, _, _ := setupUpdateTestEnv(t)
	binPath := filepath.Join(base, "bin", "s0lite")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://downloads.example.com/s0lite_linux_amd64", http.StatusFound)
	}))
	defer srv.Close()

	ext := NewExtension(cfg, hooks, nil, nil, nil, nil, ui)
	ext.ExecutableFunc = func() (string, error) { return binPath, nil }
	ext.HTTPClient = srv.Client()

	rel := Release{
		Version:   "v9.9.9",
		AssetName: "s0lite_linux_amd64",
		AssetURL:  srv.URL + "/asset",
		SHA256:    sha256HexBytes([]byte("new-binary")),
	}
	err := ext.installRelease(context.Background(), rel)
	if err == nil {
		t.Fatal("Redirect von Loopback-HTTP auf externe HTTP-URL hätte abgelehnt werden müssen")
	}
	if !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("Fehlermeldung sollte HTTPS erwähnen, bekam: %v", err)
	}
}

func TestPickAssetSupportsPlatformsManifest(t *testing.T) {
	manifest := `{
		"version": "0.1.1",
		"platforms": {
			"linux/amd64": {
				"url": "https://github.com/Sternrassler/s0lite/releases/download/v0.1.1/s0lite_linux_amd64",
				"sha256": "6110f5ad82bbeb8e054b86342c1536661e61aa74189c3715a6be7fe78103f32a"
			}
		}
	}`
	var raw rawReleaseManifest
	if err := json.Unmarshal([]byte(manifest), &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	key, asset, ok, err := pickAsset(raw, "linux", "amd64")
	if err != nil || !ok {
		t.Fatalf("pickAsset(linux, amd64) = (%q, %v, %v), erwartet ok=true", key, ok, err)
	}
	if key != "linux/amd64" || !strings.HasSuffix(asset.URL, "s0lite_linux_amd64") {
		t.Fatalf("unerwartetes Asset: key=%q url=%q", key, asset.URL)
	}
}
