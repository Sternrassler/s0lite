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
func (p *PluginsExtension) Report(nodes []ScanNode) string {
	if len(nodes) == 0 {
		return ""
	}
	var lines []string
	for _, n := range nodes {
		indent := strings.Repeat("  ", n.Depth)
		name := core.SanitizeTerminalText(n.Source.Name)
		if n.Source.Ref != "" {
			name += "@" + core.SanitizeTerminalText(n.Source.Ref)
		}

		status := "new"
		switch {
		case n.Cycle:
			status = "cycle"
		case n.Err != nil:
			status = "error"
		case n.Installed:
			if n.Enabled {
				status = "installed (on)"
			} else {
				status = "installed (off)"
			}
		}

		line := fmt.Sprintf("%s%s  %s", indent, name, status)
		if n.Meta.Version != "" {
			line += "  " + core.SanitizeTerminalText(n.Meta.Version)
		}
		if n.Meta.Title != "" {
			line += "  " + core.SanitizeTerminalText(n.Meta.Title)
		}
		if len(n.Problems) > 0 {
			safeProbs := make([]string, len(n.Problems))
			for i, prob := range n.Problems {
				safeProbs[i] = core.SanitizeTerminalText(prob)
			}
			line += " ! " + strings.Join(safeProbs, "; ")
		}
		if n.Meta.Description != "" {
			line += " · " + core.SanitizeTerminalText(n.Meta.Description)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n") + "\n"
}

func (p *PluginsExtension) formatPluginListLine(pl core.Plugin, enabled bool, probs []string) string {
	status := "off"
	if enabled {
		status = "on"
	}
	line := fmt.Sprintf("%s  %s", core.SanitizeTerminalText(pl.Name), status)
	if pl.Meta.Version != "" {
		line += "  " + core.SanitizeTerminalText(pl.Meta.Version)
	}
	if pl.Meta.Title != "" {
		line += "  " + core.SanitizeTerminalText(pl.Meta.Title)
	}
	if len(probs) > 0 {
		safeProbs := make([]string, len(probs))
		for i, prob := range probs {
			safeProbs[i] = core.SanitizeTerminalText(prob)
		}
		line += " ! " + strings.Join(safeProbs, "; ")
	}
	if pl.Meta.Description != "" {
		line += " · " + core.SanitizeTerminalText(pl.Meta.Description)
	}
	return line
}

func (p *PluginsExtension) runList() (int, error) {
	ui := p.ui()
	reg := p.plugins()
	cfg := p.config()
	found := reg.Found(p.currentCwd())
	missing := p.missingConfiguredPlugins(found)

	if len(found) == 0 && len(missing) == 0 {
		ui.Write("Keine Plugins gefunden.\n", core.WriteOptions{})
		return 0, nil
	}

	for _, pl := range found {
		line := p.formatPluginListLine(pl, reg.Enabled(pl, cfg), p.Problems(pl))
		ui.Write(ui.Cut(line, 0)+"\n", core.WriteOptions{})
	}

	if len(missing) > 0 {
		rawCfg, _ := cfg.Get("plugins")
		cfgMap, _ := rawCfg.(map[string]any)
		for _, name := range missing {
			state := ""
			if enabled, ok := configPluginEnabledValue(cfgMap[name]); ok {
				if enabled {
					state = "on  "
				} else {
					state = "off  "
				}
			}
			line := fmt.Sprintf("%s  %snot installed", core.SanitizeTerminalText(name), state)
			ui.Write(ui.Cut(line, 0)+"\n", core.WriteOptions{})
		}
	}
	return 0, nil
}

func (p *PluginsExtension) buildToggleChoices(found []core.Plugin, cfg *core.Config) []Choice {
	reg := p.plugins()
	choices := make([]Choice, len(found))
	for i, pl := range found {
		enabled := reg.Enabled(pl, cfg)
		status := "off"
		if enabled {
			status = "on"
		}
		var descParts []string
		if pl.Meta.Version != "" {
			descParts = append(descParts, core.SanitizeTerminalText(pl.Meta.Version))
		}
		if pl.Meta.Title != "" {
			descParts = append(descParts, core.SanitizeTerminalText(pl.Meta.Title))
		}
		for _, prob := range p.Problems(pl) {
			descParts = append(descParts, "! "+core.SanitizeTerminalText(prob))
		}
		if pl.Meta.Description != "" {
			descParts = append(descParts, core.SanitizeTerminalText(pl.Meta.Description))
		}
		choices[i] = Choice{
			Value:       pl.Name,
			Label:       fmt.Sprintf("[%s] %s", status, core.SanitizeTerminalText(pl.Name)),
			Description: strings.Join(descParts, " · "),
			Current:     enabled,
		}
	}
	return choices
}

func (p *PluginsExtension) runToggleDialog(ctx context.Context) (int, error) {
	ui := p.ui()
	reg := p.plugins()
	cwd := p.currentCwd()
	found := reg.Found(cwd)
	if len(found) == 0 {
		return p.runList()
	}

	cfg := p.config()
	initialEnabled := make(map[string]bool, len(found))
	byName := make(map[string]core.Plugin, len(found))
	for _, pl := range found {
		initialEnabled[pl.Name] = reg.Enabled(pl, cfg)
		byName[pl.Name] = pl
	}

	box := NewBox()
	box.Label = "Plugins (Enter: toggle, Esc: close)"
	box.Choices = p.buildToggleChoices(found, cfg)
	if missing := p.missingConfiguredPlugins(found); len(missing) > 0 {
		box.Note = "Not installed: " + strings.Join(missing, ", ")
	}
	box.OnKey = func(_ context.Context, b *Box, key KeyEvent) bool {
		if key.Name != "enter" {
			return false
		}
		choices, _ := b.Snapshot()
		filtered := FilterChoices(choices, b.Text)
		if len(filtered) == 0 {
			return true
		}
		idx := b.menuIdx
		if idx < 0 {
			idx = 0
		}
		if idx >= len(filtered) {
			idx = len(filtered) - 1
		}
		targetName := filtered[idx].Value
		pl, ok := byName[targetName]
		if !ok {
			return true
		}
		curCfg := p.config()
		want := !reg.Enabled(pl, curCfg)
		if err := p.setPluginEnabled(pl, curCfg, want); err != nil {
			b.setValidationNote(err.Error())
			return true
		}
		newChoices := p.buildToggleChoices(found, curCfg)
		stateLabel := "off"
		if want {
			stateLabel = "on"
		}
		b.mu.Lock()
		b.Choices = newChoices
		b.Note = fmt.Sprintf("%s: %s (Esc to close)", targetName, stateLabel)
		b.validationActive = false
		b.savedNote = ""
		b.mu.Unlock()
		return true
	}

	selected, cancelled, err := runDialog(ctx, p.hooks(), ui, box)
	if err != nil {
		return 1, err
	}
	if !cancelled && strings.TrimSpace(selected) != "" {
		if pl, ok := byName[strings.TrimSpace(selected)]; ok {
			curCfg := p.config()
			want := !reg.Enabled(pl, curCfg)
			if err := p.setPluginEnabled(pl, curCfg, want); err != nil {
				return 1, err
			}
		}
	}

	curCfg := p.config()
	var changedNames []string
	for _, pl := range found {
		nowEnabled := reg.Enabled(pl, curCfg)
		if nowEnabled != initialEnabled[pl.Name] {
			state := "off"
			if nowEnabled {
				state = "on"
			}
			changedNames = append(changedNames, fmt.Sprintf("%s=%s", pl.Name, state))
		}
	}
	if len(changedNames) > 0 {
		if err := p.Changed(ctx, "toggled "+strings.Join(changedNames, ", ")); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func (p *PluginsExtension) runToggleSubcommand(ctx context.Context, name string, wantEnabled bool) (int, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return 1, errors.New("Plugin-Name erforderlich")
	}
	reg := p.plugins()
	cfg := p.config()
	found := reg.Found(p.currentCwd())
	var target *core.Plugin
	for i := range found {
		if found[i].Name == trimmed {
			target = &found[i]
			break
		}
	}
	if target == nil {
		return 1, fmt.Errorf("Plugin %q nicht gefunden", trimmed)
	}

	prevEnabled := reg.Enabled(*target, cfg)
	if err := p.setPluginEnabled(*target, cfg, wantEnabled); err != nil {
		return 1, err
	}

	state := "off"
	if wantEnabled {
		state = "on"
	}
	p.ui().Write(fmt.Sprintf("%s: %s\n", core.SanitizeTerminalText(target.Name), state), core.WriteOptions{})
	if prevEnabled != wantEnabled {
		if err := p.Changed(ctx, fmt.Sprintf("%s %s", target.Name, state)); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func (p *PluginsExtension) runCheckSubcommand(ctx context.Context, source string) (int, error) {
	nodes, err := p.Scan(ctx, source)
	if err != nil {
		return 1, err
	}
	ui := p.ui()
	if rep := p.Report(nodes); rep != "" {
		ui.Write(rep, core.WriteOptions{})
	}
	for _, n := range nodes {
		if n.Err != nil {
			return 1, n.Err
		}
	}
	return 0, nil
}

func (p *PluginsExtension) downloadPlugin(ctx context.Context, src PluginSource, destDir string) (string, error) {
	res, err := p.hooks().InvokeContext(ctx, "plugins.download", func(_ context.Context, _ *core.Call) (any, error) {
		return "", fmt.Errorf("kein Downloader für Plugin-Quelle %q registriert", src.Kind)
	}, src, destDir)
	if err != nil {
		return "", err
	}
	rev, _ := res.(string)
	return strings.TrimSpace(rev), nil
}

func writeInstallInfo(dir string, info InstallInfo) error {
	encoded, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	tmp, err := os.CreateTemp(dir, ".install-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, ".install.json")); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readInstallInfo(dir string) (InstallInfo, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ".install.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return InstallInfo{}, false, nil
		}
		return InstallInfo{}, false, err
	}
	var info InstallInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return InstallInfo{}, false, err
	}
	return info, true, nil
}

func (p *PluginsExtension) runInstallSubcommand(ctx context.Context, args []string) (int, error) {
	yes := false
	var sources []string
	for _, a := range args {
		trimmed := strings.TrimSpace(a)
		if trimmed == "-y" || trimmed == "--yes" {
			yes = true
			continue
		}
		if trimmed != "" {
			sources = append(sources, trimmed)
		}
	}
	if len(sources) != 1 {
		return 1, errors.New("Verwendung: /plugins install [-y] <source>")
	}

	nodes, err := p.Scan(ctx, sources[0])
	if err != nil {
		return 1, err
	}
	ui := p.ui()
	if rep := p.Report(nodes); rep != "" {
		ui.Write(rep, core.WriteOptions{})
	}
	if len(nodes) == 0 {
		return 1, errors.New("keine Plugin-Daten gefunden")
	}
	if nodes[0].Err != nil {
		return 1, nodes[0].Err
	}

	seenInstall := make(map[string]bool)
	var toInstall []ScanNode
	for _, n := range nodes {
		if n.Installed || n.Err != nil || n.Cycle {
			continue
		}
		if seenInstall[n.Source.Name] {
			continue
		}
		seenInstall[n.Source.Name] = true
		toInstall = append(toInstall, n)
	}
	if len(toInstall) == 0 {
		ui.Write("Bereits installiert.\n", core.WriteOptions{})
		return 0, nil
	}

	ui.Write("CAUTION: Plugins erweitern Konfiguration, Prompts und Skills. Nur vertrauenswürdige Quellen installieren.\n", core.WriteOptions{Color: "warning"})

	if !yes {
		if !asking(ctx, p.hooks(), ui) {
			return 1, errors.New("Installation abgebrochen: im Non-TTY-Modus ist -y erforderlich")
		}
		names := make([]string, len(toInstall))
		for i, n := range toInstall {
			names[i] = n.Source.Name
		}
		box := NewBox()
		box.Label = fmt.Sprintf("Install %s?", strings.Join(names, ", "))
		box.Note = "CAUTION: Only install plugins from trusted sources"
		box.Choices = []Choice{
			{Value: "cancel", Label: "no", Description: "Cancel installation", Current: true},
			{Value: "install", Label: "yes", Description: "Download and install plugin(s)"},
		}
		chosen, cancelled, dlgErr := runDialog(ctx, p.hooks(), ui, box)
		if dlgErr != nil {
			return 1, dlgErr
		}
		if cancelled {
			return 0, nil
		}
		switch strings.ToLower(strings.TrimSpace(chosen)) {
		case "install", "yes", "y":
		default:
			return 0, nil
		}
	}

	globalPluginsDir := filepath.Join(core.Personal("/"), "plugins")
	var installedNames []string
	for _, n := range toInstall {
		destDir := filepath.Join(globalPluginsDir, n.Source.Author, n.Source.Repo)
		rev, dlErr := p.downloadPlugin(ctx, n.Source, destDir)
		if dlErr != nil {
			return 1, dlErr
		}
		if err := writeInstallInfo(destDir, InstallInfo{
			Source:   n.Source.Canonical(),
			Revision: rev,
		}); err != nil {
			return 1, err
		}
		installedNames = append(installedNames, n.Source.Name)
		ui.Write(fmt.Sprintf("Installed %s (%s)\n", core.SanitizeTerminalText(n.Source.Name), core.SanitizeTerminalText(rev)), core.WriteOptions{})
	}

	if err := p.Changed(ctx, "installed "+strings.Join(installedNames, ", ")); err != nil {
		return 1, err
	}
	return 0, nil
}

func swapDirAtomic(stageDir, targetDir string) error {
	parent := filepath.Dir(targetDir)
	backupDir := filepath.Join(parent, ".backup-"+filepath.Base(targetDir))
	_ = os.RemoveAll(backupDir)

	if _, err := os.Stat(targetDir); err == nil {
		if err := os.Rename(targetDir, backupDir); err != nil {
			return err
		}
		if err := os.Rename(stageDir, targetDir); err != nil {
			_ = os.Rename(backupDir, targetDir)
			return err
		}
		_ = os.RemoveAll(backupDir)
		return nil
	}
	return os.Rename(stageDir, targetDir)
}

func (p *PluginsExtension) runUpdateSubcommand(ctx context.Context, name string) (int, error) {
	ui := p.ui()
	found := p.plugins().Found(p.currentCwd())

	type candidate struct {
		plugin core.Plugin
		info   InstallInfo
	}
	var targets []candidate

	if strings.TrimSpace(name) != "" {
		trimmed := strings.TrimSpace(name)
		var matched *core.Plugin
		for i := range found {
			if found[i].Name == trimmed {
				matched = &found[i]
				break
			}
		}
		if matched == nil {
			return 1, fmt.Errorf("Plugin %q nicht gefunden", trimmed)
		}
		if matched.Path == "" {
			return 1, fmt.Errorf("Bundled-Plugin %q hat keine .install.json und kann nicht aktualisiert werden", trimmed)
		}
		info, ok, err := readInstallInfo(matched.Path)
		if err != nil {
			return 1, err
		}
		if !ok {
			return 1, fmt.Errorf("Plugin %q hat keine .install.json", trimmed)
		}
		targets = append(targets, candidate{plugin: *matched, info: info})
	} else {
		for _, pl := range found {
			if pl.Path == "" {
				continue
			}
			info, ok, err := readInstallInfo(pl.Path)
			if err != nil || !ok {
				continue
			}
			targets = append(targets, candidate{plugin: pl, info: info})
		}
	}

	if len(targets) == 0 {
		ui.Write("Keine aktualisierbaren Plugins mit .install.json gefunden.\n", core.WriteOptions{})
		return 0, nil
	}

	var updatedNames []string
	for _, cand := range targets {
		src, err := ParsePluginSource(cand.info.Source)
		if err != nil {
			return 1, fmt.Errorf("ungültige Quelle in .install.json für %s: %w", cand.plugin.Name, err)
		}
		parent := filepath.Dir(cand.plugin.Path)
		stageParent, err := os.MkdirTemp(parent, ".update-*")
		if err != nil {
			return 1, err
		}
		stageTarget := filepath.Join(stageParent, "pkg")
		newRev, dlErr := p.downloadPlugin(ctx, src, stageTarget)
		if dlErr != nil {
			_ = os.RemoveAll(stageParent)
			return 1, dlErr
		}
		if newRev != "" && cand.info.Revision != "" && newRev == cand.info.Revision {
			_ = os.RemoveAll(stageParent)
			ui.Write(fmt.Sprintf("%s: aktuell (%s)\n", core.SanitizeTerminalText(cand.plugin.Name), core.SanitizeTerminalText(newRev)), core.WriteOptions{})
			continue
		}
		if err := writeInstallInfo(stageTarget, InstallInfo{
			Source:   src.Canonical(),
			Revision: newRev,
		}); err != nil {
			_ = os.RemoveAll(stageParent)
			return 1, err
		}
		if err := swapDirAtomic(stageTarget, cand.plugin.Path); err != nil {
			_ = os.RemoveAll(stageParent)
			return 1, err
		}
		_ = os.RemoveAll(stageParent)
		updatedNames = append(updatedNames, cand.plugin.Name)
		ui.Write(fmt.Sprintf("%s: aktualisiert (%s -> %s)\n",
			core.SanitizeTerminalText(cand.plugin.Name),
			core.SanitizeTerminalText(cand.info.Revision),
			core.SanitizeTerminalText(newRev),
		), core.WriteOptions{})
	}

	if len(updatedNames) > 0 {
		if err := p.Changed(ctx, "updated "+strings.Join(updatedNames, ", ")); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func (p *PluginsExtension) runRemoveSubcommand(ctx context.Context, name string) (int, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return 1, errors.New("Verwendung: /plugins remove <name>")
	}

	found := p.plugins().Found(p.currentCwd())
	for _, pl := range found {
		if pl.Name == trimmed && pl.Bundled {
			return 1, fmt.Errorf("Bundled-Plugin %q kann nicht gelöscht werden (nur deaktivierbar mit /plugins off %s)", trimmed, trimmed)
		}
	}

	if !validPluginNameRE.MatchString(trimmed) {
		return 1, fmt.Errorf("Plugin %q ist kein gültiges globales Disk-Plugin", trimmed)
	}

	globalPluginsDir := absCleanPath(filepath.Join(core.Personal("/"), "plugins"))
	targetDir := absCleanPath(filepath.Join(globalPluginsDir, filepath.FromSlash(trimmed)))
	rel, err := filepath.Rel(globalPluginsDir, targetDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return 1, fmt.Errorf("ungültiger Plugin-Pfad für %q", trimmed)
	}
	if !isExistingDir(targetDir) {
		return 1, fmt.Errorf("Plugin %q ist nicht im globalen Plugin-Ordner installiert", trimmed)
	}

	if err := os.RemoveAll(targetDir); err != nil {
		return 1, err
	}
	_ = os.Remove(filepath.Dir(targetDir))

	if cfg := p.config(); cfg != nil {
		if err := cfg.ForgetPath("plugins", trimmed); err != nil {
			return 1, err
		}
		globalRoot := core.Personal("/")
		if !isSamePath(cfg.Closest(), globalRoot) {
			if err := cfg.ForgetPathIn(globalRoot, "plugins", trimmed); err != nil {
				return 1, err
			}
		}
	}

	p.ui().Write(fmt.Sprintf("Removed %s\n", core.SanitizeTerminalText(trimmed)), core.WriteOptions{})
	if err := p.Changed(ctx, "removed "+trimmed); err != nil {
		return 1, err
	}
	return 0, nil
}

func (p *PluginsExtension) runPluginsCommand(ctx context.Context, args string) (int, error) {
	ctx = withGitHubTokenSession(ctx)
	defer clearGitHubTokenSession(ctx)

	fields := commandFieldArgs(ctx, args)
	if len(fields) == 0 {
		if asking(ctx, p.hooks(), p.ui()) {
			return p.runToggleDialog(ctx)
		}
		return p.runList()
	}

	sub := strings.ToLower(strings.TrimSpace(fields[0]))
	rest := fields[1:]
	switch sub {
	case "list":
		if len(rest) > 0 {
			return 1, errors.New("Verwendung: /plugins list")
		}
		return p.runList()
	case "on":
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /plugins on <name>")
		}
		return p.runToggleSubcommand(ctx, rest[0], true)
	case "off":
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /plugins off <name>")
		}
		return p.runToggleSubcommand(ctx, rest[0], false)
	case "check":
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /plugins check <source>")
		}
		return p.runCheckSubcommand(ctx, rest[0])
	case "install":
		return p.runInstallSubcommand(ctx, rest)
	case "update":
		if len(rest) > 1 {
			return 1, errors.New("Verwendung: /plugins update [<name>]")
		}
		target := ""
		if len(rest) == 1 {
			target = rest[0]
		}
		return p.runUpdateSubcommand(ctx, target)
	case "remove":
		if len(rest) != 1 {
			return 1, errors.New("Verwendung: /plugins remove <name>")
		}
		return p.runRemoveSubcommand(ctx, rest[0])
	default:
		return 1, errors.New("Verwendung: /plugins [list|on <name>|off <name>|check <source>|install [-y] <source>|update [<name>]|remove <name>]")
	}
}

func (p *PluginsExtension) pluginsCommand() core.Command {
	return core.Command{
		Name:        "plugins",
		Description: "Verwaltet Plugins (list, on, off, check, install, update, remove)",
		Aliases:     []string{"plugin"},
		Options: map[string]string{
			"list":    "Listet gefundene und konfigurierte Plugins auf",
			"on":      "Aktiviert ein Plugin (on <name>)",
			"off":     "Deaktiviert ein Plugin (off <name>)",
			"check":   "Prüft eine Plugin-Quelle und Abhängigkeiten (check <source>)",
			"install": "Installiert ein Plugin und Abhängigkeiten (install [-y] <source>)",
			"update":  "Aktualisiert installierte Plugins (update [<name>])",
			"remove":  "Entfernt ein global installiertes Plugin (remove <name>)",
		},
		Run: p.runPluginsCommand,
	}
}

// RegisterHooks registriert die Hooks der PluginsExtension.
func (p *PluginsExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("kernel.configure", -100, p.onKernelConfigure)
	hooks.After("kernel.start", 10, p.onKernelStart)
}

// RegisterCommands registriert /plugins (Alias /plugin) in cmds.
func (p *PluginsExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(p.pluginsCommand())
}

// Register registriert Hooks und Commands der PluginsExtension.
func (p *PluginsExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	p.RegisterHooks(hooks)
	p.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte plugins-Plugin für die PluginRegistry.
func (p *PluginsExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "plugins",
		Meta: core.PluginMeta{
			Description: "Plugin-Manager (/plugins, SemVer-Checks, Dependency-Scan, Installation)",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("kernel.configure", -100, p.onKernelConfigure)
			reg.After("kernel.start", 10, p.onKernelStart)
			reg.RegisterCommand(p.pluginsCommand())
		},
	}
}
