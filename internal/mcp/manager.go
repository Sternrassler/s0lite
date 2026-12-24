package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
)

// ErrUntrustedServer wird zurückgegeben, wenn ein projektlokaler MCP-Server ohne /trust gestartet werden soll.
var ErrUntrustedServer = errors.New("mcp: projektlokaler Server ist nicht vertrauenswürdig (/trust erforderlich)")

// ErrUnknownServer wird zurückgegeben, wenn der angeforderte Servername nicht konfiguriert ist.
var ErrUnknownServer = errors.New("mcp: unbekannter Server")

// ServerReserver kapselt die exklusive Reservierung und Auflösung eines
// benannten MCP-Servers für Spezial-Plugins ohne Plugin-zu-Plugin-Kopplung.
type ServerReserver interface {
	ReserveServerFor(name, owner string)
	ResolveReservedServer(name string) (ServerConfig, bool, error)
}

// Manager verwaltet konfigurierte MCP-Server, deren Verbindungen und OAuth-Token-Injektion.
type Manager struct {
	Auth       *auth.Manager
	HTTPClient *http.Client

	mu              sync.Mutex
	configs         map[string]ServerConfig
	clients         map[string]*Client
	generation      uint64
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
}

// NewManager erstellt einen neuen MCP-Manager.
func NewManager(authMgr *auth.Manager) *Manager {
	return &Manager{
		Auth:    authMgr,
		configs: make(map[string]ServerConfig),
		clients: make(map[string]*Client),
	}
}

// Register fügt eine Server-Konfiguration hinzu oder aktualisiert sie (schließt ggf. bestehende Verbindung).
// Validate prüft eine ServerConfig auf Pflichtfelder und unterstützten Transport.
func (cfg ServerConfig) Validate() error {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		return errors.New("mcp: ServerConfig.Name fehlt")
	}
	switch cfg.Transport {
	case TransportStdio:
		if strings.TrimSpace(cfg.Command) == "" {
			return fmt.Errorf("mcp: Server %q (stdio) benötigt Command", name)
		}
	case TransportHTTP:
		if strings.TrimSpace(cfg.URL) == "" {
			return fmt.Errorf("mcp: Server %q (http) benötigt URL", name)
		}
	default:
		return fmt.Errorf("mcp: Server %q hat unbekannten Transport %q", name, cfg.Transport)
	}
	if cfg.TimeoutSeconds < 0 {
		return fmt.Errorf("mcp: Server %q timeout_seconds darf nicht negativ sein", name)
	}
	return nil
}

func (m *Manager) Register(cfg ServerConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	name := strings.TrimSpace(cfg.Name)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.generation++
	if old, ok := m.clients[name]; ok {
		_ = old.Close()
		delete(m.clients, name)
	}
	m.configs[name] = cfg
	return nil
}

// ListServers gibt die Namen und Configs aller registrierten Server sortiert zurück.
func (m *Manager) ListServers() []ServerConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ServerConfig, 0, len(names))
	for _, name := range names {
		out = append(out, m.configs[name])
	}
	return out
}

// GetConfig liefert die Config eines registrierten Servers.
func (m *Manager) GetConfig(name string) (ServerConfig, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, ok := m.configs[name]
	return cfg, ok
}

// Client liefert einen initialisierten MCP-Client für serverName (lazy connect).
func (m *Manager) Client(ctx context.Context, serverName string) (*Client, error) {
	m.mu.Lock()
	cfg, ok := m.configs[serverName]
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrUnknownServer, serverName)
	}
	if cfg.ProjectLocal && !cfg.Trusted {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrUntrustedServer, serverName)
	}
	if cl, exists := m.clients[serverName]; exists {
		m.mu.Unlock()
		return cl, nil
	}
	gen := m.generation
	m.mu.Unlock()

	cl, err := m.connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := cl.Initialize(ctx); err != nil {
		_ = cl.Close()
		return nil, err
	}

	m.mu.Lock()
	if m.generation != gen {
		m.mu.Unlock()
		_ = cl.Close()
		return nil, errors.New("mcp: Serverkonfiguration wurde während der Initialisierung geändert")
	}
	if existing, exists := m.clients[serverName]; exists {
		m.mu.Unlock()
		_ = cl.Close()
		return existing, nil
	}
	m.clients[serverName] = cl
	m.mu.Unlock()
	return cl, nil
}

// ListTools listet alle Tools des angegebenen MCP-Servers.
func (m *Manager) ListTools(ctx context.Context, serverName string) ([]Tool, error) {
	cl, err := m.Client(ctx, serverName)
	if err != nil {
		return nil, err
	}
	return cl.ListTools(ctx)
}

// CallTool ruft ein Tool auf dem angegebenen MCP-Server auf.
func (m *Manager) CallTool(ctx context.Context, serverName, toolName string, args map[string]any) (CallResult, error) {
	cl, err := m.Client(ctx, serverName)
	if err != nil {
		return CallResult{}, err
	}
	return cl.CallTool(ctx, toolName, args)
}

// CloseAll schließt alle aktiven MCP-Client-Verbindungen.
func (m *Manager) processContext() context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lifecycleCtx == nil {
		m.lifecycleCtx, m.lifecycleCancel = context.WithCancel(context.Background())
	}
	return m.lifecycleCtx
}

func (m *Manager) CloseAll() error {
	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for k, cl := range m.clients {
		clients = append(clients, cl)
		delete(m.clients, k)
	}
	cancel := m.lifecycleCancel
	m.lifecycleCtx = nil
	m.lifecycleCancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	var firstErr error
	for _, cl := range clients {
		if err := cl.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *Manager) connect(ctx context.Context, cfg ServerConfig) (*Client, error) {
	switch cfg.Transport {
	case TransportStdio:
		t, err := NewStdioTransport(m.processContext(), cfg.Command, cfg.Args, cfg.Env)
		if err != nil {
			return nil, err
		}
		cl, err := NewClient(t)
		if err != nil {
			return nil, err
		}
		if cfg.TimeoutSeconds > 0 {
			cl.SetCallTimeout(time.Duration(cfg.TimeoutSeconds) * time.Second)
		}
		return cl, nil
	case TransportHTTP:
		var tp TokenProvider
		if cfg.OAuth != nil && m.Auth != nil {
			oauthCfg := *cfg.OAuth
			tp = func(callCtx context.Context) (string, error) {
				tok, err := m.Auth.GetToken(callCtx, oauthCfg)
				if err != nil {
					return "", err
				}
				return tok.AccessToken, nil
			}
		}
		t, err := NewHTTPTransport(cfg.URL, cfg.Headers, m.HTTPClient, tp)
		if err != nil {
			return nil, err
		}
		cl, err := NewClient(t)
		if err != nil {
			return nil, err
		}
		if cfg.TimeoutSeconds > 0 {
			cl.SetCallTimeout(time.Duration(cfg.TimeoutSeconds) * time.Second)
		}
		return cl, nil
	default:
		return nil, fmt.Errorf("mcp: unbekannter Transport %q", cfg.Transport)
	}
}

// ReplaceAll ersetzt die Serverkonfigurationen und schließt nicht mehr vorhandene/geänderte Clients.
func (m *Manager) ReplaceAll(configs []ServerConfig) error {
	next := make(map[string]ServerConfig, len(configs))
	for _, cfg := range configs {
		if err := cfg.Validate(); err != nil {
			return err
		}
		next[strings.TrimSpace(cfg.Name)] = cfg
	}
	m.mu.Lock()
	m.generation++
	oldClients := make([]*Client, 0, len(m.clients))
	for k, cl := range m.clients {
		oldClients = append(oldClients, cl)
		delete(m.clients, k)
	}
	m.configs = next
	m.mu.Unlock()
	for _, cl := range oldClients {
		_ = cl.Close()
	}
	return nil
}
