package extensions

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// DefaultGitHubRawBaseURL ist die Basis-URL für GitHub Raw-Manifeste.
	DefaultGitHubRawBaseURL = "https://raw.githubusercontent.com"
	// DefaultGitHubAPIBaseURL ist die Basis-URL für GitHub API-Tarballs.
	DefaultGitHubAPIBaseURL = "https://api.github.com"

	maxGitHubManifestBytes = 1 << 20   // 1 MiB
	maxGitHubTarballBytes  = 256 << 20 // 256 MiB
	maxGitHubTarballFiles  = 10000
)

type githubTokenSessionKey struct{}

type githubTokenSession struct {
	mu       sync.Mutex
	token    string
	prompted bool
}

func (s *githubTokenSession) getToken() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *githubTokenSession) setToken(tok string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.token = tok
	s.mu.Unlock()
}

func (s *githubTokenSession) tryMarkPrompted() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompted {
		return false
	}
	s.prompted = true
	return true
}

func (s *githubTokenSession) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.token = ""
	s.prompted = false
	s.mu.Unlock()
}

func withGitHubTokenSession(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(githubTokenSessionKey{}).(*githubTokenSession); ok {
		return ctx
	}
	return context.WithValue(ctx, githubTokenSessionKey{}, &githubTokenSession{})
}

func clearGitHubTokenSession(ctx context.Context) {
	if ctx == nil {
		return
	}
	if sess, ok := ctx.Value(githubTokenSessionKey{}).(*githubTokenSession); ok && sess != nil {
		sess.clear()
	}
}

func githubTokenSessionFromContext(ctx context.Context) (*githubTokenSession, bool) {
	if ctx != nil {
		if sess, ok := ctx.Value(githubTokenSessionKey{}).(*githubTokenSession); ok && sess != nil {
			return sess, true
		}
	}
	return &githubTokenSession{}, false
}

// GitHubExtension stellt die Plugin-Quelle "github" über Before-Hooks vor
// plugins.manifest und plugins.download bereit.
type GitHubExtension struct {
	Hooks      *core.HookRegistry
	UI         *core.UI
	HTTPClient *http.Client
	RawBaseURL string
	APIBaseURL string
}

// NewGitHubExtension erzeugt eine konfigurierte GitHubExtension.
func NewGitHubExtension(hooks *core.HookRegistry, ui *core.UI) *GitHubExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &GitHubExtension{
		Hooks:      hooks,
		UI:         ui,
		RawBaseURL: DefaultGitHubRawBaseURL,
		APIBaseURL: DefaultGitHubAPIBaseURL,
	}
}

func (g *GitHubExtension) hooks() *core.HookRegistry {
	if g != nil && g.Hooks != nil {
		return g.Hooks
	}
	return core.Hooks
}

func (g *GitHubExtension) ui() *core.UI {
	if g != nil && g.UI != nil {
		return g.UI
	}
	return core.DefaultUI
}

func (g *GitHubExtension) httpClient() *http.Client {
	if g != nil && g.HTTPClient != nil {
		return g.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (g *GitHubExtension) rawBaseURL() string {
	if g != nil && strings.TrimSpace(g.RawBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(g.RawBaseURL), "/")
	}
	return DefaultGitHubRawBaseURL
}

func (g *GitHubExtension) apiBaseURL() string {
	if g != nil && strings.TrimSpace(g.APIBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(g.APIBaseURL), "/")
	}
	return DefaultGitHubAPIBaseURL
}

func escapeGitRef(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "HEAD"
	}
	segs := strings.Split(trimmed, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

func (g *GitHubExtension) promptSecretToken(ctx context.Context, src PluginSource) (string, bool, error) {
	if !asking(ctx, g.hooks(), g.ui()) {
		return "", false, nil
	}
	box := NewBox()
	box.Label = "GitHub token"
	box.Secret = true
	box.Note = fmt.Sprintf("401/404 for %s — enter GITHUB_TOKEN for this command (not saved)", core.SanitizeTerminalText(src.Name))
	entered, cancelled, err := runDialog(ctx, g.hooks(), g.ui(), box)
	if err != nil {
		return "", false, err
	}
	if cancelled {
		return "", false, nil
	}
	tok := strings.TrimSpace(entered)
	if tok == "" {
		return "", false, nil
	}
	return tok, true, nil
}

func (g *GitHubExtension) doGetWithAuth(ctx context.Context, targetURL, accept string, src PluginSource) (*http.Response, error) {
	sess, scoped := githubTokenSessionFromContext(ctx)
	if !scoped {
		defer sess.clear()
	}

	token := sess.getToken()
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}

	send := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "s0lite")
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return g.httpClient().Do(req)
	}

	resp, err := send(token)
	if err != nil {
		return nil, err
	}

	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound) && sess.tryMarkPrompted() {
		if entered, ok, dlgErr := g.promptSecretToken(ctx, src); dlgErr != nil {
			_ = resp.Body.Close()
			return nil, dlgErr
		} else if ok {
			_ = resp.Body.Close()
			sess.setToken(entered)
			return send(entered)
		}
	}

	return resp, nil
}

func extractPluginSourceArg(call *core.Call) (PluginSource, bool) {
	if call == nil || len(call.Args) == 0 {
		return PluginSource{}, false
	}
	switch v := call.Args[0].(type) {
	case PluginSource:
		return v, true
	case *PluginSource:
		if v != nil {
			return *v, true
		}
	}
	return PluginSource{}, false
}

func (g *GitHubExtension) onManifest(call *core.Call) error {
	src, ok := extractPluginSourceArg(call)
	if !ok || src.Kind != "github" {
		return nil
	}
	if !validPluginNameRE.MatchString(src.Name) {
		return fmt.Errorf("ungültiger GitHub-Plugin-Name %q", src.Name)
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}

	ref := escapeGitRef(src.Ref)
	manifestURL := fmt.Sprintf("%s/%s/%s/%s/plugin.json", g.rawBaseURL(), src.Author, src.Repo, ref)

	resp, err := g.doGetWithAuth(ctx, manifestURL, "application/json", src)
	if err != nil {
		return fmt.Errorf("Manifest-Abruf für %s fehlgeschlagen: %w", src.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Manifest für %s nicht abrufbar (HTTP %d)", src.Name, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubManifestBytes+1))
	if err != nil {
		return fmt.Errorf("Manifest-Lesefehler für %s: %w", src.Name, err)
	}
	if len(raw) > maxGitHubManifestBytes {
		return fmt.Errorf("Manifest für %s überschreitet Größenlimit", src.Name)
	}

	var meta core.PluginMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return fmt.Errorf("ungültige plugin.json für %s: %w", src.Name, err)
	}
	call.SetResult(meta)
	return nil
}

func validateTarEntryPath(rawName string) (string, error) {
	if rawName == "" || strings.IndexByte(rawName, 0) >= 0 {
		return "", errors.New("ungültiger Tar-Eintragspfad")
	}
	if strings.Contains(rawName, "\\") {
		return "", fmt.Errorf("unsicherer Backslash in Tar-Pfad %q", rawName)
	}
	if strings.HasPrefix(rawName, "/") || filepath.IsAbs(rawName) {
		return "", fmt.Errorf("absoluter Pfad in Tarball blockiert: %q", rawName)
	}
	for _, seg := range strings.Split(rawName, "/") {
		if seg == ".." {
			return "", fmt.Errorf("Path-Traversal in Tarball blockiert: %q", rawName)
		}
	}
	cleaned := path.Clean(rawName)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("Path-Traversal in Tarball blockiert: %q", rawName)
	}
	return cleaned, nil
}

func extractRevisionFromRootDir(rootDir string) string {
	if idx := strings.LastIndexByte(rootDir, '-'); idx >= 0 && idx+1 < len(rootDir) {
		return rootDir[idx+1:]
	}
	return rootDir
}

func safeTarFilePerm(mode int64) os.FileMode {
	if mode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func extractGitHubTarball(body io.Reader, destDir string) (string, error) {
	absDest := absCleanPath(destDir)
	parentDir := filepath.Dir(absDest)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return "", err
	}

	stagingDir, err := os.MkdirTemp(parentDir, ".gh-stage-*")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	gz, err := gzip.NewReader(body)
	if err != nil {
		return "", fmt.Errorf("ungültiges gzip-Archiv: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var rootDir string
	var totalBytes int64
	var fileCount int

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("Tarball-Lesefehler: %w", err)
		}

		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		case tar.TypeSymlink:
			return "", fmt.Errorf("Symlink in Tarball blockiert: %q", hdr.Name)
		case tar.TypeLink:
			return "", fmt.Errorf("Hardlink in Tarball blockiert: %q", hdr.Name)
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		default:
			return "", fmt.Errorf("nicht unterstützter Tar-Eintragstyp %q für %q", hdr.Typeflag, hdr.Name)
		}

		cleaned, err := validateTarEntryPath(hdr.Name)
		if err != nil {
			return "", err
		}
		if cleaned == "." {
			continue
		}

		parts := strings.Split(cleaned, "/")
		top := parts[0]
		if top == "" || top == "." || top == ".." {
			return "", fmt.Errorf("ungültiger Tar-Root-Ordner %q", hdr.Name)
		}
		if rootDir == "" {
			rootDir = top
		} else if top != rootDir {
			return "", fmt.Errorf("unerwarteter zweiter Tar-Root-Ordner %q (erwartet %q)", top, rootDir)
		}

		if len(parts) == 1 {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return "", fmt.Errorf("Datei außerhalb des Tar-Root-Ordners blockiert: %q", hdr.Name)
		}

		relParts := parts[1:]
		targetPath := filepath.Join(append([]string{stagingDir}, relParts...)...)
		relCheck, err := filepath.Rel(stagingDir, targetPath)
		if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("Zielpfad außerhalb Staging-Verzeichnis blockiert: %q", hdr.Name)
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return "", err
			}
			continue
		}

		fileCount++
		if fileCount > maxGitHubTarballFiles {
			return "", fmt.Errorf("Tarball überschreitet Dateianzahl-Limit (%d)", maxGitHubTarballFiles)
		}
		if hdr.Size < 0 || totalBytes+hdr.Size > maxGitHubTarballBytes {
			return "", errors.New("Tarball überschreitet Größenlimit")
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return "", err
		}
		outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeTarFilePerm(hdr.Mode))
		if err != nil {
			return "", err
		}
		remaining := maxGitHubTarballBytes - totalBytes
		n, copyErr := io.Copy(outFile, io.LimitReader(tr, remaining+1))
		closeErr := outFile.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if n > remaining {
			return "", errors.New("Tarball überschreitet Größenlimit")
		}
		totalBytes += n
	}

	if rootDir == "" {
		return "", errors.New("leerer Tarball ohne Root-Ordner")
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("Tarball-Prüfsummen-/Abschlussfehler: %w", err)
	}

	if err := swapDirAtomic(stagingDir, absDest); err != nil {
		return "", err
	}
	cleanup = false
	return extractRevisionFromRootDir(rootDir), nil
}

func (g *GitHubExtension) onDownload(call *core.Call) error {
	src, ok := extractPluginSourceArg(call)
	if !ok || src.Kind != "github" {
		return nil
	}
	if len(call.Args) < 2 {
		return errors.New("Zielverzeichnis für plugins.download fehlt")
	}
	destDir, ok := call.Args[1].(string)
	if !ok || strings.TrimSpace(destDir) == "" {
		return errors.New("ungültiges Zielverzeichnis für plugins.download")
	}
	if !validPluginNameRE.MatchString(src.Name) {
		return fmt.Errorf("ungültiger GitHub-Plugin-Name %q", src.Name)
	}

	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}

	ref := escapeGitRef(src.Ref)
	tarballURL := fmt.Sprintf("%s/repos/%s/%s/tarball/%s", g.apiBaseURL(), src.Author, src.Repo, ref)

	resp, err := g.doGetWithAuth(ctx, tarballURL, "application/vnd.github+json", src)
	if err != nil {
		return fmt.Errorf("Tarball-Download für %s fehlgeschlagen: %w", src.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Tarball für %s nicht abrufbar (HTTP %d)", src.Name, resp.StatusCode)
	}

	revision, err := extractGitHubTarball(resp.Body, destDir)
	if err != nil {
		return err
	}
	call.SetResult(revision)
	return nil
}

// RegisterHooks registriert Before-Hooks auf plugins.manifest und plugins.download.
func (g *GitHubExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before("plugins.manifest", 0, g.onManifest)
	hooks.Before("plugins.download", 0, g.onDownload)
}

// Register registriert die Hooks der GitHubExtension.
func (g *GitHubExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	g.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte github-Plugin für die PluginRegistry.
func (g *GitHubExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "github",
		Meta: core.PluginMeta{
			Description: "GitHub-Plugin-Quelle für plugins.manifest und plugins.download",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before("plugins.manifest", 0, g.onManifest)
			reg.Before("plugins.download", 0, g.onDownload)
		},
	}
}
