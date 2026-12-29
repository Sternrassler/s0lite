package memory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
)

type reserveCall struct {
	name  string
	owner string
}

type fakeServerReserver struct {
	reserved     []reserveCall
	resolveCalls []string
	configs      map[string]mcpclient.ServerConfig
	resolveErr   error
}

func (f *fakeServerReserver) ReserveServerFor(name, owner string) {
	f.reserved = append(f.reserved, reserveCall{name: name, owner: owner})
}

func (f *fakeServerReserver) ResolveReservedServer(name string) (mcpclient.ServerConfig, bool, error) {
	f.resolveCalls = append(f.resolveCalls, name)
	if f.resolveErr != nil {
		return mcpclient.ServerConfig{}, false, f.resolveErr
	}
	cfg, ok := f.configs[name]
	return cfg, ok, nil
}

func newMockMemoryHTTPServer(t *testing.T, tools []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpclient.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "mem-test-session")
			result = map[string]any{
				"protocolVersion": mcpclient.ProtocolVersion,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "mock-memory", "version": "1.0"},
			}
		case "tools/list":
			toolList := make([]map[string]any, 0, len(tools))
			for _, name := range tools {
				toolList = append(toolList, map[string]any{"name": name})
			}
			result = map[string]any{"tools": toolList}
		default:
			result = map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      *req.ID,
			"result":  result,
		})
	}))
}

func TestExtensionReserve(t *testing.T) {
	t.Run("reserves configured server for memory owner", func(t *testing.T) {
		reserver := &fakeServerReserver{}
		cfg := defaultConfig()
		cfg.Server = "mem-srv"
		ext := NewExtension(cfg, reserver, nil, false)

		ext.Reserve()

		if len(reserver.reserved) != 1 {
			t.Fatalf("expected 1 reserve call, got %d", len(reserver.reserved))
		}
		if reserver.reserved[0] != (reserveCall{name: "mem-srv", owner: "memory"}) {
			t.Fatalf("unexpected reserve call: %+v", reserver.reserved[0])
		}
	})

	t.Run("ignores empty server, nil MCPExt, and nil Extension", func(t *testing.T) {
		reserver := &fakeServerReserver{}
		cfg := defaultConfig()
		cfg.Server = "   "
		NewExtension(cfg, reserver, nil, false).Reserve()
		if len(reserver.reserved) != 0 {
			t.Fatalf("expected no reserve calls for blank server, got %+v", reserver.reserved)
		}

		cfg.Server = "mem-srv"
		NewExtension(cfg, nil, nil, false).Reserve()

		var nilExt *Extension
		nilExt.Reserve()
	})
}

func TestExtensionStart(t *testing.T) {
	t.Run("disabled extension is a noop", func(t *testing.T) {
		reserver := &fakeServerReserver{}
		cfg := defaultConfig()
		cfg.Enabled = false
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		if err := ext.Start(context.Background()); err != nil {
			t.Fatalf("expected nil error when disabled, got %v", err)
		}
		if len(reserver.resolveCalls) != 0 {
			t.Fatalf("expected no ResolveReservedServer calls when disabled, got %v", reserver.resolveCalls)
		}
	})

	t.Run("empty server returns ErrUnavailable", func(t *testing.T) {
		reserver := &fakeServerReserver{}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "  "
		ext := NewExtension(cfg, reserver, nil, false)

		err := ext.Start(context.Background())
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrUnavailable {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
		if !errors.Is(ext.StartErr, err) || ext.StartErr.Error() != err.Error() {
			t.Fatalf("expected StartErr to be recorded, got %v", ext.StartErr)
		}
	})

	t.Run("nil MCPExt returns ErrUnavailable", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, nil, nil, false)

		err := ext.Start(context.Background())
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrUnavailable {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
		if !errors.Is(ext.StartErr, err) || ext.StartErr.Error() != err.Error() {
			t.Fatalf("expected StartErr to be recorded, got %v", ext.StartErr)
		}
	})

	t.Run("resolve error returns ErrUnavailable", func(t *testing.T) {
		reserver := &fakeServerReserver{
			resolveErr: errors.New("boom"),
		}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		err := ext.Start(context.Background())
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrUnavailable {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
		if !errors.Is(ext.StartErr, err) || ext.StartErr.Error() != err.Error() {
			t.Fatalf("expected StartErr to be recorded, got %v", ext.StartErr)
		}
	})

	t.Run("not found returns ErrUnavailable", func(t *testing.T) {
		reserver := &fakeServerReserver{
			configs: map[string]mcpclient.ServerConfig{},
		}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		err := ext.Start(context.Background())
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrUnavailable {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
		if !errors.Is(ext.StartErr, err) || ext.StartErr.Error() != err.Error() {
			t.Fatalf("expected StartErr to be recorded, got %v", ext.StartErr)
		}
	})

	t.Run("untrusted project-local server returns ErrPermissionDenied", func(t *testing.T) {
		reserver := &fakeServerReserver{
			configs: map[string]mcpclient.ServerConfig{
				"memory": {
					Name:         "memory",
					Transport:    mcpclient.TransportHTTP,
					URL:          "http://127.0.0.1:1/unused",
					ProjectLocal: true,
					Trusted:      false,
				},
			},
		}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		err := ext.Start(context.Background())
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrPermissionDenied {
			t.Fatalf("expected ErrPermissionDenied, got %v", err)
		}
		if !errors.Is(ext.StartErr, err) || ext.StartErr.Error() != err.Error() {
			t.Fatalf("expected StartErr to be recorded, got %v", ext.StartErr)
		}
	})

	t.Run("unsupported transport returns ErrUnavailable", func(t *testing.T) {
		reserver := &fakeServerReserver{
			configs: map[string]mcpclient.ServerConfig{
				"memory": {
					Name:      "memory",
					Transport: "grpc",
				},
			},
		}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		err := ext.Start(context.Background())
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrUnavailable {
			t.Fatalf("expected ErrUnavailable, got %v", err)
		}
	})

	t.Run("successful reserve and resolve flow", func(t *testing.T) {
		srv := newMockMemoryHTTPServer(t, []string{"recall", "remember", "forget", "list", "get", "health"})
		defer srv.Close()

		reserver := &fakeServerReserver{
			configs: map[string]mcpclient.ServerConfig{
				"memory": {
					Name:         "memory",
					Transport:    mcpclient.TransportHTTP,
					URL:          srv.URL,
					ProjectLocal: true,
					Trusted:      true,
				},
			},
		}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		ext.Reserve()
		if err := ext.Start(context.Background()); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		defer func() { _ = ext.Close() }()

		if ext.StartErr != nil {
			t.Fatalf("expected nil StartErr, got %v", ext.StartErr)
		}
		if len(reserver.reserved) != 1 || reserver.reserved[0] != (reserveCall{name: "memory", owner: "memory"}) {
			t.Fatalf("unexpected reserve calls: %+v", reserver.reserved)
		}
		if len(reserver.resolveCalls) != 1 || reserver.resolveCalls[0] != "memory" {
			t.Fatalf("unexpected resolve calls: %+v", reserver.resolveCalls)
		}
		if !ext.Client.HasTool("recall") || !ext.Client.HasTool("health") {
			t.Fatalf("expected connected client to record advertised tools")
		}
	})
}

func TestExtensionInfoSectionDirectories(t *testing.T) {
	t.Run("includes directories from resolved server args", func(t *testing.T) {
		reserver := &fakeServerReserver{
			configs: map[string]mcpclient.ServerConfig{
				"memory": {
					Name:      "memory",
					Transport: mcpclient.TransportStdio,
					Command:   "/bin/true",
					Args: []string{
						"--root", "/data/brain",
						"--source=/data/notes",
						"-root=/data/rw2",
						"-source", "/data/ro2",
					},
				},
			},
		}
		cfg := defaultConfig()
		cfg.Enabled = true
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, true)

		sec := ext.infoSection()
		if sec.Title != "Memory" {
			t.Fatalf("unexpected title: %q", sec.Title)
		}
		wantLines := []string{
			"Directories:",
			"  /data/brain (read-write)",
			"  /data/notes (read-only)",
			"  /data/rw2 (read-write)",
			"  /data/ro2 (read-only)",
		}
		for _, want := range wantLines {
			if !slices.Contains(sec.Lines, want) {
				t.Fatalf("missing line %q in %v", want, sec.Lines)
			}
		}
	})

	t.Run("omits directories on resolve error or missing server", func(t *testing.T) {
		reserver := &fakeServerReserver{
			resolveErr: errors.New("resolve failed"),
		}
		cfg := defaultConfig()
		cfg.Enabled = false
		cfg.Server = "memory"
		ext := NewExtension(cfg, reserver, nil, false)

		sec := ext.infoSection()
		if slices.Contains(sec.Lines, "Directories:") {
			t.Fatalf("did not expect Directories line on error: %v", sec.Lines)
		}
	})
}
