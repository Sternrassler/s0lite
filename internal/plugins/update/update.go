package update

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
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
