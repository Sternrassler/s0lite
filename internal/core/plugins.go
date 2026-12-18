package core

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// PluginMeta enthält die Metadaten aus plugin.json.
type PluginMeta struct {
	Name         string            `json:"name,omitempty"`
	Title        string            `json:"title,omitempty"`
	Description  string            `json:"description,omitempty"`
	Version      string            `json:"version,omitempty"`
	Disabled     bool              `json:"disabled,omitempty"`
	S0lite       string            `json:"s0lite,omitempty"`
	A0lite       string            `json:"a0lite,omitempty"`
	Dependencies map[string]string `json:"dependencies,omitempty"`
}

// PluginRegistrar bietet einen expliziten Registrierungskontext für Plugins,
// sodass Hooks und Commands ohne Goroutine-ID-Zuordnung (und auch aus
// Kind-Goroutines) eindeutig diesem Plugin zugeordnet werden.
//
// Semantik bei gebundenen Registries: Before, After, Wrap und RegisterCommand
// registrieren in alle Hook- bzw. Command-Registries, die an die zugehörige
// PluginRegistry gebunden sind (bei der globalen Plugins-Registry ggf. mehrere
// Kernel- oder Test-Registries), während Init() ohne Parameter jeweils nur in
// die dort direkt aufgerufene Registry registriert. Ist eine isolierte
// PluginRegistry noch an keine Hook-/Command-Registry gebunden, erfolgt bewusst
// kein Fallback auf die globalen Registries Hooks/Commands (No-Op).
type PluginRegistrar struct {
	registry *PluginRegistry
	plugin   string
}

// PluginName gibt den Namen des zugeordneten Plugins zurück.
func (p *PluginRegistrar) PluginName() string {
	if p == nil {
		return ""
	}
	return p.plugin
}

// Registry gibt die zugehörige PluginRegistry zurück.
func (p *PluginRegistrar) Registry() *PluginRegistry {
	if p == nil {
		return nil
	}
	return p.registry
}

// HookRegistries gibt alle an die PluginRegistry gebundenen HookRegistries zurück.
func (p *PluginRegistrar) HookRegistries() []*HookRegistry {
	return p.hookRegistries()
}

// UI gibt die an die zugehörige PluginRegistry gebundene Terminal-UI zurück (oder nil).
func (p *PluginRegistrar) UI() *UI {
	if p == nil || p.registry == nil {
		return nil
	}
	return p.registry.UI()
}

func (p *PluginRegistrar) hookRegistries() []*HookRegistry {
	if p == nil || p.registry == nil {
		return nil
	}
	p.registry.mu.RLock()
	defer p.registry.mu.RUnlock()
	if len(p.registry.hookRegs) == 0 {
		return nil
	}
	out := make([]*HookRegistry, 0, len(p.registry.hookRegs))
	if primary := p.registry.primaryHookReg; primary != nil {
		if _, ok := p.registry.hookRegs[primary]; ok {
			out = append(out, primary)
		}
	}
	for h := range p.registry.hookRegs {
		if h == p.registry.primaryHookReg {
			continue
		}
		out = append(out, h)
	}
	return out
}

func (p *PluginRegistrar) commandRegistries() []*CommandRegistry {
	if p == nil || p.registry == nil {
		return nil
	}
	p.registry.mu.RLock()
	defer p.registry.mu.RUnlock()
	if len(p.registry.cmdRegs) == 0 {
		return nil
	}
	out := make([]*CommandRegistry, 0, len(p.registry.cmdRegs))
	for c := range p.registry.cmdRegs {
		out = append(out, c)
	}
	return out
}

// Before registriert einen Before-Hook explizit für dieses Plugin in allen
// an die PluginRegistry gebundenen HookRegistries.
func (p *PluginRegistrar) Before(name string, order int, fn BeforeFunc) {
	for _, h := range p.hookRegistries() {
		h.beforeForPlugin(name, order, p.plugin, fn)
	}
}

// After registriert einen After-Hook explizit für dieses Plugin in allen
// an die PluginRegistry gebundenen HookRegistries.
func (p *PluginRegistrar) After(name string, order int, fn AfterFunc) {
	for _, h := range p.hookRegistries() {
		h.afterForPlugin(name, order, p.plugin, fn)
	}
}

// Wrap registriert einen Wrap-Hook explizit für dieses Plugin in allen
// an die PluginRegistry gebundenen HookRegistries.
func (p *PluginRegistrar) Wrap(name string, order int, fn WrapFunc) {
	for _, h := range p.hookRegistries() {
		h.wrapForPlugin(name, order, p.plugin, fn)
	}
}

// RegisterCommand registriert einen Befehl explizit für dieses Plugin in allen
// an die PluginRegistry gebundenen CommandRegistries.
func (p *PluginRegistrar) RegisterCommand(cmd Command) {
	for _, c := range p.commandRegistries() {
		c.registerForPlugin(cmd, p.plugin)
	}
}

// Plugin repräsentiert ein gebündeltes oder auf der Festplatte gefundenes Plugin.
//
// Bei gesetztem InitWith wird der explizite PluginRegistrar ohne runtime.Stack
// verwendet (auch aus Kind-Goroutines); dessen Methoden registrieren in alle an
// die PluginRegistry gebundenen Hook- und Command-Registries (ohne Fallback auf
// globale Registries bei ungebundenen isolierten Instanzen). Für das
// spezifikationskonforme Init() ohne Parameter gilt der Vertrag: Alle Hooks und
// Commands müssen synchron innerhalb der Goroutine registriert werden, die Init
// ausführt, und wirken jeweils nur auf die konkret aufgerufene Registry.
type Plugin struct {
	Name     string
	Path     string
	Bundled  bool
	Meta     PluginMeta
	Init     func()
	InitWith func(reg *PluginRegistrar)
}

// PluginRegistry verwaltet gebündelte, gefundene und geladene Plugins.
type PluginRegistry struct {
	mu             sync.RWMutex
	initMu         sync.Mutex
	bundled        map[string]Plugin
	loaded         []Plugin
	initialized    map[string]struct{}
	initializing   map[string]chan struct{}
	disabled       map[string]bool
	hookRegs       map[*HookRegistry]struct{}
	primaryHookReg *HookRegistry
	cmdRegs        map[*CommandRegistry]struct{}
	ui             *UI
}

// BindUI verknüpft die aktive Terminal-UI mit dieser PluginRegistry und gibt
// die zuvor gebundene UI zurück (nil hebt die Bindung auf).
func (r *PluginRegistry) BindUI(u *UI) *UI {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	prev := r.ui
	r.ui = u
	r.mu.Unlock()
	return prev
}

// UI gibt die an diese PluginRegistry gebundene Terminal-UI zurück (oder nil).
func (r *PluginRegistry) UI() *UI {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ui
}

// NewPluginRegistry erstellt eine isolierte Plugin-Registry.
func NewPluginRegistry() *PluginRegistry {
	return &PluginRegistry{
		bundled:      make(map[string]Plugin),
		initialized:  make(map[string]struct{}),
		initializing: make(map[string]chan struct{}),
		disabled:     make(map[string]bool),
		hookRegs:     make(map[*HookRegistry]struct{}),
		cmdRegs:      make(map[*CommandRegistry]struct{}),
	}
}

// Plugins ist die globale Standard-Plugin-Registry.
var Plugins = NewPluginRegistry()

func init() {
	Plugins.bindHookRegistry(Hooks)
	Plugins.bindCommandRegistry(Commands)
}

var (
	activePluginInitCount atomic.Int32
	activePluginScopesMu  sync.RWMutex
	activePluginScopes    = make(map[uint64]pluginInitScope)
)

type pluginInitScope struct {
	reg  *PluginRegistry
	name string
}

// currentGoroutineID liest die numerische Goroutine-ID aus dem Kopf von runtime.Stack
// ("goroutine <id> [...]"). Da runtime.Stack kein stabiles öffentliches ID-API
// garantiert, liefert die Funktion bei unerwartetem Format (0, false), sodass
// Aufrufer ohne Zuordnung fortfahren.
func currentGoroutineID() (uint64, bool) {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	const prefix = "goroutine "
	if n <= len(prefix) || string(buf[:len(prefix)]) != prefix {
		return 0, false
	}
	var id uint64
	digits := 0
	i := len(prefix)
	for ; i < n; i++ {
		c := buf[i]
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + uint64(c-'0')
		digits++
	}
	return id, digits > 0 && i < n && buf[i] == ' '
}

func currentActivePluginForHookRegistry(h *HookRegistry) string {
	if activePluginInitCount.Load() == 0 {
		return ""
	}
	gid, ok := currentGoroutineID()
	if !ok {
		return ""
	}
	activePluginScopesMu.RLock()
	scope, exists := activePluginScopes[gid]
	activePluginScopesMu.RUnlock()
	if !exists || scope.reg == nil || scope.name == "" {
		return ""
	}
	if scope.reg.hasHookRegistry(h) || scope.reg.tryBindHookRegistryIfUnbound(h) {
		return scope.name
	}
	return ""
}

func currentActivePluginForCommandRegistry(c *CommandRegistry) string {
	if activePluginInitCount.Load() == 0 {
		return ""
	}
	gid, ok := currentGoroutineID()
	if !ok {
		return ""
	}
	activePluginScopesMu.RLock()
	scope, exists := activePluginScopes[gid]
	activePluginScopesMu.RUnlock()
	if !exists || scope.reg == nil || scope.name == "" {
		return ""
	}
	if scope.reg.hasCommandRegistry(c) || scope.reg.tryBindCommandRegistryIfUnbound(c) {
		return scope.name
	}
	return ""
}

func (r *PluginRegistry) hasHookRegistry(h *HookRegistry) bool {
	if r == nil || h == nil {
		return false
	}
	r.mu.RLock()
	_, ok := r.hookRegs[h]
	r.mu.RUnlock()
	return ok
}

func (r *PluginRegistry) tryBindHookRegistryIfUnbound(h *HookRegistry) bool {
	if r == nil || h == nil {
		return false
	}
	r.mu.Lock()
	if len(r.hookRegs) > 0 {
		_, ok := r.hookRegs[h]
		r.mu.Unlock()
		return ok
	}
	if r.hookRegs == nil {
		r.hookRegs = make(map[*HookRegistry]struct{})
	}
	r.hookRegs[h] = struct{}{}
	r.primaryHookReg = h
	var disabledCopy map[string]bool
	if len(r.disabled) > 0 {
		disabledCopy = make(map[string]bool, len(r.disabled))
		for k, v := range r.disabled {
			disabledCopy[k] = v
		}
	}
	r.mu.Unlock()
	if disabledCopy != nil {
		h.setDisabledPlugins(disabledCopy)
	}
	return true
}

func (r *PluginRegistry) hasCommandRegistry(c *CommandRegistry) bool {
	if r == nil || c == nil {
		return false
	}
	r.mu.RLock()
	_, ok := r.cmdRegs[c]
	r.mu.RUnlock()
	return ok
}

func (r *PluginRegistry) tryBindCommandRegistryIfUnbound(c *CommandRegistry) bool {
	if r == nil || c == nil {
		return false
	}
	r.mu.Lock()
	if len(r.cmdRegs) > 0 {
		_, ok := r.cmdRegs[c]
		r.mu.Unlock()
		return ok
	}
	if r.cmdRegs == nil {
		r.cmdRegs = make(map[*CommandRegistry]struct{})
	}
	r.cmdRegs[c] = struct{}{}
	var disabledCopy map[string]bool
	if len(r.disabled) > 0 {
		disabledCopy = make(map[string]bool, len(r.disabled))
		for k, v := range r.disabled {
			disabledCopy[k] = v
		}
	}
	r.mu.Unlock()
	if disabledCopy != nil {
		c.setDisabledPlugins(disabledCopy)
	}
	return true
}

func (r *PluginRegistry) bindHookRegistry(h *HookRegistry) {
	if r == nil || h == nil {
		return
	}
	r.mu.Lock()
	if r.hookRegs == nil {
		r.hookRegs = make(map[*HookRegistry]struct{})
	}
	_, already := r.hookRegs[h]
	if !already {
		r.hookRegs[h] = struct{}{}
	}
	r.primaryHookReg = h
	var disabledCopy map[string]bool
	if !already && len(r.disabled) > 0 {
		disabledCopy = make(map[string]bool, len(r.disabled))
		for k, v := range r.disabled {
			disabledCopy[k] = v
		}
	}
	r.mu.Unlock()

	if disabledCopy != nil {
		h.setDisabledPlugins(disabledCopy)
	}
}

func (r *PluginRegistry) bindCommandRegistry(c *CommandRegistry) {
	if r == nil || c == nil {
		return
	}
	r.mu.Lock()
	if r.cmdRegs == nil {
		r.cmdRegs = make(map[*CommandRegistry]struct{})
	}
	_, already := r.cmdRegs[c]
	if !already {
		r.cmdRegs[c] = struct{}{}
	}
	var disabledCopy map[string]bool
	if !already && len(r.disabled) > 0 {
		disabledCopy = make(map[string]bool, len(r.disabled))
		for k, v := range r.disabled {
			disabledCopy[k] = v
		}
	}
	r.mu.Unlock()

	if disabledCopy != nil {
		c.setDisabledPlugins(disabledCopy)
	}
}

// RegisterBundled registriert ein im Binary gebündeltes Plugin.
func (r *PluginRegistry) RegisterBundled(p Plugin) {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return
	}
	p.Name = name
	p.Bundled = true
	r.mu.Lock()
	if r.bundled == nil {
		r.bundled = make(map[string]Plugin)
	}
	r.bundled[name] = p
	if r.initialized != nil {
		delete(r.initialized, name)
	}
	hookRegs := make([]*HookRegistry, 0, len(r.hookRegs))
	for h := range r.hookRegs {
		hookRegs = append(hookRegs, h)
	}
	cmdRegs := make([]*CommandRegistry, 0, len(r.cmdRegs))
	for c := range r.cmdRegs {
		cmdRegs = append(cmdRegs, c)
	}
	r.mu.Unlock()

	for _, h := range hookRegs {
		h.purgePlugin(name)
	}
	for _, c := range cmdRegs {
		c.purgePlugin(name)
	}
}

// Found ermittelt alle verfügbaren Plugins (Bundled + Disk plugins/<author>/<repo>/plugin.json).
// Bei gleichen Namen gewinnt der nächstgelegene Root; ein Disk-Plugin aus einem
// vertrauten oder persönlichen Root hat dabei bewusst Vorrang vor einem gebündelten
// Plugin gleichen Namens und ersetzt dieses vollständig (Bundled=false, Init=nil).
// Das Ergebnis ist alphabetisch sortiert.
func (r *PluginRegistry) Found(cwd string) []Plugin {
	byName := make(map[string]Plugin)

	r.mu.RLock()
	for name, p := range r.bundled {
		byName[name] = p
	}
	r.mu.RUnlock()

	home := Home()
	isTrusted := newLazyTrustChecker()
	diskSeen := make(map[string]struct{})
	for _, root := range Roots(cwd, false) {
		safeRoot, ok := resolveRootForRead(root, home, isTrusted)
		if !ok {
			continue
		}
		pluginsDir := filepath.Join(safeRoot, "plugins")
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

func (r *PluginRegistry) updateDisabledState(found []Plugin, enabledSet map[string]bool) {
	r.mu.Lock()
	disabled := make(map[string]bool)
	activeBundled := make(map[string]bool, len(found))
	for _, p := range found {
		if !enabledSet[p.Name] {
			disabled[p.Name] = true
			continue
		}
		if p.Bundled {
			activeBundled[p.Name] = true
		}
	}
	for name := range r.initialized {
		if !activeBundled[name] {
			disabled[name] = true
		}
	}
	r.disabled = disabled
	hookRegs := make([]*HookRegistry, 0, len(r.hookRegs))
	for h := range r.hookRegs {
		hookRegs = append(hookRegs, h)
	}
	cmdRegs := make([]*CommandRegistry, 0, len(r.cmdRegs))
	for c := range r.cmdRegs {
		cmdRegs = append(cmdRegs, c)
	}
	r.mu.Unlock()

	for _, h := range hookRegs {
		h.setDisabledPlugins(disabled)
	}
	for _, c := range cmdRegs {
		c.setDisabledPlugins(disabled)
	}
}

// runPluginInit bevorzugt den expliziten PluginRegistrar (InitWith) ohne
// runtime.Stack-Abhängigkeit. Für Init() ohne Parameter wird die aktive
// Plugin-Zuordnung ausschließlich an die Goroutine-ID von p.Init gebunden.
func (r *PluginRegistry) runPluginInit(p Plugin) {
	if p.InitWith != nil {
		p.InitWith(&PluginRegistrar{registry: r, plugin: p.Name})
		return
	}
	if p.Init == nil {
		return
	}
	r.initMu.Lock()
	defer r.initMu.Unlock()

	if gid, ok := currentGoroutineID(); ok {
		activePluginScopesMu.Lock()
		prev, hadPrev := activePluginScopes[gid]
		activePluginScopes[gid] = pluginInitScope{reg: r, name: p.Name}
		activePluginScopesMu.Unlock()
		activePluginInitCount.Add(1)
		defer func() {
			activePluginInitCount.Add(-1)
			activePluginScopesMu.Lock()
			if hadPrev {
				activePluginScopes[gid] = prev
			} else {
				delete(activePluginScopes, gid)
			}
			activePluginScopesMu.Unlock()
		}()
	}

	p.Init()
}

func (r *PluginRegistry) ensurePluginInit(p Plugin) {
	if p.Init == nil && p.InitWith == nil {
		return
	}
	for {
		r.mu.Lock()
		if r.initialized == nil {
			r.initialized = make(map[string]struct{})
		}
		if r.initializing == nil {
			r.initializing = make(map[string]chan struct{})
		}
		if _, done := r.initialized[p.Name]; done {
			r.mu.Unlock()
			return
		}
		if ch, inFlight := r.initializing[p.Name]; inFlight {
			r.mu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		r.initializing[p.Name] = ch
		r.mu.Unlock()

		var panicked any
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					panicked = rec
				}
			}()
			r.runPluginInit(p)
		}()

		r.mu.Lock()
		delete(r.initializing, p.Name)
		if panicked == nil {
			r.initialized[p.Name] = struct{}{}
		}
		close(ch)
		r.mu.Unlock()

		if panicked != nil {
			panic(panicked)
		}
		return
	}
}

// Load aktiviert alle zulässigen Plugins für cwd und cfg und führt ihre Init-Funktion aus.
// Bereits initialisierte Plugins werden bei wiederholtem Aufruf nicht erneut initialisiert.
func (r *PluginRegistry) Load(cwd string, cfg *Config) []Plugin {
	found := r.Found(cwd)
	enabledSet := make(map[string]bool, len(found))
	for _, p := range found {
		if r.Enabled(p, cfg) {
			enabledSet[p.Name] = true
		}
	}

	r.updateDisabledState(found, enabledSet)

	var loaded []Plugin
	var dirs []string

	for _, p := range found {
		if !enabledSet[p.Name] {
			continue
		}
		r.ensurePluginInit(p)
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
