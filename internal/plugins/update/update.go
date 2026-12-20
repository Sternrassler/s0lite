package update

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

const (
	// PluginName ist der kanonische Name des gebündelten Update-Plugins.
	PluginName = "s0lite/update"
	// DefaultReleaseBaseURL ist die Standard-Basis-URL für Release-Manifeste.
	DefaultReleaseBaseURL = "https://github.com/Sternrassler/s0lite"

	// KindBinary kennzeichnet ein installiertes Release-Binary außerhalb eines Dev-Checkouts.
	KindBinary = "binary"
	// ModeOn aktiviert die automatische Hintergrund-Updateprüfung beim Start.
	ModeOn = "on"
	// ModeOff deaktiviert die automatische Updateprüfung.
	ModeOff = "off"

	maxManifestBytes = 1 << 20   // 1 MiB
	maxBinaryBytes   = 256 << 20 // 256 MiB
	defaultTimeout   = 30 * time.Second
	bgCheckTimeout   = 10 * time.Second
)

// Release beschreibt die geparsten Release-Metadaten inklusive verifiziertem Plattform-Asset.
type Release struct {
	Version   string
	Published string
	Notice    string
	AssetName string
	AssetURL  string
	SHA256    string
}

// SemVer repräsentiert eine geparste SemVer-Version.
type SemVer struct {
	Core       []int
	PreRelease []string
}

// ParseSemVer parst eine Versionszeichenkette (optional mit führendem "v", Pre-Release und Build-Metadaten).
// Pre-Release- und Build-Identifier werden streng nach SemVer 2.0.0 auf [0-9A-Za-z-] geprüft.
func ParseSemVer(raw string) (SemVer, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SemVer{}, errors.New("Versionsangabe darf nicht leer sein")
	}
	if strings.ContainsAny(s, "\r\n\t") {
		return SemVer{}, fmt.Errorf("ungültige Version %q", raw)
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return SemVer{}, fmt.Errorf("ungültige Version %q", raw)
	}
	if plus := strings.IndexByte(s, '+'); plus >= 0 {
		buildRaw := s[plus+1:]
		if buildRaw == "" {
			return SemVer{}, fmt.Errorf("ungültige Build-Metadaten in %q", raw)
		}
		for _, id := range strings.Split(buildRaw, ".") {
			if !isSemVerIdent(id) {
				return SemVer{}, fmt.Errorf("ungültige Build-Metadaten in %q", raw)
			}
		}
		s = s[:plus]
	}
	preRaw := ""
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		preRaw = s[dash+1:]
		if preRaw == "" {
			return SemVer{}, fmt.Errorf("ungültige Pre-Release-Angabe in %q", raw)
		}
		s = s[:dash]
	}
	if s == "" {
		return SemVer{}, fmt.Errorf("ungültige Version %q", raw)
	}

	parts := strings.Split(s, ".")
	coreNums := make([]int, len(parts))
	for i, part := range parts {
		if part == "" || !isASCIIDigits(part) {
			return SemVer{}, fmt.Errorf("ungültige Version %q", raw)
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return SemVer{}, fmt.Errorf("ungültige Version %q", raw)
		}
		coreNums[i] = n
	}

	var pre []string
	if preRaw != "" {
		pre = strings.Split(preRaw, ".")
		for _, id := range pre {
			if !isSemVerIdent(id) {
				return SemVer{}, fmt.Errorf("ungültige Pre-Release-Angabe in %q", raw)
			}
		}
	}

	return SemVer{
		Core:       coreNums,
		PreRelease: pre,
	}, nil
}

func isSemVerIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !isDigit && !isAlpha && c != '-' {
			return false
		}
	}
	return true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compareSemVerStruct(a, b SemVer) int {
	n := max(len(a.Core), len(b.Core))
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(a.Core) {
			va = a.Core[i]
		}
		if i < len(b.Core) {
			vb = b.Core[i]
		}
		if c := cmp.Compare(va, vb); c != 0 {
			return c
		}
	}

	aPre := len(a.PreRelease) > 0
	bPre := len(b.PreRelease) > 0
	if !aPre && !bPre {
		return 0
	}
	if !aPre && bPre {
		return 1
	}
	if aPre && !bPre {
		return -1
	}

	m := min(len(a.PreRelease), len(b.PreRelease))
	for i := 0; i < m; i++ {
		pa := a.PreRelease[i]
		pb := b.PreRelease[i]
		if pa == pb {
			continue
		}
		aNum := isASCIIDigits(pa)
		bNum := isASCIIDigits(pb)
		switch {
		case aNum && bNum:
			na, errA := strconv.Atoi(pa)
			nb, errB := strconv.Atoi(pb)
			if errA == nil && errB == nil {
				if c := cmp.Compare(na, nb); c != 0 {
					return c
				}
			}
			return cmp.Compare(pa, pb)
		case aNum && !bNum:
			return -1
		case !aNum && bNum:
			return 1
		default:
			return cmp.Compare(pa, pb)
		}
	}
	return cmp.Compare(len(a.PreRelease), len(b.PreRelease))
}

// CompareSemVer vergleicht zwei SemVer-Versionen (-1, 0, +1).
func CompareSemVer(a, b string) (int, error) {
	va, err := ParseSemVer(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseSemVer(b)
	if err != nil {
		return 0, err
	}
	return compareSemVerStruct(va, vb), nil
}

// IsNewerVersion meldet deterministisch, ob latest neuer als current ist.
func IsNewerVersion(current, latest string) bool {
	c, err := CompareSemVer(current, latest)
	if err != nil {
		return false
	}
	return c < 0
}

func stripVersionPrefix(v string) string {
	trimmed := strings.TrimSpace(v)
	if len(trimmed) > 0 && (trimmed[0] == 'v' || trimmed[0] == 'V') {
		return strings.TrimSpace(trimmed[1:])
	}
	return trimmed
}

const (
	maxDialogNoticeRunes  = 160
	maxDisplayNoticeRunes = 240
)

func sanitizeSingleLineVersion(v string) string {
	cleaned := core.SanitizeTerminalText(stripVersionPrefix(v))
	cleaned = strings.NewReplacer("\r", "", "\n", "", "\t", "").Replace(cleaned)
	return strings.TrimSpace(cleaned)
}

func sanitizeSingleLineText(s string, maxRunes int) string {
	cleaned := core.SanitizeTerminalText(s)
	cleaned = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(cleaned)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if maxRunes > 0 {
		runes := []rune(cleaned)
		if len(runes) > maxRunes {
			if maxRunes <= 1 {
				return "…"
			}
			return string(runes[:maxRunes-1]) + "…"
		}
	}
	return cleaned
}

// Extension implementiert s0lite/update: Installationsart-Erkennung, Release-Abruf,
// Hintergrundprüfung beim Session-Start mit input.notes + F8-Dismiss sowie /update.
type Extension struct {
	Config         *core.Config
	Hooks          *core.HookRegistry
	Kernel         *core.Kernel
	Store          *chat.Store
	Agent          *agent.Agent
	Input          *extensions.InputExtension
	UI             *core.UI
	HTTPClient     *http.Client
	ReleaseBaseURL string
	ExecutableFunc func() (string, error)
	ExecFunc       func(argv0 string, argv []string, envv []string) error
	ReloadFunc     func(ctx context.Context) error
	IsTurnActive   func() bool
	Version        string
	GOOS           string
	GOARCH         string

	AllowInsecureHTTP bool

	registeredAsPlugin atomic.Bool

	mu             sync.Mutex
	startedOnce    bool
	stopped        bool
	dismissed      bool
	hasAvailable   bool
	available      Release
	bgCancel       context.CancelFunc
	bgWG           sync.WaitGroup
	kindCached     bool
	kindCachedHome string
	kindCachedVal  string
}

// NewExtension erzeugt eine konfigurierte Update-Extension.
func NewExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	ag *agent.Agent,
	inp *extensions.InputExtension,
	ui *core.UI,
) *Extension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Extension{
		Config:         cfg,
		Hooks:          hooks,
		Kernel:         kernel,
		Store:          store,
		Agent:          ag,
		Input:          inp,
		UI:             ui,
		ReleaseBaseURL: DefaultReleaseBaseURL,
	}
}

func (e *Extension) hooks() *core.HookRegistry {
	if e != nil && e.Hooks != nil {
		return e.Hooks
	}
	return core.Hooks
}

func (e *Extension) ui() *core.UI {
	if e != nil && e.UI != nil {
		return e.UI
	}
	return core.DefaultUI
}

func (e *Extension) config() *core.Config {
	if e != nil && e.Config != nil {
		return e.Config
	}
	if e != nil && e.Kernel != nil && e.Kernel.Config != nil {
		return e.Kernel.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (e *Extension) httpClient() *http.Client {
	if e != nil && e.HTTPClient != nil {
		return e.HTTPClient
	}
	return &http.Client{
		Timeout: defaultTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("zu viele HTTP-Weiterleitungen")
			}
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return errors.New("Weiterleitung von HTTPS auf unsicheres Protokoll abgelehnt")
			}
			return nil
		},
	}
}

func (e *Extension) releaseBaseURL() string {
	if e != nil && strings.TrimSpace(e.ReleaseBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(e.ReleaseBaseURL), "/")
	}
	return DefaultReleaseBaseURL
}

func (e *Extension) executablePath() (string, error) {
	fn := os.Executable
	if e != nil && e.ExecutableFunc != nil {
		fn = e.ExecutableFunc
	}
	return fn()
}

func (e *Extension) currentVersion() string {
	if e != nil && strings.TrimSpace(e.Version) != "" {
		return strings.TrimSpace(e.Version)
	}
	return core.Version
}

func (e *Extension) goos() string {
	if e != nil && strings.TrimSpace(e.GOOS) != "" {
		return strings.TrimSpace(e.GOOS)
	}
	return runtime.GOOS
}

func (e *Extension) goarch() string {
	if e != nil && strings.TrimSpace(e.GOARCH) != "" {
		return strings.TrimSpace(e.GOARCH)
	}
	return runtime.GOARCH
}

func (e *Extension) turnActive() bool {
	if e == nil {
		return false
	}
	if e.IsTurnActive != nil {
		return e.IsTurnActive()
	}
	if e.Agent != nil {
		return !e.Agent.Idle()
	}
	if e.Kernel != nil && e.Kernel.Busy() {
		return true
	}
	return false
}

func (e *Extension) isPluginActive() bool {
	if e == nil {
		return false
	}
	if !e.registeredAsPlugin.Load() {
		return true
	}
	if e.Kernel == nil || e.Kernel.Plugins == nil {
		return true
	}
	for _, p := range e.Kernel.Plugins.Loaded() {
		if p.Name == PluginName {
			return true
		}
	}
	return false
}

func (e *Extension) refresh() {
	if e != nil && e.Input != nil {
		e.Input.Refresh()
	}
}

func (e *Extension) asking(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if extensions.IsRemoteSession(ctx) {
		return false
	}
	return extensions.Asking(ctx, e.hooks(), e.ui())
}

func absClean(path string) string {
	cleaned := filepath.Clean(path)
	if abs, err := filepath.Abs(cleaned); err == nil {
		return filepath.Clean(abs)
	}
	return cleaned
}

func resolveExistingAncestors(path string) string {
	clean := absClean(path)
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

func isUnderDir(path, dir string) bool {
	rel, err := filepath.Rel(absClean(dir), absClean(path))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hasDevCheckoutMarker(startDir string) bool {
	dir := absClean(startDir)
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		if info, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !info.IsDir() {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func isEphemeralGoBuildBinary(path string) bool {
	tmpDir := os.TempDir()
	if strings.TrimSpace(tmpDir) == "" {
		return false
	}
	resolvedTmp := resolveExistingAncestors(tmpDir)
	cleanPath := absClean(path)
	var rel string
	var matched bool
	for _, base := range []string{absClean(tmpDir), resolvedTmp} {
		r, err := filepath.Rel(base, cleanPath)
		if err == nil && r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			rel = r
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	return len(parts) >= 2 && strings.HasPrefix(parts[0], "go-build")
}

// Kind erkennt die Installationsart des laufenden Binaries:
// "binary" für installierte Release-Binaries (unter <core.Home()>/bin bzw. außerhalb
// eines Git-/Go-Checkouts) oder "" im lokalen Dev-Checkout sowie bei temporären
// `go run`-/`go test`-Builds unter $TMPDIR/go-build*.
// Für das reale Prozess-Binary (ExecutableFunc == nil) wird das Ergebnis pro Home-Pfad gecacht.
func (e *Extension) Kind() string {
	useCache := e != nil && e.ExecutableFunc == nil
	home := core.Home()
	if useCache {
		e.mu.Lock()
		if e.kindCached && e.kindCachedHome == home {
			val := e.kindCachedVal
			e.mu.Unlock()
			return val
		}
		e.mu.Unlock()
	}

	kind := e.detectKind(home)
	if useCache {
		e.mu.Lock()
		e.kindCached = true
		e.kindCachedHome = home
		e.kindCachedVal = kind
		e.mu.Unlock()
	}
	return kind
}

func (e *Extension) detectKind(home string) string {
	exe, err := e.executablePath()
	if err != nil || strings.TrimSpace(exe) == "" {
		return ""
	}

	absExe := absClean(exe)
	resolvedExe := resolveExistingAncestors(absExe)

	binDir := filepath.Join(home, "bin")
	resolvedBinDir := resolveExistingAncestors(binDir)
	if isUnderDir(absExe, binDir) || isUnderDir(resolvedExe, binDir) || isUnderDir(resolvedExe, resolvedBinDir) {
		return KindBinary
	}

	if isEphemeralGoBuildBinary(absExe) || isEphemeralGoBuildBinary(resolvedExe) {
		return ""
	}

	if hasDevCheckoutMarker(filepath.Dir(absExe)) || hasDevCheckoutMarker(filepath.Dir(resolvedExe)) {
		return ""
	}
	return KindBinary
}

func parseUpdateModeValue(val any) (string, bool) {
	if val == nil {
		return ModeOn, true
	}
	switch v := val.(type) {
	case bool:
		if !v {
			return ModeOff, true
		}
		return ModeOn, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case ModeOff, "false", "0", "no":
			return ModeOff, true
		case ModeOn, "true", "1", "yes", "":
			return ModeOn, true
		default:
			return ModeOff, false
		}
	default:
		return ModeOff, false
	}
}

// Mode liest den Konfigurationswert "update" ("on" als Default oder "off") und
// liefert im lokalen Dev-Checkout (Kind() == "") sowie bei unbekannten Konfigurationswerten
// fail-closed "off".
func (e *Extension) Mode() string {
	if e.Kind() == "" {
		return ModeOff
	}
	cfg := e.config()
	if cfg == nil {
		return ModeOn
	}
	if val, ok := cfg.Get("update"); ok && val != nil {
		mode, _ := parseUpdateModeValue(val)
		return mode
	}
	return ModeOn
}

// IsNewer prüft deterministisch per SemVer, ob latestVersion neuer als core.Version ist.
func (e *Extension) IsNewer(latestVersion string) bool {
	return IsNewerVersion(e.currentVersion(), latestVersion)
}

type rawReleaseManifest struct {
	Version     string            `json:"version"`
	TagName     string            `json:"tag_name"`
	Published   string            `json:"published"`
	PublishedAt string            `json:"published_at"`
	Notice      string            `json:"notice"`
	Body        string            `json:"body"`
	Assets      json.RawMessage   `json:"assets"`
	Platforms   json.RawMessage   `json:"platforms"`
	Checksums   map[string]string `json:"checksums"`
}

type rawReleaseAsset struct {
	Name               string `json:"name"`
	Platform           string `json:"platform"`
	OS                 string `json:"os"`
	GOOS               string `json:"goos"`
	Arch               string `json:"arch"`
	GOARCH             string `json:"goarch"`
	URL                string `json:"url"`
	BrowserDownloadURL string `json:"browser_download_url"`
	SHA256             string `json:"sha256"`
	Checksum           string `json:"checksum"`
	Digest             string `json:"digest"`
}

func (e *Extension) manifestURL() string {
	base := e.releaseBaseURL()
	switch {
	case strings.HasSuffix(base, ".json"):
		return base
	case strings.HasSuffix(base, "/releases/latest/download"):
		return base + "/release.json"
	case strings.HasSuffix(base, "/releases/latest"):
		return base
	default:
		return base + "/releases/latest/download/release.json"
	}
}

func parseSHA256Hex(raw string) (string, []byte, error) {
	cleaned := strings.TrimSpace(raw)
	if len(cleaned) >= 7 && strings.EqualFold(cleaned[:7], "sha256:") {
		cleaned = strings.TrimSpace(cleaned[7:])
	}
	if len(cleaned) != 64 {
		return "", nil, errors.New("ungültige oder fehlende 64-stellige Hex-SHA-256-Checksumme")
	}
	decoded, err := hex.DecodeString(cleaned)
	if err != nil || len(decoded) != sha256.Size {
		return "", nil, errors.New("ungültige Hex-SHA-256-Checksumme")
	}
	return strings.ToLower(cleaned), decoded, nil
}

func assetNameMatchesPlatform(name, targetOS, targetArch string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if idx := strings.IndexAny(lower, "?#"); idx >= 0 {
		lower = lower[:idx]
	}
	for _, ignoreExt := range []string{
		".sha256", ".sha256sum", ".sha512", ".sig", ".asc", ".txt", ".json", ".sbom",
		".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.bz2", ".tbz2", ".tar.zst", ".tar",
		".zip", ".7z", ".rar", ".gz", ".xz", ".bz2", ".zst",
		".deb", ".rpm", ".apk", ".dmg", ".pkg", ".msi", ".appimage",
	} {
		if strings.HasSuffix(lower, ignoreExt) {
			return false
		}
	}
	tokens := strings.FieldsFunc(lower, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == '/'
	})
	return slices.Contains(tokens, strings.ToLower(targetOS)) && slices.Contains(tokens, strings.ToLower(targetArch))
}

// resolveRelativeAssetURL löst relative Asset-Pfade gegen manifestURL auf, erlaubt
// ausschließlich HTTP(S)-URLs und verbietet HTTPS->HTTP-Downgrades bei HTTPS-Manifesten.
// Sicherheitshinweis: Asset-URL und SHA-256-Prüfsumme stammen spezifikationsgemäß aus demselben
// Release-Manifest; die Integrität setzt daher einen vertrauenswürdigen HTTPS-Release-Kanal voraus.
func resolveRelativeAssetURL(manifestURL, rawAssetURL, assetName string) (string, error) {
	candidate := strings.TrimSpace(rawAssetURL)
	if candidate == "" {
		candidate = strings.TrimSpace(assetName)
	}
	if candidate == "" {
		return "", errors.New("Asset-URL im Release-Manifest fehlt")
	}
	parsedBase, err := url.Parse(manifestURL)
	if err != nil {
		return "", err
	}
	parsedAsset, err := url.Parse(candidate)
	if err != nil {
		return "", fmt.Errorf("ungültige Asset-URL %q: %w", candidate, err)
	}
	resolved := parsedAsset
	if !parsedAsset.IsAbs() {
		resolved = parsedBase.ResolveReference(parsedAsset)
	}
	scheme := strings.ToLower(resolved.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("nicht unterstütztes Asset-URL-Schema %q", resolved.Scheme)
	}
	if strings.EqualFold(parsedBase.Scheme, "https") && scheme != "https" {
		return "", fmt.Errorf("unsichere Asset-URL %q bei HTTPS-Manifest abgelehnt (HTTPS erforderlich)", resolved.String())
	}
	return resolved.String(), nil
}

func pickAsset(raw rawReleaseManifest, targetOS, targetArch string) (string, rawReleaseAsset, bool, error) {
	rawAssets := raw.Assets
	trimmedAssets := strings.TrimSpace(string(rawAssets))
	if trimmedAssets == "" || trimmedAssets == "null" {
		rawAssets = raw.Platforms
		trimmedAssets = strings.TrimSpace(string(rawAssets))
	}
	if trimmedAssets == "" || trimmedAssets == "null" {
		return "", rawReleaseAsset{}, false, nil
	}

	platformKeys := []string{
		targetOS + "/" + targetArch,
		targetOS + "-" + targetArch,
		targetOS + "_" + targetArch,
	}

	if strings.HasPrefix(trimmedAssets, "{") {
		var byKey map[string]rawReleaseAsset
		if err := json.Unmarshal(rawAssets, &byKey); err != nil {
			return "", rawReleaseAsset{}, false, fmt.Errorf("ungültiges assets-Objekt im Release-Manifest: %w", err)
		}
		for _, k := range platformKeys {
			if a, ok := byKey[k]; ok {
				return k, a, true, nil
			}
		}
		keys := make([]string, 0, len(byKey))
		for k := range byKey {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			a := byKey[k]
			if assetNameMatchesPlatform(k, targetOS, targetArch) || assetNameMatchesPlatform(a.Name, targetOS, targetArch) {
				return k, a, true, nil
			}
		}
		return "", rawReleaseAsset{}, false, nil
	}

	if strings.HasPrefix(trimmedAssets, "[") {
		var list []rawReleaseAsset
		if err := json.Unmarshal(rawAssets, &list); err != nil {
			return "", rawReleaseAsset{}, false, fmt.Errorf("ungültige assets-Liste im Release-Manifest: %w", err)
		}
		for _, a := range list {
			aOS := cmp.Or(strings.TrimSpace(a.OS), strings.TrimSpace(a.GOOS))
			aArch := cmp.Or(strings.TrimSpace(a.Arch), strings.TrimSpace(a.GOARCH))
			if strings.EqualFold(aOS, targetOS) && strings.EqualFold(aArch, targetArch) {
				return targetOS + "/" + targetArch, a, true, nil
			}
			for _, k := range platformKeys {
				if strings.EqualFold(strings.TrimSpace(a.Platform), k) {
					return k, a, true, nil
				}
			}
		}
		for _, a := range list {
			if assetNameMatchesPlatform(a.Name, targetOS, targetArch) ||
				assetNameMatchesPlatform(a.URL, targetOS, targetArch) ||
				assetNameMatchesPlatform(a.BrowserDownloadURL, targetOS, targetArch) {
				return a.Name, a, true, nil
			}
		}
		return "", rawReleaseAsset{}, false, nil
	}

	return "", rawReleaseAsset{}, false, errors.New("unerwartetes assets-Format im Release-Manifest")
}

// Latest lädt das aktuelle Release-Manifest (releases/latest/download/release.json bzw.
// GitHub Releases API) und liefert Release-Informationen samt verifizierter Plattform-URL
// und 64-stelligem Hex-SHA-256-Checksum für GOOS/GOARCH.
func (e *Extension) Latest(ctx context.Context) (Release, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	targetURL := e.manifestURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return Release{}, fmt.Errorf("Release-Anfrage erstellen fehlgeschlagen: %w", err)
	}
	req.Header.Set("User-Agent", "s0lite")
	req.Header.Set("Accept", "application/json")

	baseClient := e.httpClient()
	assetClient := *baseClient
	origCheckRedirect := baseClient.CheckRedirect
	assetClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if r != nil && r.URL != nil {
			scheme := strings.ToLower(r.URL.Scheme)
			if scheme != "https" {
				if scheme != "http" || (!e.AllowInsecureHTTP && !isLoopbackAssetHost(r.URL.Hostname())) {
					return fmt.Errorf("Update abgebrochen: unsichere Redirect-Ziel-URL %q (HTTPS erforderlich)", r.URL.String())
				}
			}
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(r, via)
		}
		if len(via) >= 10 {
			return errors.New("zu viele HTTP-Weiterleitungen")
		}
		return nil
	}
	resp, err := assetClient.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("Release-Manifest (%s) abrufen fehlgeschlagen (Netzwerk prüfen oder `/update check` erneut ausführen): %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("Release-Manifest (%s) nicht abrufbar (HTTP %d; Netzwerk/Release-URL prüfen oder `/update check` erneut ausführen)", targetURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return Release{}, fmt.Errorf("Release-Manifest lesen fehlgeschlagen: %w", err)
	}
	if len(body) > maxManifestBytes {
		return Release{}, errors.New("Release-Manifest überschreitet Größenlimit")
	}

	var raw rawReleaseManifest
	if err := json.Unmarshal(body, &raw); err != nil {
		return Release{}, fmt.Errorf("ungültiges Release-Manifest: %w", err)
	}

	version := stripVersionPrefix(cmp.Or(strings.TrimSpace(raw.Version), strings.TrimSpace(raw.TagName)))
	if _, err := ParseSemVer(version); err != nil {
		return Release{}, fmt.Errorf("ungültige Release-Version: %w", err)
	}

	targetOS := e.goos()
	targetArch := e.goarch()
	matchedKey, asset, found, err := pickAsset(raw, targetOS, targetArch)
	if err != nil {
		return Release{}, err
	}
	if !found {
		return Release{}, fmt.Errorf("kein Release-Asset für Plattform %s/%s gefunden", targetOS, targetArch)
	}

	assetName := strings.TrimSpace(asset.Name)
	rawURL := cmp.Or(strings.TrimSpace(asset.URL), strings.TrimSpace(asset.BrowserDownloadURL))
	assetURL, err := resolveRelativeAssetURL(targetURL, rawURL, assetName)
	if err != nil {
		return Release{}, err
	}
	if assetName == "" {
		assetName = matchedKey
	}

	rawSum := cmp.Or(strings.TrimSpace(asset.SHA256), strings.TrimSpace(asset.Checksum), strings.TrimSpace(asset.Digest))
	if rawSum == "" && len(raw.Checksums) > 0 {
		rawSum = cmp.Or(
			strings.TrimSpace(raw.Checksums[matchedKey]),
			strings.TrimSpace(raw.Checksums[asset.Name]),
			strings.TrimSpace(raw.Checksums[targetOS+"/"+targetArch]),
		)
	}
	sumHex, _, err := parseSHA256Hex(rawSum)
	if err != nil {
		return Release{}, fmt.Errorf("Asset %s/%s: %w", targetOS, targetArch, err)
	}

	return Release{
		Version:   version,
		Published: cmp.Or(strings.TrimSpace(raw.Published), strings.TrimSpace(raw.PublishedAt)),
		Notice:    cmp.Or(strings.TrimSpace(raw.Notice), strings.TrimSpace(raw.Body)),
		AssetName: assetName,
		AssetURL:  assetURL,
		SHA256:    sumHex,
	}, nil
}

// Stop beendet eine laufende Hintergrund-Updateprüfung und wartet auf deren Abschluss.
func (e *Extension) Stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stopped = true
	cancel := e.bgCancel
	e.bgCancel = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.bgWG.Wait()
}

func (e *Extension) dismissNote() {
	if e == nil {
		return
	}
	e.mu.Lock()
	changed := e.hasAvailable && !e.dismissed
	e.dismissed = true
	e.mu.Unlock()
	if changed {
		e.refresh()
	}
}

func (e *Extension) onKernelStart(call *core.Call) error {
	if !e.isPluginActive() {
		return nil
	}
	if e.Mode() != ModeOn {
		return nil
	}
	var ctx context.Context
	if call != nil {
		ctx = call.Context
	}
	if !e.asking(ctx) {
		return nil
	}

	e.mu.Lock()
	if e.startedOnce || e.stopped {
		e.mu.Unlock()
		return nil
	}
	e.startedOnce = true
	checkCtx, cancel := context.WithTimeout(context.Background(), bgCheckTimeout)
	e.bgCancel = cancel
	e.bgWG.Add(1)
	e.mu.Unlock()

	go func() {
		defer e.bgWG.Done()
		defer cancel()
		rel, err := e.Latest(checkCtx)
		if err != nil || checkCtx.Err() != nil {
			return
		}
		if !e.IsNewer(rel.Version) {
			return
		}
		e.mu.Lock()
		e.available = rel
		e.hasAvailable = true
		e.mu.Unlock()
		e.refresh()
	}()
	return nil
}

func (e *Extension) onInputNotes(call *core.Call) error {
	if call == nil || !e.isPluginActive() {
		return nil
	}
	e.mu.Lock()
	has := e.hasAvailable && !e.dismissed
	rel := e.available
	e.mu.Unlock()

	if !has || e.Mode() != ModeOn || !e.IsNewer(rel.Version) {
		return nil
	}

	thisVer := sanitizeSingleLineVersion(e.currentVersion())
	newVer := sanitizeSingleLineVersion(rel.Version)
	line := fmt.Sprintf("▲ Update available: v%s -> v%s, run /update (F8 dismiss)", thisVer, newVer)
	painted := e.ui().Paint(line, "warning", false)

	if len(call.Args) > 0 {
		if dst, ok := call.Args[0].(*[]string); ok && dst != nil {
			*dst = append(*dst, painted)
			return nil
		}
	}
	if res, ok := call.Result.([]string); ok {
		call.SetResult(append(res, painted))
	} else if !call.HasResult() {
		call.SetResult([]string{painted})
	}
	return nil
}

func (e *Extension) handleF8(_ context.Context, _ *extensions.Box, _ extensions.KeyEvent) bool {
	if !e.isPluginActive() {
		return false
	}
	e.dismissNote()
	return false
}

func (e *Extension) onInputKey(call *core.Call) error {
	if call == nil || !e.isPluginActive() || len(call.Args) < 2 {
		return nil
	}
	key, _ := call.Args[1].(extensions.KeyEvent)
	if strings.EqualFold(strings.TrimSpace(key.Name), "f8") {
		e.dismissNote()
	}
	return nil
}

func (e *Extension) installRelease(ctx context.Context, rel Release) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, expectedDigest, err := parseSHA256Hex(rel.SHA256)
	if err != nil {
		return fmt.Errorf("Update abgebrochen: %w", err)
	}
	if strings.TrimSpace(rel.AssetURL) == "" {
		return errors.New("Update abgebrochen: Asset-URL fehlt")
	}

	parsedAssetURL, err := url.Parse(strings.TrimSpace(rel.AssetURL))
	if err != nil {
		return fmt.Errorf("Update abgebrochen: ungültige Asset-URL %q", rel.AssetURL)
	}
	assetScheme := strings.ToLower(parsedAssetURL.Scheme)
	if assetScheme != "https" {
		if assetScheme != "http" || (!e.AllowInsecureHTTP && !isLoopbackAssetHost(parsedAssetURL.Hostname())) {
			return fmt.Errorf("Update abgebrochen: unsichere oder ungültige Asset-URL %q (HTTPS erforderlich)", rel.AssetURL)
		}
	}

	exePath, err := e.executablePath()
	if err != nil || strings.TrimSpace(exePath) == "" {
		return fmt.Errorf("Ziel-Binary ermitteln fehlgeschlagen: %w", err)
	}
	targetPath := resolveExistingAncestors(exePath)
	if info, statErr := os.Stat(targetPath); statErr == nil && info.IsDir() {
		return fmt.Errorf("Zielpfad %q ist ein Verzeichnis", targetPath)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.AssetURL, nil)
	if err != nil {
		return fmt.Errorf("Asset-Anfrage fehlgeschlagen: %w", err)
	}
	req.Header.Set("User-Agent", "s0lite")

	baseClient := e.httpClient()
	assetClient := *baseClient
	origCheckRedirect := baseClient.CheckRedirect
	assetClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if r != nil && r.URL != nil {
			scheme := strings.ToLower(r.URL.Scheme)
			if scheme != "https" {
				if scheme != "http" || (!e.AllowInsecureHTTP && !isLoopbackAssetHost(r.URL.Hostname())) {
					return fmt.Errorf("Update abgebrochen: unsichere Redirect-Ziel-URL %q (HTTPS erforderlich)", r.URL.String())
				}
			}
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(r, via)
		}
		if len(via) >= 10 {
			return errors.New("zu viele HTTP-Weiterleitungen")
		}
		return nil
	}
	resp, err := assetClient.Do(req)
	if err != nil {
		return fmt.Errorf("Binary-Download fehlgeschlagen: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Binary-Download fehlgeschlagen (HTTP %d)", resp.StatusCode)
	}

	targetDir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(targetDir, ".s0lite-update-*")
	if err != nil {
		return fmt.Errorf("temporäre Datei neben Ziel-Binary anlegen fehlgeschlagen: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, maxBinaryBytes+1))
	if copyErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("Binary-Download unterbrochen: %w", copyErr)
	}
	if n > maxBinaryBytes {
		_ = tmp.Close()
		return fmt.Errorf("Update-Binary überschreitet Größenlimit (%d MiB)", maxBinaryBytes>>20)
	}
	if n == 0 {
		_ = tmp.Close()
		return errors.New("Update-Binary ist leer")
	}

	actualDigest := hasher.Sum(nil)
	if subtle.ConstantTimeCompare(actualDigest, expectedDigest) != 1 {
		_ = tmp.Close()
		return errors.New("SHA-256-Checksumme des Update-Binaries stimmt nicht überein (Austausch abgebrochen)")
	}

	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("atomarer Binary-Tausch fehlgeschlagen: %w", err)
	}
	cleanup = false

	e.mu.Lock()
	e.hasAvailable = false
	e.dismissed = true
	e.mu.Unlock()
	e.refresh()

	cleanNew := sanitizeSingleLineVersion(rel.Version)
	e.ui().Write(fmt.Sprintf("Aktualisiert auf s0lite v%s\n", cleanNew), core.WriteOptions{Color: "success"})

	var reloadErr error
	if e.ReloadFunc != nil {
		reloadErr = e.ReloadFunc(ctx)
	} else {
		reloadErr = extensions.ReloadProcess(
			ctx,
			e.config(),
			e.hooks(),
			e.Store,
			e.Agent,
			e.ExecutableFunc,
			e.ExecFunc,
			e.turnActive(),
		)
	}
	if reloadErr != nil {
		e.ui().Write("Binary wurde ersetzt; automatischer Neustart fehlgeschlagen — bitte s0lite manuell neu starten.\n", core.WriteOptions{Color: "warning"})
		return fmt.Errorf("Binary ersetzt (v%s), aber Neustart fehlgeschlagen (bitte s0lite manuell neu starten): %w", cleanNew, reloadErr)
	}
	return nil
}

func (e *Extension) setMode(mode string) (int, error) {
	cfg := e.config()
	if cfg == nil {
		return 1, errors.New("keine Konfiguration verfügbar")
	}
	if err := cfg.Save(map[string]any{"update": mode}, true); err != nil {
		return 1, err
	}
	if mode == ModeOff {
		e.refresh()
	}
	ui := e.ui()
	ui.Write(fmt.Sprintf("Update-Prüfung: %s\n", mode), core.WriteOptions{})
	if e.Kind() == "" {
		ui.Write("Hinweis: Im lokalen Dev-Checkout bleibt die automatische Prüfung deaktiviert (off).\n", core.WriteOptions{Color: "muted"})
	}
	return 0, nil
}

func (e *Extension) runUpdateCommand(ctx context.Context, args string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fields := extensions.CommandFieldArgs(ctx, args)
	checkOnly := false
	yes := false

	switch len(fields) {
	case 0:
	case 1:
		arg := strings.ToLower(strings.TrimSpace(fields[0]))
		switch arg {
		case ModeOn:
			return e.setMode(ModeOn)
		case ModeOff:
			return e.setMode(ModeOff)
		case "check":
			checkOnly = true
		case "-y", "--yes":
			yes = true
		default:
			return 1, fmt.Errorf("Verwendung: /update [check|-y|on|off]")
		}
	default:
		return 1, fmt.Errorf("Verwendung: /update [check|-y|on|off]")
	}

	ui := e.ui()
	if cfg := e.config(); cfg != nil {
		if rawVal, ok := cfg.Get("update"); ok && rawVal != nil {
			if _, valid := parseUpdateModeValue(rawVal); !valid {
				rawText := sanitizeSingleLineText(fmt.Sprint(rawVal), 64)
				ui.Write(fmt.Sprintf("Hinweis: Ungültiger Konfigurationswert für \"update\" (%q) — automatische Prüfung deaktiviert (off).\n", rawText), core.WriteOptions{Color: "warning"})
			}
		}
	}
	rel, err := e.Latest(ctx)
	if err != nil {
		return 1, err
	}

	cleanThis := sanitizeSingleLineVersion(e.currentVersion())
	cleanNew := sanitizeSingleLineVersion(rel.Version)

	if !e.IsNewer(rel.Version) {
		ui.Write(fmt.Sprintf("s0lite v%s ist aktuell (neueste Version: v%s)\n", cleanThis, cleanNew), core.WriteOptions{})
		return 0, nil
	}

	ui.Write(fmt.Sprintf("Update verfügbar: v%s -> v%s\n", cleanThis, cleanNew), core.WriteOptions{Color: "highlight"})
	if published := sanitizeSingleLineText(rel.Published, 64); published != "" {
		ui.Write(fmt.Sprintf("Veröffentlicht: %s\n", published), core.WriteOptions{Color: "muted"})
	}
	if notice := sanitizeSingleLineText(rel.Notice, maxDisplayNoticeRunes); notice != "" {
		ui.Write(fmt.Sprintf("Hinweis: %s\n", notice), core.WriteOptions{})
	}

	if e.Kind() == "" {
		ui.Write("Dev-Checkout erkannt: kein Binary-Austausch (bitte lokal neu bauen).\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}
	if checkOnly {
		ui.Write("Prüfmodus (/update check): nutze /update -y zur Installation.\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}

	if !yes {
		if !e.asking(ctx) {
			ui.Write("Nicht-interaktiver Modus: nutze /update -y zur Installation.\n", core.WriteOptions{Color: "muted"})
			return 0, nil
		}
		box := extensions.NewBox()
		box.Label = "Update now?"
		box.Note = fmt.Sprintf("v%s -> v%s", cleanThis, cleanNew)
		if dialogNotice := sanitizeSingleLineText(rel.Notice, maxDialogNoticeRunes); dialogNotice != "" {
			box.Note += " — " + dialogNotice
		}
		box.Choices = []extensions.Choice{
			{Value: "Update", Label: "Update", Description: fmt.Sprintf("v%s installieren und neu starten", cleanNew)},
			{Value: "Not now", Label: "Not now", Description: "Aktuelle Version behalten", Current: true},
		}
		chosen, cancelled, dlgErr := extensions.RunDialog(ctx, e.hooks(), ui, box)
		if dlgErr != nil {
			return 1, dlgErr
		}
		if cancelled || !strings.EqualFold(strings.TrimSpace(chosen), "Update") {
			return 0, nil
		}
	}

	if err := e.installRelease(ctx, rel); err != nil {
		return 1, err
	}
	return 0, nil
}

func (e *Extension) updateCommand() core.Command {
	return core.Command{
		Name:        "update",
		Description: "Prüft auf neue Releases und aktualisiert s0lite ([check|-y|on|off])",
		Options: map[string]string{
			"check": "Prüft auf verfügbare Updates ohne Austausch",
			"-y":    "Installiert ein verfügbares Update ohne Rückfrage",
			"on":    "Aktiviert die automatische Update-Prüfung (config.json)",
			"off":   "Deaktiviert die automatische Update-Prüfung (config.json)",
		},
		Run: e.runUpdateCommand,
	}
}

func (e *Extension) registerInputKeys() {
	if e != nil && e.Input != nil {
		e.Input.On("f8", e.handleF8)
	}
}

// RegisterHooks registriert die Lifecycle-, Notes- und Key-Hooks von s0lite/update.
func (e *Extension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	e.registerInputKeys()
	hooks.After("kernel.start", 0, e.onKernelStart)
	hooks.After("input.notes", 0, e.onInputNotes)
	hooks.Before("input.key", 0, e.onInputKey)
}

// RegisterCommands registriert /update in cmds.
func (e *Extension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(e.updateCommand())
}

// Register registriert Hooks und Commands der Update-Extension.
func (e *Extension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	e.RegisterHooks(hooks)
	e.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte Plugin s0lite/update für die PluginRegistry.
func (e *Extension) Plugin() core.Plugin {
	return core.Plugin{
		Name: PluginName,
		Meta: core.PluginMeta{
			Title:       "Update",
			Description: "Self-Update mit SHA-256-Prüfung, atomarem Binary-Tausch und Start-Hinweis (/update)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			e.registeredAsPlugin.Store(true)
			e.registerInputKeys()
			reg.After("kernel.start", 0, e.onKernelStart)
			reg.After("input.notes", 0, e.onInputNotes)
			reg.Before("input.key", 0, e.onInputKey)
			reg.RegisterCommand(e.updateCommand())
		},
	}
}

func isLoopbackAssetHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "127.0.0.1" || h == "::1" || h == "localhost"
}
