package core

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// PluginMeta enthält die Metadaten aus plugin.json.
type PluginMeta struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`
}

// Plugin repräsentiert ein gebündeltes oder auf der Festplatte gefundenes Plugin.
type Plugin struct {
	Name    string
	Path    string
	Bundled bool
	Meta    PluginMeta
	Init    func()
}

// PluginRegistry verwaltet gebündelte, gefundene und geladene Plugins.
type PluginRegistry struct {
	mu          sync.RWMutex
	bundled     map[string]Plugin
	loaded      []Plugin
	initialized map[string]struct{}
}

// NewPluginRegistry erstellt eine isolierte Plugin-Registry.
func NewPluginRegistry() *PluginRegistry {
	return &PluginRegistry{
		bundled:     make(map[string]Plugin),
		initialized: make(map[string]struct{}),
	}
}

// Plugins ist die globale Standard-Plugin-Registry.
var Plugins = NewPluginRegistry()

// RegisterBundled registriert ein im Binary gebündeltes Plugin.
func (r *PluginRegistry) RegisterBundled(p Plugin) {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return
	}
	p.Name = name
	p.Bundled = true
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bundled == nil {
		r.bundled = make(map[string]Plugin)
	}
	r.bundled[name] = p
	if r.initialized != nil {
		delete(r.initialized, name)
	}
}

// Found ermittelt alle verfügbaren Plugins (Bundled + Disk plugins/<author>/<repo>/plugin.json).
// Bei gleichen Namen gewinnt der nächstgelegene Root; das Ergebnis ist alphabetisch sortiert.
func (r *PluginRegistry) Found(cwd string) []Plugin {
	byName := make(map[string]Plugin)

	r.mu.RLock()
	for name, p := range r.bundled {
		byName[name] = p
	}
	r.mu.RUnlock()

	diskSeen := make(map[string]struct{})
	for _, root := range Roots(cwd, false) {
		pluginsDir := filepath.Join(root, "plugins")
		authors, err := os.ReadDir(pluginsDir)
		if err != nil {
			continue
		}
		for _, authorEntry := range authors {
			if !authorEntry.IsDir() || strings.HasPrefix(authorEntry.Name(), ".") {
				continue
			}
			authorPath := filepath.Join(pluginsDir, authorEntry.Name())
			repos, err := os.ReadDir(authorPath)
			if err != nil {
				continue
			}
			for _, repoEntry := range repos {
				if !repoEntry.IsDir() || strings.HasPrefix(repoEntry.Name(), ".") {
					continue
				}
				name := authorEntry.Name() + "/" + repoEntry.Name()
				if _, already := diskSeen[name]; already {
					continue
				}
				repoDir := filepath.Join(authorPath, repoEntry.Name())
				metaPath := filepath.Join(repoDir, "plugin.json")
				raw, err := os.ReadFile(metaPath)
				if err != nil {
					continue
				}
				var meta PluginMeta
				if len(strings.TrimSpace(string(raw))) > 0 {
					if err := json.Unmarshal(raw, &meta); err != nil {
						continue
					}
				}
				diskSeen[name] = struct{}{}
				byName[name] = Plugin{
					Name:    name,
					Path:    repoDir,
					Bundled: false,
					Meta:    meta,
				}
			}
		}
	}

	out := make([]Plugin, 0, len(byName))
	for _, p := range byName {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Plugin) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// Enabled prüft anhand von config.plugins.<name> bzw. !meta.Disabled, ob ein Plugin aktiv ist.
func (r *PluginRegistry) Enabled(p Plugin, cfg *Config) bool {
	if cfg != nil {
		if val, ok := cfg.Get("plugins", p.Name); ok {
			switch v := val.(type) {
			case bool:
				return v
			case map[string]any:
				if enabled, ok := v["enabled"].(bool); ok {
					return enabled
				}
				if disabled, ok := v["disabled"].(bool); ok {
					return !disabled
				}
			}
		}
	}
	return !p.Meta.Disabled
}

// Load aktiviert alle zulässigen Plugins für cwd und cfg und führt ihre Init-Funktion aus.
// Bereits initialisierte Plugins werden bei wiederholtem Aufruf nicht erneut initialisiert.
func (r *PluginRegistry) Load(cwd string, cfg *Config) []Plugin {
	found := r.Found(cwd)
	var loaded []Plugin
	var dirs []string

	for _, p := range found {
		if !r.Enabled(p, cfg) {
			continue
		}
		if p.Init != nil {
			shouldInit := false
			r.mu.Lock()
			if r.initialized == nil {
				r.initialized = make(map[string]struct{})
			}
			if _, already := r.initialized[p.Name]; !already {
				r.initialized[p.Name] = struct{}{}
				shouldInit = true
			}
			r.mu.Unlock()
			if shouldInit {
				p.Init()
			}
		}
		loaded = append(loaded, p)
		if p.Path != "" {
			dirs = append(dirs, p.Path)
		}
	}

	r.mu.Lock()
	r.loaded = loaded
	r.mu.Unlock()

	if cfg != nil {
		cfg.mu.Lock()
		cfg.PluginDirs = dirs
		cfg.mu.Unlock()
	}

	out := make([]Plugin, len(loaded))
	copy(out, loaded)
	return out
}

// Loaded gibt alle aktuell geladenen Plugins zurück.
func (r *PluginRegistry) Loaded() []Plugin {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Plugin, len(r.loaded))
	copy(out, r.loaded)
	return out
}

// Folders liefert existierende Unterordner name (oder Basisordner bei name == "")
// aller geladenen Disk-Plugins.
func (r *PluginRegistry) Folders(name string) []string {
	loaded := r.Loaded()
	var dirs []string
	for _, p := range loaded {
		if p.Path == "" {
			continue
		}
		target := p.Path
		if strings.TrimSpace(name) != "" {
			target = filepath.Join(p.Path, name)
		}
		if isDir(target) {
			dirs = append(dirs, target)
		}
	}
	return dirs
}

// RegisterBundled registriert ein gebündeltes Plugin in der globalen Registry.
func RegisterBundled(p Plugin) {
	Plugins.RegisterBundled(p)
}

// Found ermittelt Plugins über die globale Registry.
func Found(cwd string) []Plugin {
	return Plugins.Found(cwd)
}

// Enabled prüft die Aktivierung über die globale Registry.
func Enabled(p Plugin, cfg *Config) bool {
	return Plugins.Enabled(p, cfg)
}

// Loaded liefert geladene Plugins aus der globalen Registry.
func Loaded() []Plugin {
	return Plugins.Loaded()
}

// Folders liefert Unterordner geladener Plugins aus der globalen Registry.
func Folders(name string) []string {
	return Plugins.Folders(name)
}
