package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

type tarTestEntry struct {
	Name       string
	Typeflag   byte
	Body       string
	Linkname   string
	Mode       int64
	PAXRecords map[string]string
}

func buildTarGzBytes(t *testing.T, entries []tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if e.Typeflag == tar.TypeXGlobalHeader {
			pax := e.PAXRecords
			if len(pax) == 0 {
				pax = map[string]string{"comment": "pax-global-header"}
			}
			hdr := &tar.Header{
				Typeflag:   tar.TypeXGlobalHeader,
				Format:     tar.FormatPAX,
				PAXRecords: pax,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			continue
		}
		mode := e.Mode
		if mode == 0 {
			if e.Typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.Name,
			Typeflag: e.Typeflag,
			Mode:     mode,
			Size:     int64(len(e.Body)),
			Linkname: e.Linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.Typeflag == tar.TypeReg && len(e.Body) > 0 {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGitHubManifestDownloadAndRevisionExtraction(t *testing.T) {
	const rev = "a1b2c3d4e5f6"
	var sawRawPath atomic.Value
	var sawTarPath atomic.Value
	var sawAuthHeader atomic.Value

	demoTarball := buildTarGzBytes(t, []tarTestEntry{
		{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": rev}},
		{Name: "acme-demo-" + rev + "/", Typeflag: tar.TypeDir},
		{Name: "acme-demo-" + rev + "/plugin.json", Typeflag: tar.TypeReg, Body: `{"name":"acme/demo","version":"1.2.0"}`},
		{Name: "acme-demo-" + rev + "/prompts/hello.md", Typeflag: tar.TypeReg, Body: "Hello from GitHub"},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			sawAuthHeader.Store(auth)
		}
		switch r.URL.Path {
		case "/acme/demo/HEAD/plugin.json":
			sawRawPath.Store(r.URL.Path)
			_, _ = w.Write([]byte(`{"name":"acme/demo","title":"Demo","version":"1.2.0"}`))
		case "/acme/demo/v1.2.0/plugin.json":
			sawRawPath.Store(r.URL.Path)
			_, _ = w.Write([]byte(`{"name":"acme/demo","title":"Demo","version":"1.2.0"}`))
		case "/repos/acme/demo/tarball/v1.2.0":
			sawTarPath.Store(r.URL.Path)
			_, _ = w.Write(demoTarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("GITHUB_TOKEN", "env-gh-token-123")

	hooks := core.NewHookRegistry()
	gh := NewGitHubExtension(hooks, nil)
	gh.RawBaseURL = srv.URL
	gh.APIBaseURL = srv.URL
	gh.HTTPClient = srv.Client()
	testutil.InitPlugin(gh.Plugin(), hooks, nil)

	// Default ref -> HEAD
	resHead, err := hooks.InvokeContext(context.Background(), "plugins.manifest", nil, PluginSource{
		Kind: "github", Name: "acme/demo", Author: "acme", Repo: "demo",
	})
	if err != nil {
		t.Fatalf("Manifest HEAD Fehler: %v", err)
	}
	metaHead := resHead.(core.PluginMeta)
	if gotRaw, _ := sawRawPath.Load().(string); gotRaw != "/acme/demo/HEAD/plugin.json" || metaHead.Version != "1.2.0" {
		t.Fatalf("Manifest HEAD unerwartet: path=%q meta=%+v", gotRaw, metaHead)
	}

	// Explizite Ref -> v1.2.0 + Download
	src := PluginSource{Kind: "github", Name: "acme/demo", Author: "acme", Repo: "demo", Ref: "v1.2.0"}
	if _, err := hooks.InvokeContext(context.Background(), "plugins.manifest", nil, src); err != nil {
		t.Fatalf("Manifest v1.2.0 Fehler: %v", err)
	}
	if gotRaw, _ := sawRawPath.Load().(string); gotRaw != "/acme/demo/v1.2.0/plugin.json" {
		t.Fatalf("Manifest Pfad = %q", gotRaw)
	}

	destDir := filepath.Join(t.TempDir(), "plugins", "acme", "demo")
	dlRes, err := hooks.InvokeContext(context.Background(), "plugins.download", nil, src, destDir)
	if err != nil {
		t.Fatalf("Download Fehler: %v", err)
	}
	if gotTar, _ := sawTarPath.Load().(string); gotTar != "/repos/acme/demo/tarball/v1.2.0" {
		t.Fatalf("Tarball Pfad = %q", gotTar)
	}
	if dlRes != rev {
		t.Fatalf("extrahierte Revision = %q, erwartet %q", dlRes, rev)
	}
	promptRaw, err := os.ReadFile(filepath.Join(destDir, "prompts", "hello.md"))
	if err != nil || string(promptRaw) != "Hello from GitHub" {
		t.Fatalf("Entpackte Datei unerwartet: (%q, %v)", string(promptRaw), err)
	}
	if gotAuth, _ := sawAuthHeader.Load().(string); gotAuth != "Bearer env-gh-token-123" {
		t.Fatalf("Authorization Header = %q, erwartet Bearer env-gh-token-123", gotAuth)
	}
	if got := extractRevisionFromRootDir("my-org-my-repo-deadbeef"); got != "deadbeef" {
		t.Fatalf("extractRevisionFromRootDir mit Bindestrich = %q, erwartet deadbeef", got)
	}
}

func TestGitHubTarballBlocksTraversalSymlinksAndHardlinks(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarTestEntry
	}{
		{
			name: "dotdot-traversal",
			entries: []tarTestEntry{
				{Name: "acme-demo-abc/", Typeflag: tar.TypeDir},
				{Name: "acme-demo-abc/../../evil.txt", Typeflag: tar.TypeReg, Body: "pwn"},
			},
		},
		{
			name: "leading-dotdot",
			entries: []tarTestEntry{
				{Name: "../evil.txt", Typeflag: tar.TypeReg, Body: "pwn"},
			},
		},
		{
			name: "absolute-path",
			entries: []tarTestEntry{
				{Name: "/etc/passwd", Typeflag: tar.TypeReg, Body: "pwn"},
			},
		},
		{
			name: "symlink",
			entries: []tarTestEntry{
				{Name: "acme-demo-abc/", Typeflag: tar.TypeDir},
				{Name: "acme-demo-abc/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
			},
		},
		{
			name: "hardlink",
			entries: []tarTestEntry{
				{Name: "acme-demo-abc/", Typeflag: tar.TypeDir},
				{Name: "acme-demo-abc/plugin.json", Typeflag: tar.TypeReg, Body: `{}`},
				{Name: "acme-demo-abc/hard", Typeflag: tar.TypeLink, Linkname: "acme-demo-abc/plugin.json"},
			},
		},
		{
			name: "backslash-path",
			entries: []tarTestEntry{
				{Name: "acme-demo-abc\\", Typeflag: tar.TypeDir},
				{Name: "acme-demo-abc\\..\\evil", Typeflag: tar.TypeReg, Body: "pwn"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tb := buildTarGzBytes(t, tc.entries)
			destDir := filepath.Join(t.TempDir(), "target", "acme", "demo")
			if _, err := extractGitHubTarball(bytes.NewReader(tb), destDir); err == nil {
				t.Fatalf("Fall %s hätte blockiert werden müssen", tc.name)
			}
			if _, err := os.Stat(destDir); !os.IsNotExist(err) {
				t.Fatalf("Zielverzeichnis %s darf nach blockiertem Tarball nicht existieren", destDir)
			}
		})
	}
}

func TestGitHubEphemeralSecretDialogOn401And404NotPersisted(t *testing.T) {
	const secretToken = "ghp_super_ephemeral_secret_987654"

	for _, failStatus := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(http.StatusText(failStatus), func(t *testing.T) {
			t.Setenv("GITHUB_TOKEN", "")
			privTarball := buildTarGzBytes(t, []tarTestEntry{
				{Name: "acme-priv-rev999/", Typeflag: tar.TypeDir},
				{Name: "acme-priv-rev999/plugin.json", Typeflag: tar.TypeReg, Body: `{"name":"acme/priv","version":"1.0.0"}`},
			})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+secretToken {
					http.Error(w, "denied", failStatus)
					return
				}
				switch r.URL.Path {
				case "/acme/priv/HEAD/plugin.json":
					_, _ = w.Write([]byte(`{"name":"acme/priv","version":"1.0.0"}`))
				case "/repos/acme/priv/tarball/HEAD":
					_, _ = w.Write(privTarball)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			_, hooks, cmds, plugins, kernel, _, _, _, _, stdout, stderr := setupPluginsTestEnv(t)
			gh := NewGitHubExtension(hooks, nil)
			gh.RawBaseURL = srv.URL
			gh.APIBaseURL = srv.URL
			gh.HTTPClient = srv.Client()
			plugins.RegisterBundled(gh.Plugin())

			if err := kernel.Configure(nil); err != nil {
				t.Fatal(err)
			}

			// 1. Non-TTY auf 401/404 fragt keinen Secret-Dialog und schlägt fehl ohne Token-Leak.
			if code, err := cmds.Run(context.Background(), "/plugins install -y acme/priv"); err == nil || code == 0 {
				t.Fatalf("Non-TTY ohne GITHUB_TOKEN hätte fehlschlagen müssen: (%d, %v)", code, err)
			}

			// 2. TTY mit Secret-Dialog: fragt EINMALIG für Manifest+Download zusammen und speichert NICHTS auf Disk.
			var askOn atomic.Bool
			askOn.Store(true)
			hooks.After("input.asking", 0, func(c *core.Call) error {
				c.Result = askOn.Load()
				return nil
			})

			var secretPrompts atomic.Int32
			hooks.Before("input.run", 0, func(c *core.Call) error {
				box := c.Args[0].(*tui.Box)
				if box.Secret {
					secretPrompts.Add(1)
					c.SetResult(secretToken)
					return nil
				}
				c.SetResult("install")
				return nil
			})

			stdout.Reset()
			stderr.Reset()
			if code, err := cmds.Run(context.Background(), "/plugins install acme/priv"); err != nil || code != 0 {
				t.Fatalf("TTY /plugins install mit Secret-Dialog = (%d, %v)", code, err)
			}
			if secretPrompts.Load() != 1 {
				t.Fatalf("Erwartete genau 1 Secret-Dialog pro Command, bekam %d", secretPrompts.Load())
			}

			// 3. Token darf nach dem Command weder im Speicher noch auf Disk oder in Logs/Output stehen.
			if strings.Contains(stdout.String()+stderr.String(), secretToken) {
				t.Fatal("GITHUB_TOKEN darf niemals in stdout/stderr erscheinen")
			}
			if os.Getenv("GITHUB_TOKEN") != "" {
				t.Fatal("GITHUB_TOKEN darf nicht in os.Environ gesetzt werden")
			}

			s0Home := core.Home()
			err := filepath.WalkDir(s0Home, func(path string, d os.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				raw, readErr := os.ReadFile(path)
				if readErr != nil {
					return readErr
				}
				if strings.Contains(string(raw), secretToken) {
					t.Fatalf("GITHUB_TOKEN wurde unzulässig auf Disk persistiert: %s", path)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}

			// 4. Nächster Command ohne Env darf den alten Token nicht mehr im Speicher haben -> erneut 401/404.
			askOn.Store(false)
			if code, err := cmds.Run(context.Background(), "/plugins check acme/priv"); err == nil || code == 0 {
				t.Fatalf("Zweiter Command hätte ohne Token fehlschlagen müssen (Token darf nicht gecacht bleiben): (%d, %v)", code, err)
			}
		})
	}
}
