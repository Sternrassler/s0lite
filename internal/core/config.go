package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	StartedEnv map[string]string
	managedEnv = make(map[string]managedEnvEntry)
)

func init() {
	CaptureStartedEnv()
}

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
	maps.Copy(out, src)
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
		cleanLocal = AbsClean(localDir)
	}
	c := &Config{
		Cwd:        AbsClean(cwd),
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
	isTrusted := NewLazyTrustChecker()
	roots := Roots(c.Cwd, false)
	for _, root := range slices.Backward(roots) {
		safeRoot, ok := resolveRootForRead(root, home, isTrusted)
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
	dir := AbsClean(c.Cwd)
	home := Home()
	isTrusted := NewLazyTrustChecker()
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
