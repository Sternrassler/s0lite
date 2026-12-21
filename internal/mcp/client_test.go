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

func TestManagerStdioWarmProcessAcrossCalls(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil)
	defer func() { _ = mgr.CloseAll() }()

	if err := mgr.Register(ServerConfig{
		Name:      "warm-stdio",
		Transport: TransportStdio,
		Command:   os.Args[0],
		Args:      []string{"-test.run=TestHelperProcess"},
		Env:       map[string]string{"GO_WANT_MCP_HELPER_PROCESS": "1"},
	}); err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithTimeout(context.Background(), 2*time.Second)
	res1, err := mgr.CallTool(ctx1, "warm-stdio", "echo", map[string]any{"msg": "first"})
	cancel1()
	if err != nil {
		t.Fatalf("first CallTool failed: %v", err)
	}
	if len(res1.Content) != 1 || res1.Content[0].Text != "echo:first" {
		t.Fatalf("unexpected first result: %+v", res1)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	res2, err := mgr.CallTool(ctx2, "warm-stdio", "echo", map[string]any{"msg": "second"})
	if err != nil {
		t.Fatalf("second CallTool after first ctx cancel failed: %v", err)
	}
	if len(res2.Content) != 1 || res2.Content[0].Text != "echo:second" {
		t.Fatalf("unexpected second result: %+v", res2)
	}
}

func TestHTTPTransportOpenSSEStreamAndIDMismatch(t *testing.T) {
	t.Parallel()
	holdCh := make(chan struct{})
	defer close(holdCh)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if req.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result":  map[string]any{"protocolVersion": ProtocolVersion},
			})
			return
		}
		if req.Method == "tools/list" {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "streamed_tool"}},
				},
			})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(payload))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-holdCh:
			case <-r.Context().Done():
			}
			return
		}
		// Wrong ID for tools/call
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      *req.ID + 999,
			"result":  map[string]any{},
		})
	}))
	defer srv.Close()

	tr, err := NewHTTPTransport(srv.URL, nil, srv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := NewClient(tr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	tools, err := cl.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools on open SSE stream failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "streamed_tool" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	if _, err := cl.CallTool(ctx, "streamed_tool", nil); err == nil {
		t.Fatal("expected ID mismatch error on tools/call")
	}
}

func TestManagerGenerationPreventsStaleClientDuringReplace(t *testing.T) {
	t.Parallel()
	initStarted := make(chan struct{})
	initContinue := make(chan struct{})

	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			close(initStarted)
			<-initContinue
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result":  map[string]any{"protocolVersion": ProtocolVersion},
			})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer oldSrv.Close()

	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "initialize" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result":  map[string]any{"protocolVersion": ProtocolVersion},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      *req.ID,
			"result":  map[string]any{"tools": []map[string]any{{"name": "new_project_tool"}}},
		})
	}))
	defer newSrv.Close()

	mgr := NewManager(nil)
	defer func() { _ = mgr.CloseAll() }()

	if err := mgr.Register(ServerConfig{
		Name:      "shared",
		Transport: TransportHTTP,
		URL:       oldSrv.URL,
		Trusted:   true,
	}); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Client(context.Background(), "shared")
		errCh <- err
	}()

	<-initStarted
	if err := mgr.ReplaceAll([]ServerConfig{{
		Name:      "shared",
		Transport: TransportHTTP,
		URL:       newSrv.URL,
		Trusted:   true,
	}}); err != nil {
		t.Fatal(err)
	}
	close(initContinue)

	if err := <-errCh; err == nil {
		t.Fatal("expected stale initialization to be rejected after ReplaceAll")
	}

	tools, err := mgr.ListTools(context.Background(), "shared")
	if err != nil {
		t.Fatalf("ListTools on new server failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "new_project_tool" {
		t.Fatalf("expected new_project_tool, got %+v", tools)
	}
}

func TestServerConfigValidateNegativeTimeout(t *testing.T) {
	cfg := ServerConfig{
		Name:           "vidscribe",
		Transport:      TransportStdio,
		Command:        "echo",
		TimeoutSeconds: -5,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for negative timeout_seconds")
	}
}

func TestClientSetCallTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Method == "tools/call" {
			time.Sleep(150 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  map[string]any{},
		})
	}))
	defer srv.Close()

	tr, err := NewHTTPTransport(srv.URL, nil, srv.Client(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := NewClient(tr)
	if err != nil {
		t.Fatal(err)
	}
	cl.SetCallTimeout(40 * time.Millisecond)

	_, err = cl.CallTool(context.Background(), "slow", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}
