package mcpplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestReserveServerBlocksGenericLifecycleAndBridge(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("S0LITE_HOME", home)
	t.Chdir(cwd)

	globalCfg := map[string]any{
		"servers": []map[string]any{
			{
				"name":      "mem",
				"transport": "stdio",
				"command":   "/bin/true",
			},
			{
				"name":      "public",
				"transport": "stdio",
				"command":   "/bin/true",
			},
		},
	}
	raw, err := json.Marshal(globalCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "mcp.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	ext := NewExtension(nil, core.NewHookRegistry(), core.NewCommandRegistry(), nil)
	ext.ReserveServerFor("mem", "reserved")

	if !ext.IsReserved("mem") {
		t.Fatal("expected mem to be reserved")
	}
	if ext.IsReserved("public") {
		t.Fatal("did not expect public to be reserved")
	}

	if err := ext.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = ext.Close(context.Background()) }()

	// Generischer MCP-Manager darf den reservierten Server nicht enthalten.
	for _, s := range ext.MCP.ListServers() {
		if s.Name == "mem" {
			t.Fatalf("reserved server %q must not be registered in generic MCP manager", s.Name)
		}
	}

	// ResolveReservedServer liefert die aufgelöste Definition.
	rcfg, ok, err := ext.ResolveReservedServer("mem")
	if err != nil {
		t.Fatalf("ResolveReservedServer failed: %v", err)
	}
	if !ok {
		t.Fatal("expected reserved server config for mem")
	}
	if rcfg.Name != "mem" || rcfg.ProjectLocal {
		t.Fatalf("unexpected reserved config: %+v", rcfg)
	}

	// Bridge listet den reservierten Server nicht.
	baseURL := ext.Bridge.BaseURL()
	token := ext.Bridge.Token()
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/mcp/servers", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /mcp/servers failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp/servers status = %d, want 200", resp.StatusCode)
	}
	var listResp struct {
		Servers []struct {
			Name string `json:"name"`
		} `json:"servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	for _, s := range listResp.Servers {
		if s.Name == "mem" {
			t.Fatal("reserved server mem must not appear in bridge server list")
		}
	}

	// Bridge blockt /tools und /call für reservierten Server mit 403.
	reqTools, _ := http.NewRequest(http.MethodGet, baseURL+"/mcp/servers/mem/tools", nil)
	reqTools.Header.Set("Authorization", "Bearer "+token)
	respTools, err := http.DefaultClient.Do(reqTools)
	if err != nil {
		t.Fatalf("GET /mcp/servers/mem/tools failed: %v", err)
	}
	_ = respTools.Body.Close()
	if respTools.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /mcp/servers/mem/tools status = %d, want 403", respTools.StatusCode)
	}

	reqCall, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp/servers/mem/call", bytes.NewBufferString(`{"tool":"recall","arguments":{}}`))
	reqCall.Header.Set("Authorization", "Bearer "+token)
	reqCall.Header.Set("Content-Type", "application/json")
	respCall, err := http.DefaultClient.Do(reqCall)
	if err != nil {
		t.Fatalf("POST /mcp/servers/mem/call failed: %v", err)
	}
	_ = respCall.Body.Close()
	if respCall.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /mcp/servers/mem/call status = %d, want 403", respCall.StatusCode)
	}
}
