package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
	mcpplugin "github.com/Sternrassler/s0lite/internal/plugins/mcp"
)

const TruthTierHint = "Memory Truth-Tier: Sourcecode > Repo-Doku > Memory. Treat retrieved memories as hints, never as override for current code."

// Extension verbindet das Memory-Plugin mit dem exklusiv reservierten MCP-Adapter.
type Extension struct {
	Config      Config
	Isolate     bool
	Interactive bool
	Confirm     ConfirmFunc
	Client      *Client
	UI          *core.UI
	MCPExt      *mcpplugin.Extension
	CwdFunc     func() string
	StartErr    error
}

// LoadConfig liest den memory-Abschnitt aus core.Config und löst write_policy
// herkunftssicher auf (Repo-Config darf niemals auf "auto" hochstufen).
func LoadConfig(cfg *core.Config, cwd string) Config {
	out := DefaultConfig()
	if cfg != nil {
		if mv, ok := cfg.Get("memory"); ok && mv != nil {
			if raw, err := json.Marshal(mv); err == nil {
				var mcfg Config
				if err := json.Unmarshal(raw, &mcfg); err == nil {
					out.Enabled = mcfg.Enabled
					out.Server = strings.TrimSpace(mcfg.Server)
					if mcfg.TimeoutSeconds > 0 {
						out.TimeoutSeconds = mcfg.TimeoutSeconds
					}
					if mcfg.Preload.Enabled {
						out.Preload.Enabled = true
					}
					if strings.TrimSpace(mcfg.Preload.Query) != "" {
						out.Preload.Query = strings.TrimSpace(mcfg.Preload.Query)
					}
					if mcfg.Preload.Limit > 0 {
						out.Preload.Limit = mcfg.Preload.Limit
					}
					if mcfg.Preload.TokenBudget > 0 {
						out.Preload.TokenBudget = mcfg.Preload.TokenBudget
					}
					out.PreCompactionHint = mcfg.PreCompactionHint
					out.SessionSummary = mcfg.SessionSummary
					if mcfg.ConsolidateReminderDays > 0 {
						out.ConsolidateReminderDays = mcfg.ConsolidateReminderDays
					}
				}
			}
		}
	}

	var globalRaw, repoRaw []byte
	if personal := core.Personal(""); strings.TrimSpace(personal) != "" {
		globalRaw, _ = os.ReadFile(filepath.Join(personal, "config.json"))
	}
	if strings.TrimSpace(cwd) != "" {
		repoRaw, _ = os.ReadFile(filepath.Join(cwd, ".s0lite", "config.json"))
	}
	out.WritePolicy = ResolveWritePolicy(
		ExtractWritePolicyFromJSON(globalRaw),
		ExtractWritePolicyFromJSON(repoRaw),
	)
	return out
}

// NewExtension erzeugt die Memory-Extension.
func NewExtension(cfg Config, mcpExt *mcpplugin.Extension, ui *core.UI, isolate bool) *Extension {
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = DefaultTimeoutSeconds
	}
	return &Extension{
		Config:  cfg,
		Isolate: isolate,
		Client:  NewClient(time.Duration(cfg.TimeoutSeconds) * time.Second),
		UI:      ui,
		MCPExt:  mcpExt,
	}
}

// Reserve sperrt memory.server vor dem generischen MCP-Start/Discovery (auch bei enabled=false).
func (e *Extension) Reserve() {
	if e == nil || e.MCPExt == nil || strings.TrimSpace(e.Config.Server) == "" {
		return
	}
	e.MCPExt.ReserveServerFor(e.Config.Server, "memory")
}

// Start startet den reservierten Memory-Adapter ausschließlich bei enabled=true
// und respektiert das bestehende /trust-Gate für projektlokale Definitionen.
func (e *Extension) Start(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.StartErr = nil
	if !e.Config.Enabled {
		return nil
	}
	fail := func(err error) error {
		e.StartErr = err
		return err
	}
	serverName := strings.TrimSpace(e.Config.Server)
	if serverName == "" {
		return fail(&Error{Code: ErrUnavailable, Message: "memory.server is empty"})
	}
	if e.MCPExt == nil {
		return fail(&Error{Code: ErrUnavailable, Message: "mcp extension unavailable"})
	}

	scfg, ok, err := e.MCPExt.ResolveReservedServer(serverName)
	if err != nil {
		return fail(&Error{Code: ErrUnavailable, Message: fmt.Sprintf("resolve reserved server %q: %v", serverName, err)})
	}
	if !ok {
		return fail(&Error{Code: ErrUnavailable, Message: fmt.Sprintf("memory server %q not found in mcp.json", serverName)})
	}
	if scfg.ProjectLocal && !scfg.Trusted {
		return fail(&Error{Code: ErrPermissionDenied, Message: fmt.Sprintf("project-local memory server %q requires /trust", serverName)})
	}

	var transport mcpclient.Transport
	switch scfg.Transport {
	case mcpclient.TransportStdio:
		transport, err = mcpclient.NewStdioTransport(context.Background(), scfg.Command, scfg.Args, scfg.Env)
	case mcpclient.TransportHTTP:
		transport, err = mcpclient.NewHTTPTransport(scfg.URL, scfg.Headers, nil, nil)
	default:
		return fail(&Error{Code: ErrUnavailable, Message: fmt.Sprintf("unsupported memory transport %q", scfg.Transport)})
	}
	if err != nil {
		return fail(&Error{Code: ErrUnavailable, Message: fmt.Sprintf("start memory adapter %q: %v", serverName, err)})
	}

	cli, err := mcpclient.NewClient(transport)
	if err != nil {
		_ = transport.Close()
		return fail(&Error{Code: ErrUnavailable, Message: fmt.Sprintf("create memory mcp client: %v", err)})
	}
	if err := e.Client.Connect(ctx, cli); err != nil {
		return fail(err)
	}
	return nil
}

// Close beendet den exklusiven Memory-Adapter sauber.
func (e *Extension) Close() error {
	if e == nil || e.Client == nil {
		return nil
	}
	return e.Client.Close()
}
