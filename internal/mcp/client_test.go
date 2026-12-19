package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/auth"
)

// TestHelperProcess fungiert als Mock-stdio-MCP-Server für StdioTransport-Tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_HELPER_PROCESS") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req JSONRPCRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.ID == nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "mock-stdio", "version": "1.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "echo", "description": "Echo input"},
				},
			}
		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			b, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(b, &params)
			result = map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": fmt.Sprintf("%s:%v", params.Name, params.Arguments["msg"])},
				},
			}
		}
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      *req.ID,
			"result":  result,
		}
		out, _ := json.Marshal(resp)
		fmt.Println(string(out))
	}
	os.Exit(0)
}

func TestStdioTransportAndClient(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tr, err := NewStdioTransport(ctx, os.Args[0], []string{"-test.run=TestHelperProcess"}, map[string]string{
		"GO_WANT_MCP_HELPER_PROCESS": "1",
	})
	if err != nil {
		t.Fatalf("NewStdioTransport: %v", err)
	}
	cl, err := NewClient(tr)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = cl.Close() }()

	tools, err := cl.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	res, err := cl.CallTool(ctx, "echo", map[string]any{"msg": "hallo"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "echo:hallo" {
		t.Fatalf("unexpected call result: %+v", res)
	}
}

func TestHTTPTransportJSONAndSSEWithOAuth(t *testing.T) {
	t.Parallel()
	var gotAuthHeader string
	var gotSessionHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		gotSessionHeader = r.Header.Get("Mcp-Session-Id")

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-42")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result":  map[string]any{"protocolVersion": ProtocolVersion},
			})
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "generate_screen"}},
				},
			})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(payload))
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "screen-ok"}},
				},
			})
		}
	}))
	defer srv.Close()

	store := auth.NewFileTokenStore(t.TempDir())
	ctx := context.Background()
	if err := store.Save(ctx, "stitch", auth.TokenSet{
		AccessToken: "secret-oauth-token",
		ExpiresAt:   time.Now().Add(1 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(store)
	mgr := NewManager(authMgr)
	mgr.HTTPClient = srv.Client()

	if err := mgr.Register(ServerConfig{
		Name:      "stitch",
		Transport: TransportHTTP,
		URL:       srv.URL,
		OAuth: &auth.OAuthConfig{
			ProviderID: "stitch",
		},
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.CloseAll() }()

	tools, err := mgr.ListTools(ctx, "stitch")
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "generate_screen" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	if gotAuthHeader != "Bearer secret-oauth-token" {
		t.Fatalf("expected OAuth Bearer header, got %q", gotAuthHeader)
	}
	if gotSessionHeader != "sess-42" {
		t.Fatalf("expected Mcp-Session-Id sess-42, got %q", gotSessionHeader)
	}

	res, err := mgr.CallTool(ctx, "stitch", "generate_screen", map[string]any{"prompt": "login"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "screen-ok" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestManagerUntrustedProjectLocalServer(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil)
	if err := mgr.Register(ServerConfig{
		Name:         "local-mcp",
		Transport:    TransportStdio,
		Command:      "echo",
		ProjectLocal: true,
		Trusted:      false,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := mgr.ListTools(context.Background(), "local-mcp")
	if !errors.Is(err, ErrUntrustedServer) {
		t.Fatalf("expected ErrUntrustedServer, got %v", err)
	}
}
