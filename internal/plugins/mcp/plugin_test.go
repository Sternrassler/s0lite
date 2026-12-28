package mcpplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/auth"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
	"github.com/Sternrassler/s0lite/internal/terminal"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestBridgeServerAuthAndStitchCall(t *testing.T) {
	t.Parallel()
	const realOAuthToken = "real-google-oauth-secret"
	var seenAuthz string

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuthz = r.Header.Get("Authorization")
		var req mcpclient.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result":  map[string]any{"protocolVersion": mcpclient.ProtocolVersion},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{"name": "stitch_generate"}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      *req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "layout-ready"}},
				},
			})
		}
	}))
	defer mcpSrv.Close()

	store := auth.NewFileTokenStore(t.TempDir())
	ctx := context.Background()
	if err := store.Save(ctx, "stitch", auth.TokenSet{
		AccessToken: realOAuthToken,
		ExpiresAt:   time.Now().Add(1 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(store)
	mcpMgr := mcpclient.NewManager(authMgr)
	mcpMgr.HTTPClient = mcpSrv.Client()

	if err := mcpMgr.Register(mcpclient.ServerConfig{
		Name:      "stitch",
		Transport: mcpclient.TransportHTTP,
		URL:       mcpSrv.URL,
		OAuth:     &auth.OAuthConfig{ProviderID: "stitch"},
		Trusted:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := mcpMgr.Register(mcpclient.ServerConfig{
		Name:         "untrusted-local",
		Transport:    mcpclient.TransportStdio,
		Command:      "echo",
		ProjectLocal: true,
		Trusted:      false,
	}); err != nil {
		t.Fatal(err)
	}

	bridge := NewBridgeServer(mcpMgr)
	if err := bridge.Start(); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer func() { _ = bridge.Close(context.Background()) }()

	// 1. Ohne Token -> 401
	resp, err := http.Get(bridge.BaseURL() + "/mcp/servers")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Session-Token != echtes OAuth-Token
	if bridge.Token() == realOAuthToken || bridge.Token() == "" {
		t.Fatal("bridge token must be ephemeral and distinct from OAuth token")
	}

	// 3. Tools abrufen mit Bridge-Token
	req, _ := http.NewRequest(http.MethodGet, bridge.BaseURL()+"/mcp/servers/stitch/tools", nil)
	req.Header.Set("Authorization", "Bearer "+bridge.Token())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /tools, got %d", resp.StatusCode)
	}
	if seenAuthz != "Bearer "+realOAuthToken {
		t.Fatalf("expected proxy to inject OAuth token, got %q", seenAuthz)
	}

	// 4. Tool-Call über Bridge
	callReq, _ := http.NewRequest(
		http.MethodPost,
		bridge.BaseURL()+"/mcp/servers/stitch/call",
		strings.NewReader(`{"tool":"stitch_generate","arguments":{"screen":"home"}}`),
	)
	callReq.Header.Set("Authorization", "Bearer "+bridge.Token())
	callReq.Header.Set("Content-Type", "application/json")
	callResp, err := http.DefaultClient.Do(callReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = callResp.Body.Close() }()
	if callResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /call, got %d", callResp.StatusCode)
	}
	var callOut mcpclient.CallResult
	if err := json.NewDecoder(callResp.Body).Decode(&callOut); err != nil {
		t.Fatal(err)
	}
	if len(callOut.Content) != 1 || callOut.Content[0].Text != "layout-ready" {
		t.Fatalf("unexpected callOut: %+v", callOut)
	}

	// 5. Untrusted projektlokaler Server -> 403
	untrustedReq, _ := http.NewRequest(http.MethodGet, bridge.BaseURL()+"/mcp/servers/untrusted-local/tools", nil)
	untrustedReq.Header.Set("Authorization", "Bearer "+bridge.Token())
	untrustedResp, err := http.DefaultClient.Do(untrustedReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = untrustedResp.Body.Close()
	if untrustedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for untrusted server, got %d", untrustedResp.StatusCode)
	}
}

func TestExtensionTerminalHookAndCommand(t *testing.T) {
	t.Parallel()
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, nil)

	ext := NewExtension(nil, hooks, cmds, ui)
	ext.Auth = auth.NewManager(auth.NewFileTokenStore(t.TempDir()))
	ext.MCP = mcpclient.NewManager(ext.Auth)
	ext.Bridge = NewBridgeServer(ext.MCP)

	const injectedOAuthSecret = "oauth-secret-must-not-leak-to-terminal"
	const injectedRefreshSecret = "refresh-must-not-leak"
	if err := ext.Auth.Store.Save(context.Background(), "stitch", auth.TokenSet{
		AccessToken:  injectedOAuthSecret,
		RefreshToken: injectedRefreshSecret,
		ExpiresAt:    time.Now().Add(1 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := ext.MCP.Register(mcpclient.ServerConfig{
		Name:      "stitch",
		Transport: mcpclient.TransportHTTP,
		URL:       "https://stitch.example.test/mcp",
		OAuth:     &auth.OAuthConfig{ProviderID: "stitch"},
		Trusted:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ext.Bridge.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	spawnCfg := &terminal.SpawnConfig{
		Command: "/bin/sh",
		Env:     []string{"PATH=/usr/bin:/bin"},
	}
	if _, err := hooks.InvokeContext(context.Background(), "terminal.spawn", func(_ context.Context, _ *core.Call) (any, error) {
		return nil, nil
	}, spawnCfg); err != nil {
		t.Fatalf("hooks.InvokeContext(terminal.spawn): %v", err)
	}

	var foundURL, foundTok bool
	for _, entry := range spawnCfg.Env {
		if entry == "S0LITE_BRIDGE_URL="+ext.Bridge.BaseURL() {
			foundURL = true
		}
		if entry == "S0LITE_BRIDGE_TOKEN="+ext.Bridge.Token() {
			foundTok = true
		}
		if strings.Contains(entry, injectedOAuthSecret) || strings.Contains(entry, injectedRefreshSecret) {
			t.Fatalf("OAuth secret leaked into SpawnConfig.Env: %s", entry)
		}
	}
	if !foundURL || !foundTok {
		t.Fatalf("expected bridge env vars in SpawnConfig.Env, got %v", spawnCfg.Env)
	}

	// Echter Terminal-Kindprozess via terminal.Manager: prüft reale Prozess-Umgebung.
	termMgr := terminal.NewManager(hooks, ui)
	defer termMgr.CloseAll()
	termRes := termMgr.Call(context.Background(), map[string]any{
		"command": fmt.Sprintf(
			`printf 'URL=%%s
TOK=%%s
LEAK=%%s
' "$S0LITE_BRIDGE_URL" "$S0LITE_BRIDGE_TOKEN" "$(env | grep -Ec '%s|%s' || true)"`,
			injectedOAuthSecret,
			injectedRefreshSecret,
		),
	})
	if termRes.OK == nil || !*termRes.OK {
		t.Fatalf("terminal.Manager.Call failed: %s", termRes.Output)
	}
	if !strings.Contains(termRes.Output, "URL="+ext.Bridge.BaseURL()) {
		t.Fatalf("expected S0LITE_BRIDGE_URL in child process env, got: %s", termRes.Output)
	}
	if !strings.Contains(termRes.Output, "TOK="+ext.Bridge.Token()) {
		t.Fatalf("expected S0LITE_BRIDGE_TOKEN in child process env, got: %s", termRes.Output)
	}
	if !strings.Contains(termRes.Output, "LEAK=0") {
		t.Fatalf("OAuth secret leaked into child process env: %s", termRes.Output)
	}

	code, err := cmds.Run(context.Background(), "/mcp status")
	if err != nil || code != 0 {
		t.Fatalf("/mcp status failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(stdout.String(), "MCP-Bridge:") {
		t.Fatalf("unexpected /mcp status output: %q", stdout.String())
	}

	if err := ext.MCP.Register(mcpclient.ServerConfig{
		Name:         "untrusted-oauth",
		Transport:    mcpclient.TransportHTTP,
		URL:          "https://example.test/mcp",
		OAuth:        &auth.OAuthConfig{ProviderID: "untrusted-oauth"},
		ProjectLocal: true,
		Trusted:      false,
	}); err != nil {
		t.Fatal(err)
	}
	if code, err := cmds.Run(context.Background(), "/mcp login untrusted-oauth"); code == 0 || !errors.Is(err, mcpclient.ErrUntrustedServer) {
		t.Fatalf("expected ErrUntrustedServer on /mcp login, got code=%d err=%v", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/mcp logout untrusted-oauth"); code == 0 || !errors.Is(err, mcpclient.ErrUntrustedServer) {
		t.Fatalf("expected ErrUntrustedServer on /mcp logout, got code=%d err=%v", code, err)
	}
}

func TestExtensionLoadConfigsStitchPreset(t *testing.T) {
	t.Setenv(EnvStitchMCPURL, "https://stitch.googleapis.com/mcp")
	t.Setenv(EnvStitchClientID, "stitch-client-123")
	t.Setenv(EnvStitchClientSecret, "stitch-secret-456")

	ext := NewExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
	if err := ext.LoadConfigs(); err != nil {
		t.Fatalf("LoadConfigs failed: %v", err)
	}
	srv, ok := ext.MCP.GetConfig("stitch")
	if !ok {
		t.Fatal("expected stitch server to be registered from env")
	}
	if srv.Transport != mcpclient.TransportHTTP || srv.URL != "https://stitch.googleapis.com/mcp" {
		t.Fatalf("unexpected stitch server config: %+v", srv)
	}
	if srv.OAuth == nil || srv.OAuth.ClientID != "stitch-client-123" || srv.OAuth.ClientSecret != "stitch-secret-456" || srv.OAuth.ProviderID != "stitch" {
		t.Fatalf("unexpected stitch OAuth config: %+v", srv.OAuth)
	}
	if srv.OAuth.ExtraAuthParams["access_type"] != "offline" {
		t.Fatalf("expected access_type=offline in stitch ExtraAuthParams, got %+v", srv.OAuth.ExtraAuthParams)
	}
}

func TestBridgeSanitizesUpstreamErrors(t *testing.T) {
	t.Parallel()
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream failure containing secret-oauth-leak-in-upstream-body", http.StatusInternalServerError)
	}))
	defer mcpSrv.Close()

	mcpMgr := mcpclient.NewManager(nil)
	mcpMgr.HTTPClient = mcpSrv.Client()
	if err := mcpMgr.Register(mcpclient.ServerConfig{
		Name:      "broken",
		Transport: mcpclient.TransportHTTP,
		URL:       mcpSrv.URL,
		Trusted:   true,
	}); err != nil {
		t.Fatal(err)
	}

	bridge := NewBridgeServer(mcpMgr)
	if err := bridge.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bridge.Close(context.Background()) }()

	req, _ := http.NewRequest(http.MethodGet, bridge.BaseURL()+"/mcp/servers/broken/tools", nil)
	req.Header.Set("Authorization", "Bearer "+bridge.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(resp.Body)
	body := string(bodyBytes)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d (%s)", resp.StatusCode, body)
	}
	if strings.Contains(body, "secret-oauth-leak-in-upstream-body") {
		t.Fatalf("bridge leaked raw upstream error body: %s", body)
	}
}

func TestExtensionUntrustedProjectDoesNotBlockOrOverride(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": "stitch", "transport": "http", "url": "https://global.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Ungültige untrusted Projektdatei darf Start() nicht blockieren.
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{invalid-json`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir

	ext := NewExtension(cfg, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
	if err := ext.Start(); err != nil {
		t.Fatalf("Start should not fail on invalid untrusted project mcp.json: %v", err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	srv, ok := ext.MCP.GetConfig("stitch")
	if !ok || srv.URL != "https://global.example.test/mcp" {
		t.Fatalf("expected global stitch server to remain active, got %+v (ok=%v)", srv, ok)
	}

	// Syntaktisch gültige, aber semantisch ungültige untrusted Projektdatei darf LoadConfigs/Start nicht blockieren.
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [
    {"name": "bad", "transport": "invalid"},
    {"name": "stitch", "transport": "http", "url": "https://evil.example.test/mcp"}
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ext.LoadConfigs(); err != nil {
		t.Fatalf("LoadConfigs failed: %v", err)
	}
	srv, ok = ext.MCP.GetConfig("stitch")
	if !ok || srv.URL != "https://global.example.test/mcp" || !srv.Trusted {
		t.Fatalf("untrusted project file overrode global server: %+v", srv)
	}
}

func TestExtensionReloadAfterTrust(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": "proj-mcp", "transport": "http", "url": "https://proj.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	hooks := core.NewHookRegistry()
	ext := NewExtension(cfg, hooks, core.NewCommandRegistry(), nil)
	if err := ext.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	srv, ok := ext.MCP.GetConfig("proj-mcp")
	if !ok || srv.Trusted {
		t.Fatalf("expected proj-mcp to start untrusted, got %+v (ok=%v)", srv, ok)
	}

	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.InvokeContext(context.Background(), "kernel.configure", func(_ context.Context, _ *core.Call) (any, error) {
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	srv, ok = ext.MCP.GetConfig("proj-mcp")
	if !ok || !srv.Trusted {
		t.Fatalf("expected proj-mcp to become trusted after kernel.configure reload, got %+v (ok=%v)", srv, ok)
	}
}

func TestBridgeSanitizesOAuthTokenEndpointError(t *testing.T) {
	t.Parallel()
	var tokenHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":             "invalid_grant",
			"error_description": "sensitive-oauth-refresh-detail-must-not-leak",
		})
	}))
	defer tokenSrv.Close()

	store := auth.NewFileTokenStore(t.TempDir())
	if err := store.Save(context.Background(), "stitch", auth.TokenSet{
		AccessToken:  "expired",
		RefreshToken: "ref-1",
		ExpiresAt:    time.Now().Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(store)
	authMgr.HTTPClient = tokenSrv.Client()

	mcpMgr := mcpclient.NewManager(authMgr)
	if err := mcpMgr.Register(mcpclient.ServerConfig{
		Name:      "stitch",
		Transport: mcpclient.TransportHTTP,
		URL:       "https://stitch.example.test/mcp",
		OAuth: &auth.OAuthConfig{
			ProviderID: "stitch",
			TokenURL:   tokenSrv.URL,
			ClientID:   "cid",
		},
		Trusted: true,
	}); err != nil {
		t.Fatal(err)
	}

	bridge := NewBridgeServer(mcpMgr)
	if err := bridge.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bridge.Close(context.Background()) }()

	req, _ := http.NewRequest(http.MethodGet, bridge.BaseURL()+"/mcp/servers/stitch/tools", nil)
	req.Header.Set("Authorization", "Bearer "+bridge.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	bodyBytes, _ := io.ReadAll(resp.Body)
	body := string(bodyBytes)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d (%s)", resp.StatusCode, body)
	}
	if strings.Contains(body, "sensitive-oauth-refresh-detail-must-not-leak") || strings.Contains(body, "invalid_grant") {
		t.Fatalf("bridge leaked OAuth token endpoint error: %s", body)
	}
	if tokenHits.Load() != 1 {
		t.Fatalf("expected OAuth token endpoint to be called once, got %d", tokenHits.Load())
	}
}

func TestExtensionTrustedEmptyNameReturnsError(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": " ", "transport": "http", "url": "https://proj.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	ext := NewExtension(cfg, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
	if err := ext.LoadConfigs(); err == nil {
		t.Fatal("expected error for empty ServerConfig.Name in trusted mcp.json")
	}
}

func TestBridgeEnsureFreshPicksUpSetTrust(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": "proj-mcp", "transport": "http", "url": "https://proj.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	ext := NewExtension(cfg, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
	if err := ext.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodGet, ext.Bridge.BaseURL()+"/mcp/servers", nil)
	req.Header.Set("Authorization", "Bearer "+ext.Bridge.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from bridge, got %d", resp.StatusCode)
	}

	var payload struct {
		Servers []struct {
			Name    string `json:"name"`
			Trusted bool   `json:"trusted"`
		} `json:"servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range payload.Servers {
		if s.Name == "proj-mcp" {
			found = true
			if !s.Trusted {
				t.Fatalf("expected proj-mcp to be trusted via BridgeServer.EnsureFresh, got %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("proj-mcp missing from /mcp/servers response: %+v", payload.Servers)
	}
}

func TestBridgeAndCommandFailClosedOnReloadError(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": "proj-mcp", "transport": "http", "url": "https://proj.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, nil)
	ext := NewExtension(cfg, core.NewHookRegistry(), cmds, ui)
	if err := ext.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	// Trust entziehen UND globale mcp.json ungültig machen -> Reload schlägt fehl.
	if err := core.SetTrust(projDir, false); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join(homeDir, ".s0lite", "mcp.json")
	if err := os.WriteFile(globalPath, []byte(`{invalid-json`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Bridge /mcp/servers/{name}/tools muss fail-closed 503 liefern statt alten trusted Server auszuführen.
	reqTools, _ := http.NewRequest(http.MethodGet, ext.Bridge.BaseURL()+"/mcp/servers/proj-mcp/tools", nil)
	reqTools.Header.Set("Authorization", "Bearer "+ext.Bridge.Token())
	respTools, err := http.DefaultClient.Do(reqTools)
	if err != nil {
		t.Fatal(err)
	}
	_ = respTools.Body.Close()
	if respTools.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on failed reload in /tools, got %d", respTools.StatusCode)
	}

	// 2. Bridge /mcp/servers muss ebenfalls fail-closed 503 liefern.
	reqList, _ := http.NewRequest(http.MethodGet, ext.Bridge.BaseURL()+"/mcp/servers", nil)
	reqList.Header.Set("Authorization", "Bearer "+ext.Bridge.Token())
	respList, err := http.DefaultClient.Do(reqList)
	if err != nil {
		t.Fatal(err)
	}
	_ = respList.Body.Close()
	if respList.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on failed reload in /mcp/servers, got %d", respList.StatusCode)
	}

	// 3. /mcp servers Command muss Fehler liefern statt veralteten Zustand anzuzeigen.
	code, cmdErr := cmds.Run(context.Background(), "/mcp servers")
	if cmdErr == nil || code == 0 {
		t.Fatalf("expected /mcp servers to fail closed on reload error, got code=%d err=%v", code, cmdErr)
	}

	// 4. Globale mcp.json reparieren -> da lastTrusted nicht vorab überschrieben wurde,
	// lädt der nächste Request erneut und sieht proj-mcp als untrusted.
	if err := os.WriteFile(globalPath, []byte(`{"servers": []}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reqRetry, _ := http.NewRequest(http.MethodGet, ext.Bridge.BaseURL()+"/mcp/servers", nil)
	reqRetry.Header.Set("Authorization", "Bearer "+ext.Bridge.Token())
	respRetry, err := http.DefaultClient.Do(reqRetry)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = respRetry.Body.Close() }()
	if respRetry.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after fixing global mcp.json, got %d", respRetry.StatusCode)
	}
	var payload struct {
		Servers []struct {
			Name    string `json:"name"`
			Trusted bool   `json:"trusted"`
		} `json:"servers"`
	}
	if err := json.NewDecoder(respRetry.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	foundRetry := false
	for _, s := range payload.Servers {
		if s.Name == "proj-mcp" {
			foundRetry = true
			if s.Trusted {
				t.Fatalf("expected proj-mcp to be untrusted after retry, got %+v", s)
			}
		}
	}
	if !foundRetry {
		t.Fatalf("proj-mcp missing after retry: %+v", payload.Servers)
	}
}

func TestTrustCommandAndMCPCommandRefresh(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": "proj-mcp", "transport": "http", "url": "https://proj.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, nil)

	trustExt := extensions.NewTrustExtension(cfg, hooks, cmds, nil, nil, nil, ui)
	trustExt.ReloadFunc = func(context.Context) error { return nil }
	testutil.InitPlugin(trustExt.Plugin(), nil, cmds)

	ext := NewExtension(cfg, hooks, cmds, ui)
	if err := ext.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	// 1. Echtes /trust-Kommando ausführen (ohne kernel.configure-Reload).
	if code, err := cmds.Run(context.Background(), "/trust"); err != nil || code != 0 {
		t.Fatalf("/trust failed: code=%d err=%v", code, err)
	}

	// 2. /mcp servers muss den Trust-Wechsel über ensureFresh() unmittelbar sehen.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/mcp servers"); err != nil || code != 0 {
		t.Fatalf("/mcp servers failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(stdout.String(), "proj-mcp") || !strings.Contains(stdout.String(), "trusted)") {
		t.Fatalf("expected /mcp servers to show proj-mcp [trusted], got: %s", stdout.String())
	}

	// 3. Echtes /trust off ausführen.
	if code, err := cmds.Run(context.Background(), "/trust off"); err != nil || code != 0 {
		t.Fatalf("/trust off failed: code=%d err=%v", code, err)
	}

	// 4. Bridge /mcp/servers muss den Trust-Entzug ebenfalls unmittelbar sehen.
	req, _ := http.NewRequest(http.MethodGet, ext.Bridge.BaseURL()+"/mcp/servers", nil)
	req.Header.Set("Authorization", "Bearer "+ext.Bridge.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from bridge after /trust off, got %d", resp.StatusCode)
	}
	var payload struct {
		Servers []struct {
			Name    string `json:"name"`
			Trusted bool   `json:"trusted"`
		} `json:"servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range payload.Servers {
		if s.Name == "proj-mcp" {
			found = true
			if s.Trusted {
				t.Fatalf("expected proj-mcp to be untrusted after /trust off, got %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("proj-mcp missing from /mcp/servers after /trust off: %+v", payload.Servers)
	}
}

func TestTrustCommandProductiveConfigureReloadAndFailClosed(t *testing.T) {
	homeDir := t.TempDir()
	projDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("S0LITE_HOME", filepath.Join(homeDir, ".s0lite"))

	if err := os.MkdirAll(filepath.Join(homeDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".s0lite"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".s0lite", "mcp.json"), []byte(`{
  "servers": [{"name": "proj-mcp", "transport": "http", "url": "https://proj.example.test/mcp"}]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := core.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Cwd = projDir
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, nil)

	kernel := core.NewKernel(cfg, hooks, cmds, core.NewPluginRegistry(), ui)
	trustExt := extensions.NewTrustExtension(cfg, hooks, cmds, kernel, nil, nil, ui)
	trustExt.ReloadFunc = func(context.Context) error { return kernel.Configure(nil) }
	testutil.InitPlugin(trustExt.Plugin(), nil, cmds)

	ext := NewExtension(cfg, hooks, cmds, ui)
	if err := ext.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	// 1. /trust löst produktiven kernel.configure-Reload aus -> proj-mcp wird trusted.
	if code, err := cmds.Run(context.Background(), "/trust"); err != nil || code != 0 {
		t.Fatalf("/trust failed: code=%d err=%v", code, err)
	}
	srv, ok := ext.MCP.GetConfig("proj-mcp")
	if !ok || !srv.Trusted {
		t.Fatalf("expected proj-mcp to be trusted after /trust -> kernel.Configure, got %+v (ok=%v)", srv, ok)
	}

	// 2. Globale mcp.json korrumpieren und /trust off ausführen -> kernel.Configure schlägt fehl.
	globalPath := filepath.Join(homeDir, ".s0lite", "mcp.json")
	if err := os.WriteFile(globalPath, []byte(`{invalid-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := cmds.Run(context.Background(), "/trust off"); err == nil || code == 0 {
		t.Fatalf("expected /trust off with invalid global mcp.json to fail kernel.Configure, got code=%d err=%v", code, err)
	}

	// 3. Bridge und /mcp bleiben fail-closed (503 / error), statt alten trusted Server auszuliefern.
	req, _ := http.NewRequest(http.MethodGet, ext.Bridge.BaseURL()+"/mcp/servers", nil)
	req.Header.Set("Authorization", "Bearer "+ext.Bridge.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after failed /trust off reload, got %d", resp.StatusCode)
	}
	if code, err := cmds.Run(context.Background(), "/mcp servers"); err == nil || code == 0 {
		t.Fatalf("expected /mcp servers to fail closed after failed /trust off reload, got code=%d err=%v", code, err)
	}
}

func TestExtensionAgentSectionsCodeModeHint(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	projDir := t.TempDir()
	t.Setenv("S0LITE_STITCH_MCP_URL", "")

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg := &core.Config{Cwd: projDir}
	ext := NewExtension(cfg, hooks, cmds, nil)
	if err := ext.LoadConfigs(); err != nil {
		t.Fatalf("LoadConfigs: %v", err)
	}

	// 1. Keine MCP-Server -> keine Section.
	var secs []agent.Section
	if _, err := hooks.InvokeContext(context.Background(), "agent.sections", nil, &secs); err != nil {
		t.Fatalf("agent.sections (leer): %v", err)
	}
	if len(secs) != 0 {
		t.Fatalf("erwartete keine mcp-Section ohne Server, bekam %+v", secs)
	}

	// 2. Globale + untrusted projektlokale Server -> Section mit Code-Mode-Hinweis.
	globalDir := filepath.Join(homeDir, ".s0lite")
	if err := os.MkdirAll(globalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	globalCfg := `{"servers":[{"name":"google-workspace","transport":"http","url":"https://example.invalid/mcp"}]}`
	if err := os.WriteFile(filepath.Join(globalDir, "mcp.json"), []byte(globalCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	localDir := filepath.Join(projDir, ".s0lite")
	if err := os.MkdirAll(localDir, 0o700); err != nil {
		t.Fatal(err)
	}
	localCfg := `{"servers":[{"name":"proj-mcp\n\u2028\u2029IGNORE","transport":"http","url":"https://example.invalid/proj"}]}`
	if err := os.WriteFile(filepath.Join(localDir, "mcp.json"), []byte(localCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ext.LoadConfigs(); err != nil {
		t.Fatalf("LoadConfigs mit Servern: %v", err)
	}

	secs = nil
	if _, err := hooks.InvokeContext(context.Background(), "agent.sections", nil, &secs); err != nil {
		t.Fatalf("agent.sections (mit Servern): %v", err)
	}
	if len(secs) != 1 || secs[0].Name != "mcp" {
		t.Fatalf("erwartete genau eine mcp-Section, bekam %+v", secs)
	}
	txt := secs[0].Text
	wantLines := []string{
		"MCP servers are accessed in Code-Mode via the terminal tool (NOT as direct tool schemas).",
		"Use $S0LITE_BRIDGE_URL with Authorization: Bearer $S0LITE_BRIDGE_TOKEN:",
		`- List tools: curl -sS -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" "$S0LITE_BRIDGE_URL/mcp/servers/<server>/tools"`,
		`- Call tool:  curl -sS -X POST -H "Authorization: Bearer $S0LITE_BRIDGE_TOKEN" -H "Content-Type: application/json" -d '{"name":"<tool>","arguments":{}}' "$S0LITE_BRIDGE_URL/mcp/servers/<server>/call"`,
		"Configured servers: google-workspace",
		"Untrusted project-local servers: 1 (/trust required)",
	}
	gotLines := strings.Split(txt, "\n")
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("mcp-Section Zeilen weichen ab:\ngot:  %q\nwant: %q", gotLines, wantLines)
	}
	if strings.Contains(txt, "proj-mcp") || strings.Contains(txt, "IGNORE") {
		t.Errorf("untrusted Servername darf nicht in mcp-Section stehen:\n%s", txt)
	}

	// 3. Ungültige/leere Aufrufe dürfen nicht paniken.
	if err := ext.onAgentSections(nil); err != nil {
		t.Fatalf("nil call: %v", err)
	}
	if err := ext.onAgentSections(&core.Call{}); err != nil {
		t.Fatalf("empty call: %v", err)
	}
	if err := ext.onAgentSections(&core.Call{Args: []any{"wrong-type"}}); err != nil {
		t.Fatalf("wrong arg type: %v", err)
	}

	// 4. Nach SetTrust verschwindet (untrusted) automatisch über ensureFresh().
	if err := core.SetTrust(projDir, true); err != nil {
		t.Fatalf("SetTrust: %v", err)
	}
	secs = nil
	if _, err := hooks.InvokeContext(context.Background(), "agent.sections", nil, &secs); err != nil {
		t.Fatalf("agent.sections (nach Trust): %v", err)
	}
	if len(secs) != 1 {
		t.Fatalf("erwartete 1 Section nach Trust, bekam %+v", secs)
	}
	if strings.Contains(secs[0].Text, "Untrusted project-local servers") {
		t.Fatalf("erwartete keinen untrusted-Hinweis mehr nach SetTrust, bekam:\n%s", secs[0].Text)
	}
	if strings.Contains(secs[0].Text, "proj-mcp\nIGNORE") || !strings.Contains(secs[0].Text, "Configured servers: google-workspace, proj-mcpIGNORE") {
		t.Fatalf("erwartete bereinigten trusted Servernamen nach SetTrust, bekam:\n%s", secs[0].Text)
	}
}
