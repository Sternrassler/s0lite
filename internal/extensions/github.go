package extensions

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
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
		hooks = core.NewHookRegistry()
	}
	ui = core.ResolveUI(ui)
	return &GitHubExtension{
		Hooks:      hooks,
		UI:         ui,
		RawBaseURL: DefaultGitHubRawBaseURL,
		APIBaseURL: DefaultGitHubAPIBaseURL,
	}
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
	if !core.Asking(ctx, g.Hooks, core.ResolveUI(g.UI)) {
		return "", false, nil
	}
	box := tui.NewBox()
	box.Label = "GitHub token"
	box.Secret = true
	box.Note = fmt.Sprintf("401/404 for %s — enter GITHUB_TOKEN for this command (not saved)", termtext.SanitizeTerminalText(src.Name))
	entered, cancelled, err := tui.RunHookDialog(ctx, g.Hooks, core.ResolveUI(g.UI), box)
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
	defer func() { _ = resp.Body.Close() }()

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
	if slices.Contains(strings.Split(rawName, "/"), "..") {
		return "", fmt.Errorf("Path-Traversal in Tarball blockiert: %q", rawName)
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
	absDest := core.AbsClean(destDir)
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
	defer func() { _ = gz.Close() }()

	state := githubTarExtractState{stagingDir: stagingDir}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("Tarball-Lesefehler: %w", err)
		}
		if err := state.extractEntry(tr, hdr); err != nil {
			return "", err
		}
	}

	if state.rootDir == "" {
		return "", errors.New("leerer Tarball ohne Root-Ordner")
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("Tarball-Prüfsummen-/Abschlussfehler: %w", err)
	}

	if err := swapDirAtomic(stagingDir, absDest); err != nil {
		return "", err
	}
	cleanup = false
	return extractRevisionFromRootDir(state.rootDir), nil
}

type githubTarExtractState struct {
	stagingDir string
	rootDir    string
	totalBytes int64
	fileCount  int
}

func (s *githubTarExtractState) extractEntry(tr *tar.Reader, hdr *tar.Header) error {
	switch hdr.Typeflag {
	case tar.TypeXGlobalHeader, tar.TypeXHeader:
		return nil
	case tar.TypeSymlink:
		return fmt.Errorf("Symlink in Tarball blockiert: %q", hdr.Name)
	case tar.TypeLink:
		return fmt.Errorf("Hardlink in Tarball blockiert: %q", hdr.Name)
	case tar.TypeDir, tar.TypeReg:
	default:
		return fmt.Errorf("nicht unterstützter Tar-Eintragstyp %q für %q", hdr.Typeflag, hdr.Name)
	}

	cleaned, err := validateTarEntryPath(hdr.Name)
	if err != nil || cleaned == "." {
		return err
	}

	parts := strings.Split(cleaned, "/")
	top := parts[0]
	if top == "" || top == "." || top == ".." {
		return fmt.Errorf("ungültiger Tar-Root-Ordner %q", hdr.Name)
	}
	if s.rootDir == "" {
		s.rootDir = top
	} else if top != s.rootDir {
		return fmt.Errorf("unerwarteter zweiter Tar-Root-Ordner %q (erwartet %q)", top, s.rootDir)
	}

	if len(parts) == 1 {
		if hdr.Typeflag == tar.TypeDir {
			return nil
		}
		return fmt.Errorf("Datei außerhalb des Tar-Root-Ordners blockiert: %q", hdr.Name)
	}

	targetPath := filepath.Join(append([]string{s.stagingDir}, parts[1:]...)...)
	relCheck, err := filepath.Rel(s.stagingDir, targetPath)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return fmt.Errorf("Zielpfad außerhalb Staging-Verzeichnis blockiert: %q", hdr.Name)
	}

	if hdr.Typeflag == tar.TypeDir {
		return os.MkdirAll(targetPath, 0o755)
	}
	return s.writeRegularEntry(tr, hdr, targetPath)
}

func (s *githubTarExtractState) writeRegularEntry(tr *tar.Reader, hdr *tar.Header, targetPath string) error {
	s.fileCount++
	if s.fileCount > maxGitHubTarballFiles {
		return fmt.Errorf("Tarball überschreitet Dateianzahl-Limit (%d)", maxGitHubTarballFiles)
	}
	if hdr.Size < 0 || s.totalBytes+hdr.Size > maxGitHubTarballBytes {
		return errors.New("Tarball überschreitet Größenlimit")
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, safeTarFilePerm(hdr.Mode))
	if err != nil {
		return err
	}
	remaining := maxGitHubTarballBytes - s.totalBytes
	n, copyErr := io.Copy(outFile, io.LimitReader(tr, remaining+1))
	closeErr := outFile.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n > remaining {
		return errors.New("Tarball überschreitet Größenlimit")
	}
	s.totalBytes += n
	return nil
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
	defer func() { _ = resp.Body.Close() }()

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

// Plugin liefert das gebündelte github-Plugin für die PluginRegistry.
func (g *GitHubExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "github",
		Meta: core.PluginMeta{
			Description: "GitHub-Plugin-Quelle für plugins.manifest und plugins.download",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before(core.HookPluginsManifest, 0, g.onManifest)
			reg.Before(core.HookPluginsDownload, 0, g.onDownload)
		},
	}
}
