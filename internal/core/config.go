package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/assets"
)

type managedEnvEntry struct {
	currentVal string
	hadOrig    bool
	origVal    string
}

var (
	startedEnvMu sync.Mutex
	// StartedEnv hält den Snapshot der Prozess-Umgebungsvariablen vor dem Boot-Laden von .env.
	StartedEnv = captureEnvMap()
	managedEnv = make(map[string]managedEnvEntry)
)

var (
	defaultConfigMu sync.RWMutex
	defaultConfig   *Config
)

// Config verwaltet die hierarchische Konfiguration, .env-Werte und Prompt-Auflösung.
type Config struct {
	mu         sync.RWMutex
	opMu       sync.Mutex
	Cwd        string
	LocalDir   string
	StartedEnv map[string]string
	PluginDirs []string
	data       map[string]any
	ephemeral  map[string]any
	appliedEnv map[string]struct{}
	plugins    *PluginRegistry
	hooks      *HookRegistry
}

func captureEnvMap() map[string]string {
	out := make(map[string]string)
	for _, entry := range os.Environ() {
		if eq := strings.IndexByte(entry, '='); eq > 0 {
			out[entry[:eq]] = entry[eq+1:]
		}
	}
	return out
}

// CaptureStartedEnv aktualisiert StartedEnv auf den aktuellen Prozess-Zustand.
func CaptureStartedEnv() map[string]string {
	startedEnvMu.Lock()
	defer startedEnvMu.Unlock()
	snap := captureEnvMap()
	managedEnv = make(map[string]managedEnvEntry)
	StartedEnv = cloneStringMap(snap)
	return snap
}

func snapshotStartedEnv() map[string]string {
	startedEnvMu.Lock()
	defer startedEnvMu.Unlock()

	current := captureEnvMap()
	snap := make(map[string]string, len(current))
	for k, v := range current {
		if entry, isManaged := managedEnv[k]; isManaged {
			if entry.currentVal == v {
				if entry.hadOrig {
					snap[k] = entry.origVal
				}
				continue
			}
			delete(managedEnv, k)
		}
		snap[k] = v
	}
	for k := range managedEnv {
		if _, exists := current[k]; !exists {
			delete(managedEnv, k)
		}
	}
	StartedEnv = cloneStringMap(snap)
	return snap
}

func cloneStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// SanitizedChildEnv entfernt alle über Config (.env / SetEnv) in den Prozess injizierten
// Umgebungsvariablen aus base, damit Provider-Secrets und OAuth-Tokens nicht an
// Kind-Shells (z. B. PTY) vererbt werden (NFR-B4 / QS-1).
// War eine Variable vor dem Boot (StartedEnv) bereits gesetzt und wurde nur per SetEnv
// überschrieben, wird der ursprüngliche Wert wiederhergestellt.
func SanitizedChildEnv(base []string) []string {
	startedEnvMu.Lock()
	defer startedEnvMu.Unlock()
	if base == nil {
		base = os.Environ()
	}

	if len(managedEnv) == 0 {
		return append([]string(nil), base...)
	}
	out := make([]string, 0, len(base))
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			out = append(out, entry)
			continue
		}
		key := entry[:eq]
		val := entry[eq+1:]
		if managed, ok := managedEnv[key]; ok && managed.currentVal == val {
			if managed.hadOrig {
				out = append(out, key+"="+managed.origVal)
			}
			continue
		}
		out = append(out, entry)
	}
	return out
}

// NewConfig lädt die hierarchische Konfiguration für cwd und optional localDir.
func NewConfig(cwd, localDir string) (*Config, error) {
	return NewConfigWithHooks(cwd, localDir, nil)
}

// NewConfigWithHooks lädt die hierarchische Konfiguration für cwd und optional
// localDir und bindet vor dem ersten Laden die angegebene Hook-Registry.
func NewConfigWithHooks(cwd, localDir string, hooks *HookRegistry) (*Config, error) {
	snap := snapshotStartedEnv()
	cleanLocal := ""
	if strings.TrimSpace(localDir) != "" {
		cleanLocal = absClean(localDir)
	}
	c := &Config{
		Cwd:        absClean(cwd),
		LocalDir:   cleanLocal,
		StartedEnv: snap,
		data:       make(map[string]any),
		appliedEnv: make(map[string]struct{}),
		plugins:    Plugins,
		hooks:      hooks,
	}
	if err := c.Reload(); err != nil {
		return nil, err
	}
	return c, nil
}

// SetDefaultConfig setzt die globale Standardkonfiguration für Paket-Hilfsfunktionen.
func SetDefaultConfig(c *Config) {
	defaultConfigMu.Lock()
	defer defaultConfigMu.Unlock()
	defaultConfig = c
}

// DefaultConfig liefert die aktive globale Konfiguration oder lädt eine für das aktuelle Verzeichnis.
func DefaultConfig() (*Config, error) {
	defaultConfigMu.RLock()
	c := defaultConfig
	defaultConfigMu.RUnlock()
	if c != nil {
		return c, nil
	}
	loaded, err := NewConfig("", "")
	if err != nil {
		return nil, err
	}
	defaultConfigMu.Lock()
	if defaultConfig == nil {
		defaultConfig = loaded
	}
	c = defaultConfig
	defaultConfigMu.Unlock()
	return c, nil
}

// SetPluginRegistry verknüpft eine Plugin-Registry für die Prompt-Suche.
func (c *Config) SetPluginRegistry(reg *PluginRegistry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plugins = reg
}

// SetHookRegistry verknüpft eine Hook-Registry für core.config.load.
func (c *Config) SetHookRegistry(reg *HookRegistry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hooks = reg
}

func (c *Config) bindHookRegistryIfUnset(reg *HookRegistry) {
	if c == nil || reg == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hooks == nil {
		c.hooks = reg
	}
}

func (c *Config) hookRegistry() *HookRegistry {
	c.mu.RLock()
	h := c.hooks
	c.mu.RUnlock()
	if h != nil {
		return h
	}
	return Hooks
}

func (c *Config) loadConfigData() (map[string]any, error) {
	res, err := c.hookRegistry().Invoke("core.config.load", func(_ *Call) (any, error) {
		return c.loadMergedData()
	}, c)
	if err != nil {
		return nil, err
	}
	merged, ok := res.(map[string]any)
	if !ok || merged == nil {
		return map[string]any{}, nil
	}
	return merged, nil
}

func (c *Config) pluginFolders() []string {
	c.mu.RLock()
	reg := c.plugins
	dirs := append([]string(nil), c.PluginDirs...)
	c.mu.RUnlock()

	if reg != nil {
		if folders := reg.Folders(""); len(folders) > 0 {
			return folders
		}
	}
	return dirs
}

func (c *Config) loadMergedData() (map[string]any, error) {
	merged := make(map[string]any)

	baseRaw, err := assets.FS.ReadFile("config.json")
	if err != nil {
		return nil, fmt.Errorf("eingebettete config.json nicht lesbar: %w", err)
	}
	baseMap := make(map[string]any)
	if err := json.Unmarshal(baseRaw, &baseMap); err != nil {
		return nil, fmt.Errorf("eingebettete config.json ungültig: %w", err)
	}
	merged = deepMerge(merged, baseMap)

	for _, pluginDir := range c.pluginFolders() {
		layer, err := readConfigFile(filepath.Join(pluginDir, "config.json"))
		if err != nil || layer == nil {
			continue
		}
		delete(layer, "plugins")
		merged = deepMerge(merged, layer)
	}

	home := Home()
	isTrusted := newLazyTrustChecker()
	roots := Roots(c.Cwd, false)
	for i := len(roots) - 1; i >= 0; i-- {
		safeRoot, ok := resolveRootForRead(roots[i], home, isTrusted)
		if !ok {
			continue
		}
		layer, err := readConfigFile(filepath.Join(safeRoot, "config.json"))
		if err != nil {
			return nil, err
		}
		if layer != nil {
			merged = deepMerge(merged, layer)
		}
	}

	if c.LocalDir != "" {
		layer, err := readConfigFile(filepath.Join(c.LocalDir, "config.json"))
		if err != nil {
			return nil, err
		}
		if layer != nil {
			merged = deepMerge(merged, layer)
		}
	}

	return merged, nil
}

// Reload lädt config.json erneut: Embedded-Defaults -> Roots (fernster nach nächster) -> LocalDir.
func (c *Config) Reload() error {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	merged, err := c.loadConfigData()
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.data = merged
	c.ephemeral = nil
	c.mu.Unlock()
	return nil
}

func readConfigFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("ungültige Konfiguration %s: %w", path, err)
	}
	if out == nil {
		return nil, fmt.Errorf("ungültige Konfiguration %s: Top-Level-JSON-Objekt erwartet", path)
	}
	return out, nil
}

// DeepMerge führt src rekursiv in eine Kopie bzw. Erweiterung von dst zusammen.
func DeepMerge(dst, src map[string]any) map[string]any {
	return deepMerge(dst, src)
}

func deepMerge(dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = make(map[string]any)
	}
	for k, v := range src {
		if srcMap, ok := v.(map[string]any); ok {
			if dstMap, exists := dst[k].(map[string]any); exists {
				dst[k] = deepMerge(dstMap, srcMap)
				continue
			}
			dst[k] = deepMerge(nil, srcMap)
			continue
		}
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = cloneValue(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = cloneValue(item)
		}
		return out
	default:
		return val
	}
}

// Data gibt eine tiefe Kopie der aktuell geladenen Konfiguration zurück.
func (c *Config) Data() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	res, _ := cloneValue(c.data).(map[string]any)
	return res
}

// Get liest einen beliebig tief geschachtelten Konfigurationswert anhand eines Pfades.
func (c *Config) Get(path ...string) (any, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var cur any = c.data
	for _, seg := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cloneValue(cur), true
}

// Providers gibt alle konfigurierten Provider-Presets als Kopie zurück.
func (c *Config) Providers() map[string]any {
	v, ok := c.Get("providers")
	if !ok {
		return map[string]any{}
	}
	m, ok := v.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return m
}

// Provider liefert das Konfigurations-Preset eines einzelnen Providers.
func (c *Config) Provider(name string) (map[string]any, bool) {
	v, ok := c.Get("providers", name)
	if !ok {
		return nil, false
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	return m, true
}

// Closest ermittelt den Ziel-Root für Schreibvorgänge:
// LocalDir -> Personal(dir) des nächsten Ordners mit Root -> Personal("/").
// Projektlokale .s0lite/-Ordner werden niemals ungefragt beschrieben.
func (c *Config) Closest() string {
	if c.LocalDir != "" {
		return c.LocalDir
	}
	dir := absClean(c.Cwd)
	home := Home()
	isTrusted := newLazyTrustChecker()
	for {
		personal := Personal(dir)
		if isDir(personal) {
			return personal
		}
		dotS0lite := filepath.Join(dir, ".s0lite")
		if !samePath(dotS0lite, home) && isDir(dotS0lite) && isTrusted(dir) {
			return personal
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return Personal("/")
}

func pruneMapKeys(dst, overwritten map[string]any) {
	if len(dst) == 0 || len(overwritten) == 0 {
		return
	}
	for k, v := range overwritten {
		if subOver, ok := v.(map[string]any); ok {
			if subDst, exists := dst[k].(map[string]any); exists {
				pruneMapKeys(subDst, subOver)
				if len(subDst) == 0 {
					delete(dst, k)
				}
				continue
			}
		}
		delete(dst, k)
	}
}

// Save übernimmt values per Deep-Merge in den Speicher und persistiert sie optional
// atomar in Closest()/config.json unter exklusivem flock. Bei persist == true
// wird der In-Memory-Stand erst nach erfolgreicher Persistierung aktualisiert.
func (c *Config) Save(values map[string]any, persist bool) error {
	if !persist {
		c.mu.Lock()
		c.ephemeral = deepMerge(c.ephemeral, values)
		c.data = deepMerge(c.data, values)
		c.mu.Unlock()
		return nil
	}

	c.opMu.Lock()
	defer c.opMu.Unlock()

	targetDir := c.Closest()
	targetFile := filepath.Join(targetDir, "config.json")
	return withDirLock(targetDir, func() error {
		existing, err := readConfigFile(targetFile)
		if err != nil {
			return err
		}
		updated := deepMerge(existing, values)
		encoded, err := json.MarshalIndent(updated, "", "  ")
		if err != nil {
			return err
		}
		encoded = append(encoded, '\n')
		if err := atomicWriteFile(targetFile, encoded, 0o600); err != nil {
			return err
		}
		c.mu.Lock()
		pruneMapKeys(c.ephemeral, values)
		c.data = deepMerge(c.data, values)
		c.mu.Unlock()
		return nil
	})
}

func deleteKeyPath(m map[string]any, key string) bool {
	if m == nil || key == "" {
		return false
	}
	if _, direct := m[key]; direct {
		delete(m, key)
		return true
	}
	if !strings.Contains(key, ".") {
		return false
	}
	parts := strings.Split(key, ".")
	return deleteNestedPath(m, parts)
}

func deleteNestedPath(m map[string]any, parts []string) bool {
	if len(parts) == 0 || m == nil {
		return false
	}
	if len(parts) == 1 {
		if _, ok := m[parts[0]]; ok {
			delete(m, parts[0])
			return true
		}
		return false
	}
	sub, ok := m[parts[0]].(map[string]any)
	if !ok {
		return false
	}
	if !deleteNestedPath(sub, parts[1:]) {
		return false
	}
	if len(sub) == 0 {
		delete(m, parts[0])
	}
	return true
}

// Forget entfernt Schlüssel aus Closest()/config.json (unter exklusivem flock und
// atomarem Schreiben) sowie aus dem nicht-persistenten In-Memory-Overlay und
// berechnet den zusammengeführten Speicherstand neu, sodass eingebettete Defaults
// und übergeordnete Roots konsistent mit einem Reload erhalten bleiben.
func (c *Config) Forget(keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	return c.forgetWith(c.Closest(), func(m map[string]any) bool {
		changed := false
		for _, k := range keys {
			if deleteKeyPath(m, k) {
				changed = true
			}
		}
		return changed
	})
}

// ForgetPath entfernt einen expliziten verschachtelten Pfad (ohne Punkt-Aufspaltung)
// aus Closest()/config.json sowie dem In-Memory-Overlay und lädt die Konfiguration neu.
func (c *Config) ForgetPath(path ...string) error {
	return c.ForgetPathIn(c.Closest(), path...)
}

// ForgetPathIn entfernt einen expliziten verschachtelten Pfad aus targetDir/config.json
// sowie dem In-Memory-Overlay und lädt die Konfiguration neu.
func (c *Config) ForgetPathIn(targetDir string, path ...string) error {
	if len(path) == 0 || strings.TrimSpace(targetDir) == "" {
		return nil
	}
	return c.forgetWith(targetDir, func(m map[string]any) bool {
		return deleteNestedPath(m, path)
	})
}

func (c *Config) forgetWith(targetDir string, mutate func(map[string]any) bool) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	targetFile := filepath.Join(targetDir, "config.json")
	if isFile(targetFile) {
		if err := withDirLock(targetDir, func() error {
			if !isFile(targetFile) {
				return nil
			}
			existing, err := readConfigFile(targetFile)
			if err != nil {
				return err
			}
			if existing == nil {
				return nil
			}
			if !mutate(existing) {
				return nil
			}
			encoded, err := json.MarshalIndent(existing, "", "  ")
			if err != nil {
				return err
			}
			encoded = append(encoded, '\n')
			return atomicWriteFile(targetFile, encoded, 0o600)
		}); err != nil {
			return err
		}
	}

	merged, err := c.loadConfigData()
	if err != nil {
		return err
	}

	c.mu.Lock()
	mutate(c.ephemeral)
	if len(c.ephemeral) > 0 {
		merged = deepMerge(merged, c.ephemeral)
	}
	c.data = merged
	c.mu.Unlock()
	return nil
}

// ParseEnv parst eine .env-Datei (NAME=value, optionales export, Quotes und #-Kommentare).
func ParseEnv(content string) map[string]string {
	out := make(map[string]string)
	lines := strings.Split(content, "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
			line = strings.TrimSpace(line[6:])
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:eq])
		if name == "" {
			continue
		}
		valPart := strings.TrimSpace(line[eq+1:])
		out[name] = parseEnvValue(valPart)
	}
	return out
}

func parseEnvValue(s string) string {
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s); i++ {
			ch := s[i]
			if quote == '"' && escaped {
				switch ch {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				default:
					b.WriteByte(ch)
				}
				escaped = false
				continue
			}
			if quote == '"' && ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				return b.String()
			}
			b.WriteByte(ch)
		}
		return b.String()
	}

	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func isPersonalRoot(root, home string) bool {
	personalBase := filepath.Join(absClean(home), "config")
	cleanRoot := absClean(root)
	if samePath(cleanRoot, personalBase) {
		return true
	}
	rel, err := filepath.Rel(personalBase, cleanRoot)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isBlockedEnvKey(name string, fromProject bool) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" {
		return true
	}
	switch upper {
	case "HOME", "USERPROFILE", "XDG_CONFIG_HOME", "S0LITE", "S0LITE_HOME", "S0LITE_SESSION",
		"BASH_ENV", "ENV", "IFS", "PROMPT_COMMAND", "NODE_OPTIONS", "PYTHONSTARTUP", "GIT_SSH_COMMAND":
		return true
	}
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
		return true
	}
	if fromProject {
		if strings.HasPrefix(upper, "S0LITE_") || strings.HasPrefix(upper, "GIT_CONFIG_") || strings.HasPrefix(upper, "NPM_CONFIG_") {
			return true
		}
		switch upper {
		case "PATH", "CDPATH", "SHELL", "ZDOTDIR", "PYTHONPATH", "PYTHONHOME", "PYTHONINCLUDE",
			"RUBYOPT", "RUBYLIB", "PERL5OPT", "PERL5LIB", "PERLLIB", "NODE_PATH",
			"GIT_EXEC_PATH", "GIT_ASKPASS", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE",
			"GIT_PROXY_COMMAND", "GIT_EXTERNAL_DIFF", "GIT_PAGER", "GIT_SSH",
			"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS",
			"LESSOPEN", "LESSCLOSE", "BROWSER",
			"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
			"SSL_CERT_FILE", "SSL_CERT_DIR", "PAGER", "EDITOR", "VISUAL":
			return true
		}
	}
	return false
}

// Env merged .env-Dateien über alle Roots (fernster bis nächster) und LocalDir.
// Kontroll-, Prozess-, Laufzeit- und Netzwerk-Steuervariablen (HOME, S0LITE*, LD_*, DYLD_*,
// BASH_ENV, ENV, IFS, PROMPT_COMMAND, NODE_OPTIONS, PYTHONSTARTUP, GIT_SSH_COMMAND sowie
// Projekt-PATH/Shell-, Proxy-, Zertifikats-, Askpass-, Git-, Java-, Less-, Browser-, NPM-
// und Laufzeitpfad-Variablen) werden aus Sicherheitsgründen ignoriert.
func (c *Config) Env() map[string]string {
	merged := make(map[string]string)
	home := Home()
	isTrusted := newLazyTrustChecker()
	roots := Roots(c.Cwd, false)
	for i := len(roots) - 1; i >= 0; i-- {
		safeRoot, ok := resolveRootForRead(roots[i], home, isTrusted)
		if !ok {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(safeRoot, ".env"))
		if err != nil {
			continue
		}
		fromProject := !isPersonalRoot(safeRoot, home)
		for k, v := range ParseEnv(string(raw)) {
			if isBlockedEnvKey(k, fromProject) {
				continue
			}
			merged[k] = v
		}
	}
	if c.LocalDir != "" {
		if raw, err := os.ReadFile(filepath.Join(c.LocalDir, ".env")); err == nil {
			for k, v := range ParseEnv(string(raw)) {
				if isBlockedEnvKey(k, false) {
					continue
				}
				merged[k] = v
			}
		}
	}
	return merged
}

// ApplyEnv ergänzt fehlende Umgebungsvariablen aus .env in os.Environ, ohne
// vor dem Boot gesetzte Variablen (StartedEnv) zu überschreiben.
func (c *Config) ApplyEnv() error {
	envMap := c.Env()

	c.mu.Lock()
	defer c.mu.Unlock()

	startedEnvMu.Lock()
	defer startedEnvMu.Unlock()

	for k := range c.appliedEnv {
		if _, inStarted := c.StartedEnv[k]; inStarted {
			continue
		}
		if _, exists := envMap[k]; !exists {
			if err := os.Unsetenv(k); err != nil {
				return err
			}
			delete(c.appliedEnv, k)
			delete(managedEnv, k)
		}
	}

	for k, v := range envMap {
		if isBlockedEnvKey(k, false) {
			continue
		}
		if _, inStarted := c.StartedEnv[k]; inStarted {
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			return err
		}
		c.appliedEnv[k] = struct{}{}
		entry, exists := managedEnv[k]
		if !exists {
			entry = managedEnvEntry{hadOrig: false}
		}
		entry.currentVal = v
		managedEnv[k] = entry
	}
	return nil
}

// SetEnv schreibt NAME=value mit Dateirechten 0600 in LocalDir/.env oder den globalen Root.
func (c *Config) SetEnv(name, value string) error {
	cleanName := strings.TrimSpace(name)
	if !isValidEnvName(cleanName) {
		return fmt.Errorf("ungültiger Variablenname: %q", name)
	}
	if isBlockedEnvKey(cleanName, false) {
		return fmt.Errorf("gesperrter Variablenname: %q (Steuervariable, aus Sicherheitsgründen nicht über .env setzbar; bitte direkt in der Shell-Umgebung setzen)", cleanName)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("ungültiger Variablenwert für %q: NUL-Byte nicht zulässig", cleanName)
	}

	targetDir := Personal("/")
	if c.LocalDir != "" {
		targetDir = c.LocalDir
	}
	targetFile := filepath.Join(targetDir, ".env")
	formatted := formatEnvLine(cleanName, value)

	err := withDirLock(targetDir, func() error {
		var lines []string
		if raw, err := os.ReadFile(targetFile); err == nil {
			content := strings.TrimSuffix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
			if content != "" {
				lines = strings.Split(content, "\n")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		updated := make([]string, 0, len(lines)+1)
		replaced := false
		for _, line := range lines {
			if envLineKey(line) == cleanName {
				if !replaced {
					updated = append(updated, formatted)
					replaced = true
				}
				continue
			}
			updated = append(updated, line)
		}
		if !replaced {
			updated = append(updated, formatted)
		}

		out := strings.Join(updated, "\n") + "\n"
		return atomicWriteFileFixedMode(targetFile, []byte(out), 0o600)
	})
	if err != nil {
		return err
	}

	c.mu.Lock()
	startedEnvMu.Lock()
	entry, alreadyManaged := managedEnv[cleanName]
	if !alreadyManaged {
		origVal, hadOrig := os.LookupEnv(cleanName)
		entry = managedEnvEntry{
			hadOrig: hadOrig,
			origVal: origVal,
		}
	}
	if err := os.Setenv(cleanName, value); err != nil {
		startedEnvMu.Unlock()
		c.mu.Unlock()
		return err
	}
	entry.currentVal = value
	managedEnv[cleanName] = entry
	c.appliedEnv[cleanName] = struct{}{}
	startedEnvMu.Unlock()
	c.mu.Unlock()
	return nil
}

func envLineKey(rawLine string) string {
	line := strings.TrimSpace(rawLine)
	if line == "" || strings.HasPrefix(line, "#") {
		return ""
	}
	if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
		line = strings.TrimSpace(line[6:])
	}
	eq := strings.IndexByte(line, '=')
	if eq <= 0 {
		return ""
	}
	return strings.TrimSpace(line[:eq])
}

func formatEnvLine(name, value string) string {
	needsQuote := value == "" || strings.ContainsAny(value, " \t#\"'\\$\n\r")
	if !needsQuote {
		return name + "=" + value
	}
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "\n", `\n`)
	escaped = strings.ReplaceAll(escaped, "\r", `\r`)
	escaped = strings.ReplaceAll(escaped, "\t", `\t`)
	return fmt.Sprintf(`%s="%s"`, name, escaped)
}

// Resolve löst "$NAME" über os.Getenv("NAME") auf; andere Werte bleiben unverändert.
func Resolve(value string) string {
	if !strings.HasPrefix(value, "$") || len(value) <= 1 {
		return value
	}
	name := value[1:]
	if !isValidEnvName(name) {
		return value
	}
	return os.Getenv(name)
}

func isValidEnvName(name string) bool {
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isAlpha := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return len(name) > 0
}

func validatePromptName(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("Prompt-Name darf nicht leer sein")
	}
	if name != strings.TrimSpace(name) {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	if strings.ContainsAny(name, `/\:`+"\x00") || filepath.IsAbs(name) {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	if filepath.Base(name) != name {
		return "", fmt.Errorf("ungültiger Prompt-Name: %q", name)
	}
	return name, nil
}

func readPromptFromDir(promptsDir, fileName string) (string, bool) {
	baseDir := absClean(promptsDir)
	target := filepath.Join(baseDir, fileName)
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsAny(rel, `/\`) {
		return "", false
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", false
	}
	return string(raw), true
}

// Prompt sucht prompts/<name>.md über LocalDir -> Config-Roots -> Plugin-Ordner -> embed.FS.
func (c *Config) Prompt(name string) (string, error) {
	safeName, err := validatePromptName(name)
	if err != nil {
		return "", err
	}
	fileName := safeName + ".md"

	if c.LocalDir != "" {
		if content, ok := readPromptFromDir(filepath.Join(c.LocalDir, "prompts"), fileName); ok {
			return content, nil
		}
	}

	home := Home()
	isTrusted := newLazyTrustChecker()
	for _, root := range Roots(c.Cwd, false) {
		safeRoot, ok := resolveRootForRead(root, home, isTrusted)
		if !ok {
			continue
		}
		if content, ok := readPromptFromDir(filepath.Join(safeRoot, "prompts"), fileName); ok {
			return content, nil
		}
	}

	c.mu.RLock()
	pluginDirs := append([]string(nil), c.PluginDirs...)
	reg := c.plugins
	c.mu.RUnlock()

	if reg != nil {
		for _, folder := range reg.Folders("prompts") {
			if content, ok := readPromptFromDir(folder, fileName); ok {
				return content, nil
			}
		}
	}
	for _, dir := range pluginDirs {
		if content, ok := readPromptFromDir(filepath.Join(dir, "prompts"), fileName); ok {
			return content, nil
		}
	}

	raw, err := assets.FS.ReadFile("prompts/" + fileName)
	if err != nil {
		return "", fmt.Errorf("Prompt %q nicht gefunden: %w", safeName, err)
	}
	return string(raw), nil
}

// Prompt lädt einen Prompt über die aktive Standardkonfiguration.
func Prompt(name string) (string, error) {
	cfg, err := DefaultConfig()
	if err != nil {
		return "", err
	}
	return cfg.Prompt(name)
}
