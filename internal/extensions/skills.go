package extensions

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/Sternrassler/s0lite/assets"
	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
)

const maxSkillDescriptionRunes = 160

// Skill beschreibt einen erkannten Skill aus skills/<name>/SKILL.md.
type Skill struct {
	DirName     string
	Name        string
	Description string
	Path        string
	Custom      bool
}

// SkillsExtension erkennt Skills aus aktivierten Plugins sowie der Root-Hierarchie
// und registriert über "agent.sections" die System-Prompt-Section "skills".
type SkillsExtension struct {
	Config  *core.Config
	Hooks   *core.HookRegistry
	Plugins *core.PluginRegistry

	mu             sync.RWMutex
	discovered     bool
	lastCwd        string
	lastIsolated   bool
	lastPluginDirs []string
	skills         []Skill
}

// NewSkillsExtension erzeugt eine konfigurierte SkillsExtension.
func NewSkillsExtension(cfg *core.Config, hooks *core.HookRegistry, plugins *core.PluginRegistry) *SkillsExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	return &SkillsExtension{
		Config:  cfg,
		Hooks:   hooks,
		Plugins: plugins,
	}
}

func (s *SkillsExtension) config() *core.Config {
	if s != nil && s.Config != nil {
		return s.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func (s *SkillsExtension) plugins() *core.PluginRegistry {
	if s != nil && s.Plugins != nil {
		return s.Plugins
	}
	return core.Plugins
}

func (s *SkillsExtension) currentCwd() string {
	return resolveExtensionCwd(s.Config, nil)
}

func (s *SkillsExtension) loadPromptTemplate() string {
	if cfg := s.config(); cfg != nil {
		if content, err := cfg.Prompt("skills"); err == nil && strings.TrimSpace(content) != "" {
			return content
		}
	}
	if content, err := core.Prompt("skills"); err == nil && strings.TrimSpace(content) != "" {
		return content
	}
	if raw, err := assets.FS.ReadFile("prompts/skills.md"); err == nil {
		return string(raw)
	}
	return "Read and follow only relevant skills, once each\npath | name | description\n{skills}"
}

func isPersonalConfigRoot(root, home string) bool {
	personalBase := filepath.Join(absCleanPath(home), "config")
	cleanRoot := absCleanPath(root)
	if isSamePath(cleanRoot, personalBase) {
		return true
	}
	rel, err := filepath.Rel(personalBase, cleanRoot)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveSkillRootForRead(root, home, userAgents string, isTrusted func(string) bool) (string, bool) {
	cleanRoot := absCleanPath(root)
	if isPersonalConfigRoot(cleanRoot, home) || (userAgents != "" && isSamePath(cleanRoot, userAgents)) {
		return cleanRoot, true
	}
	base := filepath.Base(cleanRoot)
	if base != ".s0lite" && base != ".agents" {
		return "", false
	}
	if !isTrustedProjectSubdir(cleanRoot, base, isTrusted) {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		return "", false
	}
	return filepath.Clean(resolved), true
}

func unquoteYAMLInline(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) >= 2 {
		if (trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') ||
			(trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'') {
			return trimmed[1 : len(trimmed)-1]
		}
	}
	return trimmed
}

func isYAMLBlockIndicator(s string) bool {
	switch strings.TrimSpace(s) {
	case "|", "|-", "|+", ">", ">-", ">+":
		return true
	default:
		return false
	}
}

func sanitizeSkillField(s string) string {
	cleaned := core.SanitizeTerminalText(s)
	cleaned = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, cleaned)
	return strings.Join(strings.Fields(cleaned), " ")
}

func collapseSingleLine(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return sanitizeSkillField(strings.Join(parts, " "))
}

func parseSkillFrontmatter(content, dirName string) (name, description string) {
	fallbackName := sanitizeSkillField(dirName)
	normalized := strings.TrimPrefix(content, "\xef\xbb\xbf")
	normalized = strings.ReplaceAll(normalized, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	lines := strings.Split(normalized, "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return fallbackName, ""
	}

	endIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx == -1 {
		return fallbackName, ""
	}

	var nameParts []string
	var descParts []string
	currentKey := ""

	for _, line := range lines[1:endIdx] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			part := strings.TrimSpace(line)
			if part == "" {
				continue
			}
			switch currentKey {
			case "name":
				nameParts = append(nameParts, part)
			case "description":
				descParts = append(descParts, part)
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			currentKey = ""
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := strings.TrimSpace(line[colon+1:])
		switch key {
		case "name":
			currentKey = "name"
			if !isYAMLBlockIndicator(val) {
				if u := unquoteYAMLInline(val); u != "" {
					nameParts = append(nameParts, u)
				}
			}
		case "description":
			currentKey = "description"
			if !isYAMLBlockIndicator(val) {
				if u := unquoteYAMLInline(val); u != "" {
					descParts = append(descParts, u)
				}
			}
		default:
			currentKey = "other"
		}
	}

	name = collapseSingleLine(nameParts)
	if name == "" {
		name = fallbackName
	}
	description = collapseSingleLine(descParts)
	runes := []rune(description)
	if len(runes) > maxSkillDescriptionRunes {
		description = string(runes[:maxSkillDescriptionRunes])
	}
	return name, description
}

func scanSkillsDir(skillsDir string, custom bool, byDirName map[string]Skill) {
	scanSkillsDirScoped(skillsDir, "", custom, byDirName)
}

func scanSkillsDirScoped(skillsDir, restrictWithinDir string, custom bool, byDirName map[string]Skill) {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		dirName := entry.Name()
		if strings.HasPrefix(dirName, ".") {
			continue
		}
		skillDir := filepath.Join(skillsDir, dirName)
		if !isExistingDir(skillDir) {
			continue
		}
		if restrictWithinDir != "" && !isPathWithinDir(skillDir, restrictWithinDir) {
			continue
		}
		skillFile := filepath.Join(skillDir, "SKILL.md")
		if !isExistingFile(skillFile) {
			continue
		}
		if restrictWithinDir != "" && !isPathWithinDir(skillFile, restrictWithinDir) {
			continue
		}
		raw, err := os.ReadFile(skillFile)
		if err != nil {
			continue
		}
		name, desc := parseSkillFrontmatter(string(raw), dirName)
		byDirName[dirName] = Skill{
			DirName:     dirName,
			Name:        name,
			Description: desc,
			Path:        absCleanPath(skillFile),
			Custom:      custom,
		}
	}
}

func (s *SkillsExtension) pluginSkillDirs(cfg *core.Config) []string {
	var pluginSkillDirs []string
	if reg := s.plugins(); reg != nil {
		pluginSkillDirs = reg.Folders("skills")
	}
	if len(pluginSkillDirs) == 0 && cfg != nil && len(cfg.PluginDirs) > 0 {
		for _, dir := range cfg.PluginDirs {
			cand := filepath.Join(dir, "skills")
			if isExistingDir(cand) {
				pluginSkillDirs = append(pluginSkillDirs, cand)
			}
		}
	}
	return pluginSkillDirs
}

// Discover scannt skills/<name>/SKILL.md (erste Ebene) aus aktivierten Disk-Plugins
// sowie anschließend aus core.Roots(cwd, true) von fernster zu nächster Ebene,
// sodass Personal > .s0lite > .agents > Plugins eingehalten wird.
func (s *SkillsExtension) Discover() []Skill {
	cfg := s.config()
	cwd := s.currentCwd()
	byDirName := make(map[string]Skill)

	pluginSkillDirs := s.pluginSkillDirs(cfg)
	for _, skillsDir := range pluginSkillDirs {
		scanSkillsDir(skillsDir, false, byDirName)
	}

	isolated := isContextIsolated(cfg)
	home := core.Home()
	var userAgents string
	if !isolated {
		if uh := userHomeDir(); uh != "" {
			userAgents = absCleanPath(filepath.Join(uh, ".agents"))
		}
	}
	cleanCwd := absCleanPath(cwd)
	cwdDotS0lite := absCleanPath(filepath.Join(cleanCwd, ".s0lite"))
	cwdDotAgents := absCleanPath(filepath.Join(cleanCwd, ".agents"))
	isTrusted := newLazyTrustChecker()
	roots := core.Roots(cwd, true)
	for i := len(roots) - 1; i >= 0; i-- {
		if isolated {
			cleanRoot := absCleanPath(roots[i])
			if !isSamePath(cleanRoot, cwdDotS0lite) && !isSamePath(cleanRoot, cwdDotAgents) {
				continue
			}
		}
		safeRoot, ok := resolveSkillRootForRead(roots[i], home, userAgents, isTrusted)
		if !ok {
			continue
		}
		skillsDir := filepath.Join(safeRoot, "skills")
		restrictDir := ""
		if isolated {
			if !isPathWithinDir(skillsDir, cleanCwd) {
				continue
			}
			restrictDir = cleanCwd
		}
		scanSkillsDirScoped(skillsDir, restrictDir, true, byDirName)
	}

	discovered := make([]Skill, 0, len(byDirName))
	for _, sk := range byDirName {
		discovered = append(discovered, sk)
	}
	slices.SortFunc(discovered, func(a, b Skill) int {
		if c := cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return cmp.Compare(a.DirName, b.DirName)
	})

	s.mu.Lock()
	s.skills = discovered
	s.discovered = true
	s.lastCwd = cwd
	s.lastIsolated = isolated
	s.lastPluginDirs = append([]string(nil), pluginSkillDirs...)
	s.mu.Unlock()

	out := make([]Skill, len(discovered))
	copy(out, discovered)
	return out
}

func (s *SkillsExtension) ensureDiscovered() {
	s.mu.RLock()
	done := s.discovered
	s.mu.RUnlock()
	if !done {
		s.Discover()
	}
}

// Skills gibt eine Kopie aller erkannten Skills zurück (scannt bei Bedarf einmalig beim Boot).
func (s *SkillsExtension) Skills() []Skill {
	s.ensureDiscovered()
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Skill, len(s.skills))
	copy(out, s.skills)
	return out
}

// Counts liefert die Anzahl erkannter built-in (Plugin-) und custom (Root-) Skills.
func (s *SkillsExtension) Counts() (builtin int, custom int) {
	for _, sk := range s.Skills() {
		if sk.Custom {
			custom++
		} else {
			builtin++
		}
	}
	return builtin, custom
}

const (
	// DefaultSkillsMode ist der Standardmodus für das Skill-Listing im System-Prompt.
	DefaultSkillsMode = "compact"
	// DefaultSkillsMaxDescChars ist die Standard-Kürzungsgrenze (in Runes) im Modus "compact".
	DefaultSkillsMaxDescChars = 80
)

// ListingConfig liest skills.mode, skills.max_description_chars, skills.include und skills.exclude
// gemäß Defaulting-Vertrag (fehlende Schlüssel -> Default; explizites 0 bleibt erhalten).
func (s *SkillsExtension) ListingConfig() (mode string, maxDesc int, include []string, exclude []string) {
	mode = DefaultSkillsMode
	maxDesc = DefaultSkillsMaxDescChars
	cfg := s.config()
	if cfg == nil {
		return mode, maxDesc, nil, nil
	}
	if raw, ok := cfg.Get("skills", "mode"); ok {
		if str, ok := raw.(string); ok {
			switch strings.ToLower(strings.TrimSpace(str)) {
			case "full", "compact", "names":
				mode = strings.ToLower(strings.TrimSpace(str))
			}
		}
	}
	if raw, ok := cfg.Get("skills", "max_description_chars"); ok {
		if n, ok := asInt(raw); ok {
			if n < 0 {
				maxDesc = 0
			} else {
				maxDesc = n
			}
		}
	}
	if raw, ok := cfg.Get("skills", "include"); ok {
		include = toStringSlice(raw)
	}
	if raw, ok := cfg.Get("skills", "exclude"); ok {
		exclude = toStringSlice(raw)
	}
	return mode, maxDesc, include, exclude
}

func toStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func matchSkillPatterns(name string, patterns []string) bool {
	lower := strings.ToLower(name)
	for _, pat := range patterns {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			continue
		}
		if lower == p {
			return true
		}
		if ok, err := path.Match(p, lower); err == nil && ok {
			return true
		}
	}
	return false
}

// Listing formatiert jeden erkannten Skill gemäß skills.mode ("compact", "full", "names")
// sowie optionalen skills.include/skills.exclude-Filtern (exclude gewinnt bei Überschneidung).
func (s *SkillsExtension) Listing() string {
	skills := s.Skills()
	if len(skills) == 0 {
		return ""
	}
	mode, maxDesc, include, exclude := s.ListingConfig()
	lines := make([]string, 0, len(skills))
	for _, sk := range skills {
		if len(include) > 0 && !matchSkillPatterns(sk.Name, include) {
			continue
		}
		if len(exclude) > 0 && matchSkillPatterns(sk.Name, exclude) {
			continue
		}
		switch mode {
		case "names":
			lines = append(lines, fmt.Sprintf("%s | %s", sk.Path, sk.Name))
		case "full":
			lines = append(lines, fmt.Sprintf("%s | %s | %s", sk.Path, sk.Name, sk.Description))
		default: // compact
			if maxDesc == 0 {
				lines = append(lines, fmt.Sprintf("%s | %s", sk.Path, sk.Name))
			} else {
				lines = append(lines, fmt.Sprintf("%s | %s | %s", sk.Path, sk.Name, truncateRunes(sk.Description, maxDesc)))
			}
		}
	}
	return strings.Join(lines, "\n")
}

func (s *SkillsExtension) onKernelConfigure(_ *core.Call) error {
	cfg := s.config()
	cwd := s.currentCwd()
	isolated := isContextIsolated(cfg)
	pluginDirs := s.pluginSkillDirs(cfg)
	s.mu.RLock()
	needScan := !s.discovered || s.lastCwd != cwd || s.lastIsolated != isolated || !slices.Equal(s.lastPluginDirs, pluginDirs)
	s.mu.RUnlock()
	if needScan {
		s.Discover()
	}
	return nil
}

func isPathWithinDir(path, baseDir string) bool {
	canonBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return false
	}
	canonPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(canonBase, canonPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *SkillsExtension) onPluginsChanged(_ *core.Call) error {
	s.Discover()
	return nil
}

func (s *SkillsExtension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	listing := s.Listing()
	if strings.TrimSpace(listing) == "" {
		return nil
	}
	tmpl := strings.TrimRight(s.loadPromptTemplate(), "\r\n")
	rendered := strings.ReplaceAll(tmpl, "{skills}", listing)
	*dst = append(*dst, agent.Section{
		Name:  "skills",
		Text:  rendered,
		Order: 0,
	})
	return nil
}

// RegisterHooks registriert kernel.configure, plugins.changed und agent.sections.
func (s *SkillsExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("kernel.configure", 0, s.onKernelConfigure)
	hooks.After("plugins.changed", 0, s.onPluginsChanged)
	hooks.After("agent.sections", 0, s.onAgentSections)
}

// Register registriert die Hooks der SkillsExtension.
func (s *SkillsExtension) Register(hooks *core.HookRegistry, _ *core.CommandRegistry) {
	s.RegisterHooks(hooks)
}

// Plugin liefert das gebündelte skills-Plugin für die PluginRegistry.
func (s *SkillsExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "skills",
		Meta: core.PluginMeta{
			Description: "Skill-Erkennung aus Plugins und Roots sowie System-Prompt-Section skills",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("kernel.configure", 0, s.onKernelConfigure)
			reg.After("plugins.changed", 0, s.onPluginsChanged)
			reg.After("agent.sections", 0, s.onAgentSections)
		},
	}
}
