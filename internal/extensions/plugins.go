package extensions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
)

var (
	validPluginNameRE = regexp.MustCompile(`^[a-z0-9_]+/[a-z0-9_]+$`)
	validPluginKindRE = regexp.MustCompile(`^[a-z0-9_-]+$`)
)

// PluginSource beschreibt eine geparste Plugin-Quelle im Format [kind:]author/repo[@ref].
type PluginSource struct {
	Raw    string
	Kind   string
	Name   string
	Author string
	Repo   string
	Ref    string
}

// Canonical liefert die kanonische Quelldarstellung kind:author/repo[@ref].
func (s PluginSource) Canonical() string {
	base := s.Kind + ":" + s.Name
	if s.Ref != "" {
		return base + "@" + s.Ref
	}
	return base
}

func isSafeGitRef(ref string) bool {
	if ref == "" || strings.TrimSpace(ref) != ref {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "//") {
		return false
	}
	if strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n?#\\\x00") {
		return false
	}
	return true
}

// ParsePluginSource parst und validiert eine Plugin-Quelle ([kind:]author/repo[@ref], Default github).
func ParsePluginSource(raw string) (PluginSource, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return PluginSource{}, errors.New("Plugin-Quelle darf nicht leer sein")
	}

	kind := "github"
	rest := s
	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		slash := strings.IndexByte(s, '/')
		if slash < 0 || colon < slash {
			kind = strings.ToLower(strings.TrimSpace(s[:colon]))
			rest = strings.TrimSpace(s[colon+1:])
		}
	}
	if !validPluginKindRE.MatchString(kind) {
		return PluginSource{}, fmt.Errorf("ungültiger Plugin-Quellentyp %q", kind)
	}

	name := rest
	ref := ""
	if at := strings.IndexByte(rest, '@'); at >= 0 {
		name = rest[:at]
		ref = rest[at+1:]
		if !isSafeGitRef(ref) {
			return PluginSource{}, fmt.Errorf("ungültige Ref-Angabe %q", ref)
		}
	}

	if !validPluginNameRE.MatchString(name) {
		return PluginSource{}, fmt.Errorf("ungültiger Plugin-Name %q (erwartet author/repo mit [a-z0-9_])", name)
	}
	author, repo, _ := strings.Cut(name, "/")
	return PluginSource{
		Raw:    s,
		Kind:   kind,
		Name:   name,
		Author: author,
		Repo:   repo,
		Ref:    ref,
	}, nil
}

// InstallInfo beschreibt die Installationsmetadaten in .install.json.
type InstallInfo struct {
	Source   string `json:"source"`
	Revision string `json:"revision"`
}

// ScanNode beschreibt einen Knoten im rekursiven Abhängigkeitsbaum von Scan.
type ScanNode struct {
	Source           PluginSource
	Depth            int
	Wanted           string
	Meta             core.PluginMeta
	Installed        bool
	InstalledVersion string
	Enabled          bool
	Problems         []string
	Err              error
	Cycle            bool
	Duplicate        bool
}

func parseSemVer(raw string) ([]int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, false
	}
	if s[0] == 'v' || s[0] == 'V' {
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return nil, false
	}
	if plus := strings.IndexByte(s, '+'); plus >= 0 {
		s = s[:plus]
	}
	if dash := strings.IndexByte(s, '-'); dash >= 0 {
		s = s[:dash]
	}
	if s == "" {
		return nil, false
	}
	parts := strings.Split(s, ".")
	nums := make([]int, len(parts))
	for i, part := range parts {
		if part == "" {
			return nil, false
		}
		for j := 0; j < len(part); j++ {
			if part[j] < '0' || part[j] > '9' {
				return nil, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, false
		}
		nums[i] = n
	}
	for len(nums) > 1 && nums[len(nums)-1] == 0 {
		nums = nums[:len(nums)-1]
	}
	return nums, true
}

func compareSemVer(a, b []int) int {
	n := max(len(a), len(b))
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(a) {
			va = a[i]
		}
		if i < len(b) {
			vb = b[i]
		}
		if c := cmp.Compare(va, vb); c != 0 {
			return c
		}
	}
	return 0
}

// Satisfies prüft, ob die vorhandene SemVer-Version have die Bedingung wanted erfüllt
// (>=, <=, ==, !=, >, <, kommasepariert, bare Version = >=, leer/* = beliebig,
// nachgestellte Nullen werden ignoriert).
func Satisfies(have, wanted string) bool {
	w := strings.TrimSpace(wanted)
	if w == "" || w == "*" {
		return true
	}
	haveNums, ok := parseSemVer(have)
	if !ok {
		return false
	}

	clauses := strings.Split(w, ",")
	for _, rawClause := range clauses {
		clause := strings.TrimSpace(rawClause)
		if clause == "" || clause == "*" {
			continue
		}
		op := ">="
		verStr := clause
		switch {
		case strings.HasPrefix(clause, ">="):
			op = ">="
			verStr = strings.TrimSpace(clause[2:])
		case strings.HasPrefix(clause, "<="):
			op = "<="
			verStr = strings.TrimSpace(clause[2:])
		case strings.HasPrefix(clause, "=="):
			op = "=="
			verStr = strings.TrimSpace(clause[2:])
		case strings.HasPrefix(clause, "!="):
			op = "!="
			verStr = strings.TrimSpace(clause[2:])
		case strings.HasPrefix(clause, ">"):
			op = ">"
			verStr = strings.TrimSpace(clause[1:])
		case strings.HasPrefix(clause, "<"):
			op = "<"
			verStr = strings.TrimSpace(clause[1:])
		}
		if verStr == "*" {
			continue
		}
		wantNums, ok := parseSemVer(verStr)
		if !ok {
			return false
		}
		c := compareSemVer(haveNums, wantNums)
		switch op {
		case ">=":
			if c < 0 {
				return false
			}
		case "<=":
			if c > 0 {
				return false
			}
		case "==":
			if c != 0 {
				return false
			}
		case "!=":
			if c == 0 {
				return false
			}
		case ">":
			if c <= 0 {
				return false
			}
		case "<":
			if c >= 0 {
				return false
			}
		}
	}
	return true
}

// PluginsExtension verwaltet installierte und gebündelte Plugins, SemVer-/Dependency-Checks,
// Minimal-Diff-Toggles, Asset-Reloads (prompts/, skills/, tips.txt, config.json) sowie /plugins.
type PluginsExtension struct {
	Config     *core.Config
	Hooks      *core.HookRegistry
	Commands   *core.CommandRegistry
	Plugins    *core.PluginRegistry
	Kernel     *core.Kernel
	Agent      *agent.Agent
	UI         *core.UI
	Skills     *SkillsExtension
	Version    string
	ReloadFunc func(ctx context.Context) error

	mu            sync.Mutex
	lastConfigKey string
}

// NewPluginsExtension erzeugt eine konfigurierte PluginsExtension.
func NewPluginsExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	plugins *core.PluginRegistry,
	kernel *core.Kernel,
	ag *agent.Agent,
	ui *core.UI,
	skills *SkillsExtension,
) *PluginsExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if plugins == nil {
		plugins = core.Plugins
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &PluginsExtension{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Plugins:  plugins,
		Kernel:   kernel,
		Agent:    ag,
		UI:       ui,
		Skills:   skills,
	}
}

func (p *PluginsExtension) hooks() *core.HookRegistry {
	if p != nil && p.Hooks != nil {
		return p.Hooks
	}
	return core.Hooks
}

func (p *PluginsExtension) commands() *core.CommandRegistry {
	if p != nil && p.Commands != nil {
		return p.Commands
	}
	if p != nil && p.Kernel != nil && p.Kernel.Commands != nil {
		return p.Kernel.Commands
	}
	return core.Commands
}

func (p *PluginsExtension) plugins() *core.PluginRegistry {
	if p != nil && p.Plugins != nil {
		return p.Plugins
	}
	if p != nil && p.Kernel != nil && p.Kernel.Plugins != nil {
		return p.Kernel.Plugins
	}
	return core.Plugins
}

func (p *PluginsExtension) ui() *core.UI {
	if p != nil && p.UI != nil {
		return p.UI
	}
	return core.DefaultUI
}

func (p *PluginsExtension) config() *core.Config {
	if p != nil && p.Config != nil {
		return p.Config
	}
	if p != nil && p.Kernel != nil && p.Kernel.Config != nil {
		return p.Kernel.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (p *PluginsExtension) currentCwd() string {
	return resolveExtensionCwd(p.Config, p.Kernel)
}

func (p *PluginsExtension) coreVersion() string {
	if p != nil && strings.TrimSpace(p.Version) != "" {
		return strings.TrimSpace(p.Version)
	}
	return core.Version
}

func normalizeDependencyName(depKey string) string {
	if parsed, err := ParsePluginSource(depKey); err == nil {
		return parsed.Name
	}
	trimmed := strings.TrimSpace(depKey)
	if colon := strings.IndexByte(trimmed, ':'); colon >= 0 {
		slash := strings.IndexByte(trimmed, '/')
		if slash < 0 || colon < slash {
			trimmed = strings.TrimSpace(trimmed[colon+1:])
		}
	}
	if at := strings.IndexByte(trimmed, '@'); at >= 0 {
		trimmed = strings.TrimSpace(trimmed[:at])
	}
	return trimmed
}

func (p *PluginsExtension) checkHostVersions(meta core.PluginMeta) []string {
	var probs []string
	curVer := p.coreVersion()
	if strings.TrimSpace(meta.S0lite) != "" && !Satisfies(curVer, meta.S0lite) {
		probs = append(probs, fmt.Sprintf("requires s0lite %s (have %s)", meta.S0lite, curVer))
	}
	if strings.TrimSpace(meta.A0lite) != "" && !Satisfies(curVer, meta.A0lite) {
		probs = append(probs, fmt.Sprintf("requires a0lite %s (have %s)", meta.A0lite, curVer))
	}
	return probs
}

// Problems prüft s0lite/a0lite-Mindestversion gegen core.Version sowie dependencies
// (fehlend, ausgeschaltet, falsche Version) und liefert nicht-blockierende Warnungen.
func (p *PluginsExtension) Problems(plugin core.Plugin) []string {
	probs := p.checkHostVersions(plugin.Meta)
	if len(plugin.Meta.Dependencies) == 0 {
		return probs
	}

	reg := p.plugins()
	cfg := p.config()
	cwd := p.currentCwd()
	foundByName := make(map[string]core.Plugin)
	for _, item := range reg.Found(cwd) {
		foundByName[item.Name] = item
	}

	depKeys := make([]string, 0, len(plugin.Meta.Dependencies))
	for k := range plugin.Meta.Dependencies {
		depKeys = append(depKeys, k)
	}
	slices.Sort(depKeys)

	for _, depKey := range depKeys {
		wanted := plugin.Meta.Dependencies[depKey]
		depName := normalizeDependencyName(depKey)
		depPlug, exists := foundByName[depName]
		if !exists {
			probs = append(probs, fmt.Sprintf("missing dependency %s", depName))
			continue
		}
		if !reg.Enabled(depPlug, cfg) {
			probs = append(probs, fmt.Sprintf("dependency %s is off", depName))
			continue
		}
		if strings.TrimSpace(wanted) != "" && !Satisfies(depPlug.Meta.Version, wanted) {
			have := depPlug.Meta.Version
			if have == "" {
				have = "unknown"
			}
			probs = append(probs, fmt.Sprintf("dependency %s requires %s (have %s)", depName, wanted, have))
		}
	}
	return probs
}

func configPluginEnabledValue(val any) (bool, bool) {
	switch v := val.(type) {
	case bool:
		return v, true
	case map[string]any:
		if enabled, ok := v["enabled"].(bool); ok {
			return enabled, true
		}
		if disabled, ok := v["disabled"].(bool); ok {
			return !disabled, true
		}
	}
	return false, false
}

func (p *PluginsExtension) missingConfiguredPlugins(found []core.Plugin) []string {
	cfg := p.config()
	if cfg == nil {
		return nil
	}
	raw, ok := cfg.Get("plugins")
	if !ok {
		return nil
	}
	cfgMap, ok := raw.(map[string]any)
	if !ok || len(cfgMap) == 0 {
		return nil
	}
	foundSet := make(map[string]struct{}, len(found))
	for _, pl := range found {
		foundSet[pl.Name] = struct{}{}
	}
	var missing []string
	for name := range cfgMap {
		if _, exists := foundSet[name]; !exists {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing
}

// Tips liest alle nicht-leeren Tipp-Zeilen aus tips.txt aktivierter Disk-Plugins.
func (p *PluginsExtension) Tips() []string {
	folders := p.plugins().Folders("")
	if len(folders) == 0 {
		return nil
	}
	var tips []string
	for _, dir := range folders {
		raw, err := os.ReadFile(filepath.Join(dir, "tips.txt"))
		if err != nil {
			continue
		}
		normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
		for _, line := range strings.Split(normalized, "\n") {
			trimmed := strings.TrimSpace(core.SanitizeTerminalText(line))
			if trimmed != "" {
				tips = append(tips, trimmed)
			}
		}
	}
	return tips
}

func (p *PluginsExtension) currentPluginConfigKey() string {
	folders := p.plugins().Folders("")
	var parts []string
	for _, dir := range folders {
		cfgPath := filepath.Join(dir, "config.json")
		if info, err := os.Stat(cfgPath); err == nil && !info.IsDir() {
			parts = append(parts, fmt.Sprintf("%s:%d:%d", cfgPath, info.Size(), info.ModTime().UnixNano()))
		}
	}
	return strings.Join(parts, "\n")
}

func (p *PluginsExtension) onKernelConfigure(_ *core.Call) error {
	key := p.currentPluginConfigKey()
	p.mu.Lock()
	prev := p.lastConfigKey
	p.lastConfigKey = key
	p.mu.Unlock()
	if key != prev {
		if cfg := p.config(); cfg != nil {
			_ = cfg.Reload()
		}
	}
	return nil
}

func (p *PluginsExtension) onKernelStart(_ *core.Call) error {
	ui := p.ui()
	found := p.plugins().Found(p.currentCwd())
	missing := p.missingConfiguredPlugins(found)
	for _, name := range missing {
		ui.Write(fmt.Sprintf("Plugin %s: not installed\n", core.SanitizeTerminalText(name)), core.WriteOptions{Color: "warning"})
	}
	return nil
}

func (p *PluginsExtension) setPluginEnabled(pl core.Plugin, cfg *core.Config, wantEnabled bool) error {
	if cfg == nil {
		return errors.New("keine Konfiguration verfügbar")
	}
	if err := cfg.ForgetPath("plugins", pl.Name); err != nil {
		return err
	}
	if p.plugins().Enabled(pl, cfg) == wantEnabled {
		return nil
	}
	return cfg.Save(map[string]any{
		"plugins": map[string]any{
			pl.Name: wantEnabled,
		},
	}, true)
}

// Changed lädt die Session-Konfiguration, Plugins und Skills neu, prüft auf Warnungen
// und informiert den Agenten via agent.Note sowie UI.
func (p *PluginsExtension) Changed(ctx context.Context, summary string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(summary) == "" {
		summary = "plugins changed"
	}

	if p.ReloadFunc != nil {
		if err := p.ReloadFunc(ctx); err != nil {
			return err
		}
	} else if p.Kernel != nil {
		if err := p.Kernel.Configure(nil); err != nil {
			return err
		}
	} else if cfg := p.config(); cfg != nil {
		if err := cfg.Reload(); err != nil {
			return err
		}
		if err := cfg.ApplyEnv(); err != nil {
			return err
		}
		p.plugins().Load(cfg.Cwd, cfg)
	}

	if _, err := p.hooks().InvokeContext(ctx, "plugins.changed", nil, summary); err != nil {
		return err
	}
	if p.Skills != nil {
		p.Skills.Discover()
	}

	var warnings []string
	reg := p.plugins()
	cfg := p.config()
	for _, pl := range reg.Found(p.currentCwd()) {
		if !reg.Enabled(pl, cfg) {
			continue
		}
		for _, prob := range p.Problems(pl) {
			warnings = append(warnings, fmt.Sprintf("%s: %s", pl.Name, prob))
		}
	}

	ui := p.ui()
	for _, w := range warnings {
		ui.Write("  ! "+core.SanitizeTerminalText(w)+"\n", core.WriteOptions{Color: "warning"})
	}

	noteText := summary
	if len(warnings) > 0 {
		noteText += "\nWarnings:\n- " + strings.Join(warnings, "\n- ")
	}
	if p.Agent != nil {
		_ = p.Agent.Note(ctx, "plugins", noteText)
	} else {
		_, _ = p.hooks().InvokeContext(ctx, "agent.note", nil, "plugins", noteText)
	}
	return nil
}

func coercePluginMeta(res any) (core.PluginMeta, error) {
	switch v := res.(type) {
	case core.PluginMeta:
		return v, nil
	case *core.PluginMeta:
		if v == nil {
			return core.PluginMeta{}, errors.New("leeres Plugin-Manifest")
		}
		return *v, nil
	case []byte:
		var meta core.PluginMeta
		if err := json.Unmarshal(v, &meta); err != nil {
			return core.PluginMeta{}, err
		}
		return meta, nil
	case string:
		var meta core.PluginMeta
		if err := json.Unmarshal([]byte(v), &meta); err != nil {
			return core.PluginMeta{}, err
		}
		return meta, nil
	default:
		return core.PluginMeta{}, fmt.Errorf("unerwarteter Manifest-Typ %T", res)
	}
}

// Scan lädt und prüft rekursiv das Manifest von source sowie dessen Dependencies über plugins.manifest.
func (p *PluginsExtension) Scan(ctx context.Context, source string) ([]ScanNode, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rootSrc, err := ParsePluginSource(source)
	if err != nil {
		return nil, err
	}

	reg := p.plugins()
	cfg := p.config()
	foundByName := make(map[string]core.Plugin)
	for _, pl := range reg.Found(p.currentCwd()) {
		foundByName[pl.Name] = pl
	}

	ancestors := make(map[string]bool)
	seen := make(map[string]*ScanNode)
	var nodes []ScanNode

	var walk func(src PluginSource, depth int, wanted string)
	walk = func(src PluginSource, depth int, wanted string) {
		if ancestors[src.Name] {
			nodes = append(nodes, ScanNode{
				Source:   src,
				Depth:    depth,
				Wanted:   wanted,
				Cycle:    true,
				Err:      fmt.Errorf("Zyklus erkannt: %s", src.Name),
				Problems: []string{fmt.Sprintf("cycle detected: %s", src.Name)},
			})
			return
		}
		if prev, already := seen[src.Name]; already {
			dup := *prev
			dup.Depth = depth
			dup.Wanted = wanted
			dup.Duplicate = true
			dup.Problems = append([]string(nil), prev.Problems...)
			if wanted != "" && prev.Err == nil && !Satisfies(prev.Meta.Version, wanted) {
				have := prev.Meta.Version
				if have == "" {
					have = "unknown"
				}
				dup.Problems = append(dup.Problems, fmt.Sprintf("requires %s (have %s)", wanted, have))
			}
			nodes = append(nodes, dup)
			return
		}

		node := ScanNode{
			Source: src,
			Depth:  depth,
			Wanted: wanted,
		}
		if existing, ok := foundByName[src.Name]; ok {
			node.Installed = true
			node.InstalledVersion = existing.Meta.Version
			node.Enabled = reg.Enabled(existing, cfg)
		}

		res, err := p.hooks().InvokeContext(ctx, "plugins.manifest", func(_ context.Context, _ *core.Call) (any, error) {
			return nil, fmt.Errorf("keine Plugin-Quelle für %q registriert", src.Kind)
		}, src)
		if err != nil {
			node.Err = err
			node.Problems = append(node.Problems, err.Error())
			seen[src.Name] = &node
			nodes = append(nodes, node)
			return
		}
		meta, err := coercePluginMeta(res)
		if err != nil {
			node.Err = err
			node.Problems = append(node.Problems, err.Error())
			seen[src.Name] = &node
			nodes = append(nodes, node)
			return
		}

		node.Meta = meta
		node.Problems = append(node.Problems, p.checkHostVersions(meta)...)
		if strings.TrimSpace(wanted) != "" && !Satisfies(meta.Version, wanted) {
			have := meta.Version
			if have == "" {
				have = "unknown"
			}
			node.Problems = append(node.Problems, fmt.Sprintf("requires %s (have %s)", wanted, have))
		}

		seen[src.Name] = &node
		nodes = append(nodes, node)

		if len(meta.Dependencies) == 0 {
			return
		}
		ancestors[src.Name] = true
		defer delete(ancestors, src.Name)

		depKeys := make([]string, 0, len(meta.Dependencies))
		for k := range meta.Dependencies {
			depKeys = append(depKeys, k)
		}
		slices.Sort(depKeys)

		for _, depKey := range depKeys {
			depWanted := meta.Dependencies[depKey]
			depSrc, parseErr := ParsePluginSource(depKey)
			if parseErr != nil {
				nodes = append(nodes, ScanNode{
					Source:   PluginSource{Raw: depKey, Name: depKey},
					Depth:    depth + 1,
					Wanted:   depWanted,
					Err:      parseErr,
					Problems: []string{parseErr.Error()},
				})
				continue
			}
			walk(depSrc, depth+1, depWanted)
		}
	}

	walk(rootSrc, 0, "")
	return nodes, nil
}

// Report formatiert das Scan-Ergebnis als eingerückten Baum.
