package mcpplugin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
)

const maxBridgeRequestBytes = 2 << 20 // 2 MiB

// BridgeServer stellt eine lokale, token-geschützte Loopback-HTTP-API für den Code-Mode bereit.
type BridgeServer struct {
	Manager     *mcpclient.Manager
	EnsureFresh func() error
	IsReserved  func(name string) bool
	RecordUsage func(server, tool string, ok bool, dur time.Duration)

	mu      sync.Mutex
	srv     *http.Server
	ln      net.Listener
	baseURL string
	token   string
}

// NewBridgeServer erstellt einen BridgeServer für den gegebenen MCP-Manager.
func NewBridgeServer(mgr *mcpclient.Manager) *BridgeServer {
	return &BridgeServer{Manager: mgr}
}

// Start startet den Loopback-HTTP-Server auf 127.0.0.1:0 mit einem flüchtigen Session-Token.
func (b *BridgeServer) Start() error {
	if b == nil {
		return errors.New("mcp bridge: BridgeServer ist nil")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.srv != nil {
		return nil
	}

	tokBuf := make([]byte, 32)
	if _, err := rand.Read(tokBuf); err != nil {
		return fmt.Errorf("mcp bridge: Token-Erzeugung fehlgeschlagen: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(tokBuf)

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("mcp bridge: Loopback-Listener fehlgeschlagen: %w", err)
	}

	b.token = token
	b.ln = ln
	b.baseURL = "http://" + ln.Addr().String()
	srv := &http.Server{
		Handler:           b.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	b.srv = srv

	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

// BaseURL liefert die Loopback-Basis-URL (z. B. http://127.0.0.1:12345).
func (b *BridgeServer) BaseURL() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.baseURL
}

// Token liefert das flüchtige Session-Token für S0LITE_BRIDGE_TOKEN.
func (b *BridgeServer) Token() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.token
}

// Close fährt den BridgeServer sauber herunter.
func (b *BridgeServer) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	srv := b.srv
	b.srv = nil
	b.ln = nil
	b.baseURL = ""
	b.token = ""
	b.mu.Unlock()

	if srv == nil {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
	} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}

func (b *BridgeServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", b.withAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	mux.HandleFunc("/mcp/servers", b.withAuth(b.handleListServers))
	mux.HandleFunc("/mcp/servers/", b.withAuth(b.handleServerAction))
	return mux
}

func (b *BridgeServer) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		expected := b.token
		b.mu.Unlock()

		authz := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(authz, prefix) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		got := strings.TrimPrefix(authz, prefix)
		if expected == "" || len(got) != len(expected) || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (b *BridgeServer) handleListServers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if b.EnsureFresh != nil {
		if err := b.EnsureFresh(); err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "mcp configuration reload failed")
			return
		}
	}
	if b.Manager == nil {
		writeJSON(w, http.StatusOK, map[string]any{"servers": []any{}})
		return
	}
	servers := b.Manager.ListServers()
	type serverView struct {
		Name         string `json:"name"`
		Transport    string `json:"transport"`
		ProjectLocal bool   `json:"project_local,omitempty"`
		Trusted      bool   `json:"trusted"`
		HasOAuth     bool   `json:"has_oauth"`
	}
	views := make([]serverView, 0, len(servers))
	for _, s := range servers {
		if b.IsReserved != nil && b.IsReserved(s.Name) {
			continue
		}
		views = append(views, serverView{
			Name:         s.Name,
			Transport:    s.Transport,
			ProjectLocal: s.ProjectLocal,
			Trusted:      !s.ProjectLocal || s.Trusted,
			HasOAuth:     s.OAuth != nil,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": views})
}

func (b *BridgeServer) handleServerAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/mcp/servers/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	serverName := parts[0]
	action := parts[1]

	if b.IsReserved != nil && b.IsReserved(serverName) {
		writeJSONError(w, http.StatusForbidden, "server reserved")
		return
	}
	if b.Manager == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "mcp manager unavailable")
		return
	}
	if b.EnsureFresh != nil {
		if err := b.EnsureFresh(); err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "mcp configuration reload failed")
			return
		}
	}

	switch action {
	case "tools":
		if r.Method != http.MethodGet {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		tools, err := b.Manager.ListTools(r.Context(), serverName)
		if err != nil {
			writeMCPError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"server": serverName, "tools": tools})

	case "call":
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBridgeRequestBytes))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid body")
			return
		}
		var req struct {
			Tool      string         `json:"tool"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json")
			return
		}
		if strings.TrimSpace(req.Tool) == "" {
			writeJSONError(w, http.StatusBadRequest, "tool is required")
			return
		}
		startedAt := time.Now()
		res, err := b.Manager.CallTool(r.Context(), serverName, req.Tool, req.Arguments)
		if b.RecordUsage != nil && !errors.Is(err, mcpclient.ErrUnknownServer) {
			b.RecordUsage(serverName, sanitizeMetricToolName(req.Tool, err == nil), err == nil, time.Since(startedAt))
		}
		if err != nil {
			writeMCPError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)

	default:
		writeJSONError(w, http.StatusNotFound, "unknown action")
	}
}

func sanitizeMetricToolName(name string, ok bool) string {
	if !ok {
		return "_error"
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return "_unknown"
	}
	for i := range len(name) {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.') {
			return "_unknown"
		}
	}
	return name
}

func writeMCPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, mcpclient.ErrUnknownServer):
		writeJSONError(w, http.StatusNotFound, "unknown mcp server")
	case errors.Is(err, mcpclient.ErrUntrustedServer):
		writeJSONError(w, http.StatusForbidden, "untrusted mcp server (/trust required)")
	case errors.Is(err, auth.ErrNotAuthenticated):
		writeJSONError(w, http.StatusUnauthorized, "mcp server not authenticated (/mcp login required)")
	case errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusGatewayTimeout, "upstream mcp call timed out")
	default:
		writeJSONError(w, http.StatusBadGateway, "upstream mcp call failed")
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
