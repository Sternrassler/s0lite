package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sternrassler/s0lite/internal/core"
)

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
