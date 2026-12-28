package mcpplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
	"github.com/Sternrassler/s0lite/internal/terminal"
)

const (
	// PluginName ist der kanonische Plugin-Name für die MCP-/Code-Mode-Integration.
	PluginName = "s0lite/mcp"
	// EnvBridgeURL ist die Env-Variable für die lokale Loopback-Bridge-URL im Terminal.
	EnvBridgeURL = "S0LITE_BRIDGE_URL"
	// EnvBridgeToken ist die Env-Variable für das flüchtige Session-Token im Terminal.
	EnvBridgeToken = "S0LITE_BRIDGE_TOKEN"
	// EnvStitchMCPURL aktiviert optional den Google-Stitch-MCP-Endpunkt per Env.
	EnvStitchMCPURL = "S0LITE_STITCH_MCP_URL"
	// EnvStitchClientID ist die optionale Google-OAuth-Client-ID für den Stitch-MCP.
	EnvStitchClientID = "S0LITE_STITCH_CLIENT_ID"
	// EnvStitchClientSecret ist das optionale Google-OAuth-Client-Secret für den Stitch-MCP.
	EnvStitchClientSecret = "S0LITE_STITCH_CLIENT_SECRET"
)

// Extension verbindet auth.Manager, mcp.Manager, BridgeServer und s0lite-Hooks.
type Extension struct {
	Config        *core.Config
	Hooks         *core.HookRegistry
	Commands      *core.CommandRegistry
	UI            *core.UI
	Auth          *auth.Manager
	MCP           *mcpclient.Manager
	Bridge        *BridgeServer
	BrowserOpener func(url string) error

	loadMu          sync.Mutex
	cfgMu           sync.Mutex
	lastCwd         string
	lastTrusted     bool
	reserved        map[string]string
	reservedConfigs map[string]mcpclient.ServerConfig
}

var _ mcpclient.ServerReserver = (*Extension)(nil)

type mcpFileConfig struct {
	Servers []mcpclient.ServerConfig `json:"servers"`
}

// NewExtension erzeugt eine konfigurierte s0lite/mcp-Extension.
func NewExtension(cfg *core.Config, hooks *core.HookRegistry, cmds *core.CommandRegistry, ui *core.UI) *Extension {
	if hooks == nil {
		hooks = core.NewHookRegistry()
	}
	if cmds == nil {
		cmds = core.NewCommandRegistry()
	}
	baseDir := core.Home()
	if strings.TrimSpace(baseDir) == "" {
		if home, err := os.UserHomeDir(); err == nil {
			baseDir = filepath.Join(home, ".s0lite")
		}
	}
	store := auth.NewFileTokenStore(baseDir)
	authMgr := auth.NewManager(store)
	mcpMgr := mcpclient.NewManager(authMgr)
	bridge := NewBridgeServer(mcpMgr)

	ext := &Extension{
		Config:        cfg,
		Hooks:         hooks,
		Commands:      cmds,
		UI:            ui,
		Auth:          authMgr,
		MCP:           mcpMgr,
		Bridge:        bridge,
		BrowserOpener: defaultOpenBrowser,
	}
	ext.Bridge.EnsureFresh = ext.ensureFresh
	ext.Bridge.IsReserved = ext.IsReserved
	ext.Bridge.RecordUsage = func(server, tool string, ok bool, dur time.Duration) {
		if ext.Hooks != nil {
			_, _ = ext.Hooks.Invoke(core.HookStatsRecord, nil, "mcp", server+"/"+tool, ok, dur)
		}
	}
	ext.registerHooks()
	ext.registerCommands()
	return ext
}

// Start lädt konfigurierte MCP-Server und startet den Code-Mode-Loopback-Proxy.
func (e *Extension) Start() error {
	if e == nil {
		return nil
	}
	if err := e.LoadConfigs(); err != nil {
		return err
	}
	if e.Bridge != nil {
		if err := e.Bridge.Start(); err != nil {
			return err
		}
	}
	return nil
}

// Close beendet den Loopback-Proxy und alle aktiven MCP-Verbindungen.
func (e *Extension) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	var firstErr error
	if e.Bridge != nil {
		if err := e.Bridge.Close(ctx); err != nil {
			firstErr = err
		}
	}
	if e.MCP != nil {
		if err := e.MCP.CloseAll(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// LoadConfigs lädt MCP-Server aus ~/.s0lite/mcp.json, <cwd>/.s0lite/mcp.json (mit Trust-Prüfung)
// sowie optional aus S0LITE_STITCH_MCP_URL.
func (e *Extension) LoadConfigs() error {
	if e == nil || e.MCP == nil {
		return nil
	}
	e.loadMu.Lock()
	defer e.loadMu.Unlock()
	return e.loadConfigsLocked()
}

func (e *Extension) loadConfigsLocked() error {

	byName := make(map[string]mcpclient.ServerConfig)
	var order []string
	addCfg := func(srv mcpclient.ServerConfig, allowOverride bool) error {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			return errors.New("mcp: ServerConfig.Name fehlt")
		}
		if _, exists := byName[name]; !exists {
			order = append(order, name)
		} else if !allowOverride {
			return nil
		}
		byName[name] = srv
		return nil
	}

	if home := core.Home(); strings.TrimSpace(home) != "" {
		globalPath := filepath.Join(home, "mcp.json")
		list, err := readMCPFile(globalPath, false, true)
		if err != nil {
			return err
		}
		for _, srv := range list {
			if err := addCfg(srv, true); err != nil {
				return err
			}
		}
	}

	cwd := e.effectiveCwd()
	trusted := false
	if cwd != "" {
		var err error
		trusted, err = e.loadLocalMCPFile(cwd, addCfg)
		if err != nil {
			return err
		}
	}

	if stitchURL := e.envValue(EnvStitchMCPURL); stitchURL != "" {
		var oauthCfg *auth.OAuthConfig
		if clientID := e.envValue(EnvStitchClientID); clientID != "" {
			oauthCfg = &auth.OAuthConfig{
				ProviderID:   "stitch",
				AuthURL:      "https://accounts.google.com/o/oauth2/v2/auth",
				TokenURL:     "https://oauth2.googleapis.com/token",
				ClientID:     clientID,
				ClientSecret: e.envValue(EnvStitchClientSecret),
				Scopes:       []string{"openid", "email", "https://www.googleapis.com/auth/cloud-platform"},
				ExtraAuthParams: map[string]string{
					"access_type": "offline",
					"prompt":      "consent",
				},
			}
		}
		if err := addCfg(mcpclient.ServerConfig{
			Name:      "stitch",
			Transport: mcpclient.TransportHTTP,
			URL:       stitchURL,
			OAuth:     oauthCfg,
			Trusted:   true,
		}, true); err != nil {
			return err
		}
	}

	e.cfgMu.Lock()
	reservedCopy := make(map[string]bool, len(e.reserved))
	for k, v := range e.reserved {
		if v != "" {
			reservedCopy[k] = true
		}
	}
	e.cfgMu.Unlock()

	finalList := make([]mcpclient.ServerConfig, 0, len(order))
	reservedCfgs := make(map[string]mcpclient.ServerConfig, len(reservedCopy))
	for _, name := range order {
		if reservedCopy[name] {
			reservedCfgs[name] = byName[name]
			continue
		}
		finalList = append(finalList, byName[name])
	}
	if err := e.MCP.ReplaceAll(finalList); err != nil {
		return err
	}
	e.cfgMu.Lock()
	e.lastCwd = cwd
	e.lastTrusted = trusted
	e.reservedConfigs = reservedCfgs
	e.cfgMu.Unlock()
	return nil
}

func (e *Extension) envValue(key string) string {
	if e.Config != nil {
		if m := e.Config.Env(); m != nil {
			if v := strings.TrimSpace(m[key]); v != "" {
				return v
			}
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

func readMCPFile(path string, projectLocal, trusted bool) ([]mcpclient.ServerConfig, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mcp: %s konnte nicht gelesen werden: %w", path, err)
	}
	var parsed mcpFileConfig
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("mcp: %s ungültig: %w", path, err)
	}
	out := make([]mcpclient.ServerConfig, 0, len(parsed.Servers))
	for _, srv := range parsed.Servers {
		srv.ProjectLocal = projectLocal
		srv.Trusted = trusted
		out = append(out, srv)
	}
	return out, nil
}

func (e *Extension) registerHooks() {
	if e.Hooks == nil {
		return
	}
	e.Hooks.After(core.HookKernelConfigure, 0, func(_ *core.Call) error {
		return e.LoadConfigs()
	})
	e.Hooks.After(core.HookAgentSections, 0, e.onAgentSections)
	e.Hooks.Before(core.HookTerminalSpawn, 0, func(call *core.Call) error {
		if call == nil || len(call.Args) == 0 || e.Bridge == nil {
			return nil
		}
		cfg, ok := call.Args[0].(*terminal.SpawnConfig)
		if !ok || cfg == nil {
			return nil
		}
		url := e.Bridge.BaseURL()
		tok := e.Bridge.Token()
		if url == "" || tok == "" {
			return nil
		}
		cfg.Env = setEnvVar(cfg.Env, EnvBridgeURL, url)
		cfg.Env = setEnvVar(cfg.Env, EnvBridgeToken, tok)
		return nil
	})
}

func (e *Extension) onAgentSections(call *core.Call) error {
	if call == nil || len(call.Args) == 0 || e.MCP == nil {
		return nil
	}
	dst, ok := call.Args[0].(*[]agent.Section)
	if !ok || dst == nil {
		return nil
	}
	if err := e.ensureFresh(); err != nil {
		return nil
	}
	list := e.MCP.ListServers()
	if len(list) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("MCP servers are accessed in Code-Mode via the terminal tool (NOT as direct tool schemas).\n")
	b.WriteString("Use $S0LITE_BRIDGE_URL with Authorization: Bearer $S0LITE_BRIDGE_TOKEN:\n")
	b.WriteString("- List tools: curl -sS -H \"Authorization: Bearer $S0LITE_BRIDGE_TOKEN\" \"$S0LITE_BRIDGE_URL/mcp/servers/<server>/tools\"\n")
	b.WriteString("- Call tool:  curl -sS -X POST -H \"Authorization: Bearer $S0LITE_BRIDGE_TOKEN\" -H \"Content-Type: application/json\" -d '{\"name\":\"<tool>\",\"arguments\":{}}' \"$S0LITE_BRIDGE_URL/mcp/servers/<server>/call\"\n")
	var trustedNames []string
	untrustedCount := 0
	for _, s := range list {
		if s.ProjectLocal && !s.Trusted {
			untrustedCount++
			continue
		}
		trustedNames = append(trustedNames, sanitizePromptToken(s.Name))
	}
	if len(trustedNames) > 0 {
		b.WriteString("Configured servers: ")
		b.WriteString(strings.Join(trustedNames, ", "))
	}
	if untrustedCount > 0 {
		if len(trustedNames) > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "Untrusted project-local servers: %d (/trust required)", untrustedCount)
	}
	text := b.String()
	*dst = append(*dst, agent.Section{
		Name:  "mcp",
		Text:  text,
		Order: 0,
	})
	return nil
}

func sanitizePromptToken(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func (e *Extension) registerCommands() {
	if e.Commands == nil {
		return
	}
	e.Commands.Register(core.Command{
		Name:        "mcp",
		Description: "MCP-Server und OAuth-Status verwalten (servers|tools <server>|login <server>|logout <server>|status)",
		Run: func(ctx context.Context, args string) (int, error) {
			return e.runCommand(ctx, args)
		},
	})
}

func (e *Extension) ensureFresh() error {
	if e == nil || e.MCP == nil {
		return nil
	}
	e.loadMu.Lock()
	defer e.loadMu.Unlock()

	cwd := e.effectiveCwd()
	trusted := false
	if cwd != "" {
		trustedPtr, trustErr := core.Trust(cwd)
		trusted = trustErr == nil && trustedPtr != nil && *trustedPtr
	}
	e.cfgMu.Lock()
	changed := cwd != e.lastCwd || trusted != e.lastTrusted
	e.cfgMu.Unlock()
	if changed {
		return e.loadConfigsLocked()
	}
	return nil
}

func (e *Extension) loadLocalMCPFile(cwd string, addCfg func(mcpclient.ServerConfig, bool) error) (bool, error) {
	localPath := filepath.Join(cwd, ".s0lite", "mcp.json")
	trustedPtr, trustErr := core.Trust(cwd)
	trusted := trustErr == nil && trustedPtr != nil && *trustedPtr
	list, err := readMCPFile(localPath, true, trusted)
	if err != nil {
		if trusted {
			return trusted, err
		}
		// Untrusted Projektdatei darf Start und globale Server nicht blockieren.
		e.writeLine(fmt.Sprintf("Warnung: untrusted %s ignoriert: %v", localPath, err))
		return trusted, nil
	}
	for _, srv := range list {
		if !trusted {
			if err := srv.Validate(); err != nil {
				e.writeLine(fmt.Sprintf("Warnung: ungültiger untrusted MCP-Eintrag ignoriert: %v", err))
				continue
			}
		}
		if err := addCfg(srv, trusted); err != nil && trusted {
			return trusted, err
		}
	}
	return trusted, nil
}

func (e *Extension) effectiveCwd() string {
	cwd := ""
	if e.Config != nil {
		cwd = strings.TrimSpace(e.Config.Cwd)
	}
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	return cwd
}

func (e *Extension) runCommand(ctx context.Context, args string) (int, error) {
	if err := e.ensureFresh(); err != nil {
		return 1, err
	}
	fields := strings.Fields(strings.TrimSpace(args))
	sub := "status"
	if len(fields) > 0 {
		sub = fields[0]
	}

	switch sub {
	case "status":
		url := ""
		if e.Bridge != nil {
			url = e.Bridge.BaseURL()
		}
		servers := 0
		if e.MCP != nil {
			servers = len(e.MCP.ListServers())
		}
		e.writeLine(fmt.Sprintf("MCP-Bridge: %s | Server: %d", nonEmptyOr(url, "inaktiv"), servers))
		return 0, nil

	case "servers":
		var list []mcpclient.ServerConfig
		if e.MCP != nil {
			list = e.MCP.ListServers()
		}
		reserved := e.reservedEntries()
		if len(list) == 0 && len(reserved) == 0 {
			e.writeLine("Keine MCP-Server konfiguriert.")
			return 0, nil
		}
		seen := make(map[string]bool, len(list))
		for _, s := range list {
			seen[s.Name] = true
			trustLabel := "trusted"
			if s.ProjectLocal && !s.Trusted {
				trustLabel = "untrusted (/trust erforderlich)"
			}
			e.writeLine(fmt.Sprintf("- %s (%s, %s)", s.Name, s.Transport, trustLabel))
		}
		for _, r := range reserved {
			if seen[r.name] {
				continue
			}
			label := "reserved"
			if r.owner != "" && r.owner != "reserved" {
				label = "reserved: " + r.owner
			}
			if scfg, ok, _ := e.ResolveReservedServer(r.name); ok && scfg.Transport != "" {
				e.writeLine(fmt.Sprintf("- %s (%s, %s)", r.name, scfg.Transport, label))
			} else {
				e.writeLine(fmt.Sprintf("- %s (%s)", r.name, label))
			}
		}
		return 0, nil

	case "tools":
		if len(fields) < 2 {
			return 1, errors.New("Verwendung: /mcp tools <server>")
		}
		tools, err := e.MCP.ListTools(ctx, fields[1])
		if err != nil {
			return 1, err
		}
		for _, t := range tools {
			e.writeLine(fmt.Sprintf("- %s: %s", t.Name, t.Description))
		}
		return 0, nil

	case "login":
		if len(fields) < 2 {
			return 1, errors.New("Verwendung: /mcp login <server>")
		}
		srv, ok := e.MCP.GetConfig(fields[1])
		if !ok {
			return 1, fmt.Errorf("mcp: unbekannter Server %q", fields[1])
		}
		if srv.ProjectLocal && !srv.Trusted {
			return 1, mcpclient.ErrUntrustedServer
		}
		if srv.OAuth == nil {
			return 1, fmt.Errorf("mcp: Server %q hat keine OAuth-Konfiguration", fields[1])
		}
		if _, err := e.Auth.StartLoopbackLogin(ctx, *srv.OAuth, e.BrowserOpener); err != nil {
			return 1, err
		}
		e.writeLine(fmt.Sprintf("OAuth-Anmeldung für %s erfolgreich.", fields[1]))
		return 0, nil

	case "logout":
		if len(fields) < 2 {
			return 1, errors.New("Verwendung: /mcp logout <server>")
		}
		srv, ok := e.MCP.GetConfig(fields[1])
		if !ok {
			return 1, fmt.Errorf("mcp: unbekannter Server %q", fields[1])
		}
		if srv.ProjectLocal && !srv.Trusted {
			return 1, mcpclient.ErrUntrustedServer
		}
		if srv.OAuth == nil {
			return 1, fmt.Errorf("mcp: Server %q hat keine OAuth-Konfiguration", fields[1])
		}
		if err := e.Auth.Store.Delete(ctx, srv.OAuth.ProviderID); err != nil {
			return 1, err
		}
		e.writeLine(fmt.Sprintf("OAuth-Tokens für %s gelöscht.", fields[1]))
		return 0, nil

	default:
		return 1, fmt.Errorf("unbekannter /mcp-Unterbefehl %q (erlaubt: status, servers, tools, login, logout)", sub)
	}
}

func (e *Extension) writeLine(msg string) {
	if e.UI != nil {
		e.UI.Write(msg+"\n", core.WriteOptions{})
	}
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func defaultOpenBrowser(targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(context.Background(), "open", targetURL)
	case "windows":
		cmd = exec.CommandContext(context.Background(), "rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.CommandContext(context.Background(), "xdg-open", targetURL)
	}
	return cmd.Start()
}

type reservedEntry struct {
	name  string
	owner string
}

func (e *Extension) reservedEntries() []reservedEntry {
	if e == nil {
		return nil
	}
	e.cfgMu.Lock()
	defer e.cfgMu.Unlock()
	if len(e.reserved) == 0 {
		return nil
	}
	out := make([]reservedEntry, 0, len(e.reserved))
	for name, owner := range e.reserved {
		if owner != "" {
			out = append(out, reservedEntry{name: name, owner: owner})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// ReserveServer schließt einen Servernamen aus dem generischen MCP-Lifecycle und
// der Code-Mode-Bridge aus, sodass er exklusiv von einem Spezial-Plugin (z. B. memory)
// verwaltet werden kann.
func (e *Extension) ReserveServer(name string) {
	e.ReserveServerFor(name, "reserved")
}

// ReserveServerFor schließt einen Servernamen für einen benannten Eigentümer (z. B. "memory")
// aus dem generischen MCP-Lifecycle aus und macht die Zuordnung in /mcp servers sichtbar.
func (e *Extension) ReserveServerFor(name, owner string) {
	if e == nil {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	owner = strings.TrimSpace(owner)
	if owner == "" {
		owner = "reserved"
	}
	e.cfgMu.Lock()
	if e.reserved == nil {
		e.reserved = make(map[string]string)
	}
	e.reserved[name] = owner
	e.cfgMu.Unlock()
}

// IsReserved meldet, ob name für ein Spezial-Plugin reserviert ist.
func (e *Extension) IsReserved(name string) bool {
	if e == nil {
		return false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	e.cfgMu.Lock()
	defer e.cfgMu.Unlock()
	return e.reserved[name] != ""
}

// ResolveReservedServer liefert die zuletzt aufgelöste ServerConfig eines reservierten
// Servernamens (inkl. ProjectLocal und Trusted) ohne generische Registrierung.
func (e *Extension) ResolveReservedServer(name string) (mcpclient.ServerConfig, bool, error) {
	if e == nil {
		return mcpclient.ServerConfig{}, false, nil
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return mcpclient.ServerConfig{}, false, nil
	}
	if err := e.ensureFresh(); err != nil {
		return mcpclient.ServerConfig{}, false, err
	}
	e.cfgMu.Lock()
	defer e.cfgMu.Unlock()
	cfg, ok := e.reservedConfigs[name]
	return cfg, ok, nil
}
