package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	mcpplugin "github.com/Sternrassler/s0lite/internal/plugins/mcp"
	"github.com/Sternrassler/s0lite/internal/plugins/memory"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func buildMemoryMarkdownAdapter(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "memory-mcp-markdown")
	cmd := exec.Command("go", "build", "-o", binPath, "../../examples/memory-mcp-markdown")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build memory-mcp-markdown failed: %v\n%s", err, string(out))
	}
	return binPath
}

func runToolJSON(t *testing.T, reg *tools.Registry, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args for %s: %v", name, err)
	}
	res := reg.Run(context.Background(), llm.ToolCall{
		ID:   "tc-" + name,
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      name,
			Arguments: string(rawArgs),
		},
	})
	if res.OK != nil && !*res.OK {
		return nil, res.Text
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(res.Text), &decoded); err != nil {
		t.Fatalf("tool %s returned non-JSON: %q (%v)", name, res.Text, err)
	}
	return decoded, res.Text
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryE2ESmokeViaExecuteWithRegistries(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	work := t.TempDir()
	root := t.TempDir()
	source := t.TempDir()

	if err := os.WriteFile(filepath.Join(source, "legacy.md"), []byte("Legacy Architektur Entscheidungsnotiz"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeJSONFile(t, filepath.Join(home, "config", ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled":         true,
			"server":          "memory",
			"write_policy":    "confirm",
			"timeout_seconds": 10,
		},
	})
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   adapterBin,
				"args":      []string{"--root", root, "--source", source},
			},
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_ISOLATE", "0")
	t.Chdir(work)

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/memory\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("executeWithRegistries exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	errOut := stderr.String()
	if strings.Contains(errOut, "Memory-Adapter konnte nicht gestartet werden") {
		t.Fatalf("unexpected memory adapter start warning: %q", errOut)
	}
	for _, want := range []string{
		"memory: enabled=true server=memory write_policy=confirm isolate=false",
		"memory_recall",
		"memory_remember",
		"memory_forget",
		"memory_list",
		"memory_get",
		"memory_update",
		"memory_consolidate",
		"memory_health",
		"memory-mcp-markdown",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in /memory output:\nstdout=%q\nstderr=%q", want, out, errOut)
		}
	}
	if strings.Contains(out, "error:") {
		t.Fatalf("unexpected error line in /memory output: %q", out)
	}
}

func TestMemoryE2ESmokeWrongMCPServersFormatSurfacesError(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	work := t.TempDir()
	root := t.TempDir()

	writeJSONFile(t, filepath.Join(home, "config", ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled":         true,
			"server":          "memory",
			"write_policy":    "confirm",
			"timeout_seconds": 10,
		},
	})
	// Reproduziert exakt das fehlerhafte mcpServers-Format (statt servers[] + transport).
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"mcpServers": map[string]any{
			"memory": map[string]any{
				"command": adapterBin,
				"args":    []string{"--root", root},
			},
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_ISOLATE", "0")
	t.Chdir(work)

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/memory\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("executeWithRegistries exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stderr.String(), "not found in mcp.json") {
		t.Fatalf("expected stderr warning mentioning 'not found in mcp.json', got %q", stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"memory: enabled=true server=memory write_policy=confirm isolate=false",
		"error:",
		"not found in mcp.json",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in /memory output when mcp.json uses mcpServers:\nstdout=%q\nstderr=%q", want, out, stderr.String())
		}
	}
}

func TestMemoryE2ESmokeFullLifecycleAndBoundaries(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	work := t.TempDir()
	root := t.TempDir()
	source := t.TempDir()

	legacyFile := filepath.Join(source, "legacy.md")
	legacyContent := "Altbestand Token Smoke42"
	if err := os.WriteFile(legacyFile, []byte(legacyContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Global confirm, repo auto -> darf niemals auf auto hochgestuft werden!
	writeJSONFile(t, filepath.Join(home, "config", ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled":         true,
			"server":          "memory",
			"write_policy":    "confirm",
			"timeout_seconds": 10,
		},
	})
	writeJSONFile(t, filepath.Join(work, ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"write_policy": "auto",
		},
	})
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   adapterBin,
				"args":      []string{"--root", root, "--source", source},
			},
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Chdir(work)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, nil)
	cfg, err := core.NewConfigWithHooks(work, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	memCfg := memory.LoadConfig(cfg, work)
	if !memCfg.Enabled || memCfg.Server != "memory" {
		t.Fatalf("unexpected memCfg: %+v", memCfg)
	}
	if memCfg.WritePolicy != memory.WritePolicyConfirm {
		t.Fatalf("repo auto must never escalate global confirm, got %q", memCfg.WritePolicy)
	}

	mcpExt := mcpplugin.NewExtension(cfg, hooks, cmds, ui)
	memExt := memory.NewExtension(memCfg, mcpExt, ui, false)
	memExt.Interactive = true
	memExt.Confirm = func(_ memory.WriteRequest) bool { return true }
	memExt.Reserve()
	if err := mcpExt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mcpExt.Close(ctx)
	}()

	// Reservierter Server darf nicht in der generischen MCP-Bridge auftauchen.
	for _, s := range mcpExt.MCP.ListServers() {
		if s.Name == "memory" {
			t.Fatalf("reserved memory server leaked into generic MCP manager")
		}
	}

	if err := memExt.Start(context.Background()); err != nil {
		t.Fatalf("memExt.Start failed: %v", err)
	}
	defer func() { _ = memExt.Close() }()

	reg := tools.NewRegistry(hooks)
	memExt.RegisterTools(reg)
	memExt.RegisterCommand(cmds)

	// /memory Command
	if code, err := cmds.Run(context.Background(), "/memory"); err != nil || code != 0 {
		t.Fatalf("/memory failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(stdout.String(), "memory-mcp-markdown") {
		t.Fatalf("/memory missing health backend: %q", stdout.String())
	}

	// health
	health, raw := runToolJSON(t, reg, "memory_health", map[string]any{})
	if health["backend"] != "memory-mcp-markdown" {
		t.Fatalf("unexpected memory_health: %s", raw)
	}

	// recall findet Read-Only-Quelle
	recRO, raw := runToolJSON(t, reg, "memory_recall", map[string]any{"query": "Smoke42", "scope": "global", "limit": 10})
	itemsRO, ok := recRO["items"].([]any)
	if !ok || len(itemsRO) != 1 {
		t.Fatalf("expected 1 read-only item, got %s", raw)
	}
	roMap := itemsRO[0].(map[string]any)
	roID, _ := roMap["id"].(string)
	if !strings.HasPrefix(roID, "ro-") {
		t.Fatalf("expected ro- prefix for legacy source item, got %q", roID)
	}

	// Read-Only-Quelle darf weder geändert noch gelöscht werden.
	if _, errText := runToolJSON(t, reg, "memory_update", map[string]any{"id": roID, "scope": "global", "content": "mutated"}); errText == "" {
		t.Fatal("expected error updating read-only item")
	}
	if _, errText := runToolJSON(t, reg, "memory_forget", map[string]any{"id": roID, "scope": "global"}); errText == "" {
		t.Fatal("expected error forgetting read-only item")
	}

	// Write-Gate bei Ablehnung blockiert remember.
	memExt.Confirm = func(_ memory.WriteRequest) bool { return false }
	if _, errText := runToolJSON(t, reg, "memory_remember", map[string]any{"content": "darf nicht gespeichert werden", "scope": "global"}); !strings.Contains(errText, "abgelehnt") && errText == "" {
		t.Fatalf("expected write gate denial, got %q", errText)
	}
	memExt.Confirm = func(_ memory.WriteRequest) bool { return true }

	// remember schreibt in --root
	rem, raw := runToolJSON(t, reg, "memory_remember", map[string]any{"content": "Zentrale Rauchtest Notiz Alpha99", "scope": "global", "kind": "semantic", "tags": []string{"smoke"}})
	itemObj, ok := rem["item"].(map[string]any)
	if !ok {
		t.Fatalf("remember missing item: %s", raw)
	}
	newID, _ := itemObj["id"].(string)
	if newID == "" || strings.HasPrefix(newID, "ro-") {
		t.Fatalf("unexpected writable id: %q", newID)
	}

	// get
	got, raw := runToolJSON(t, reg, "memory_get", map[string]any{"id": newID, "scope": "global"})
	gotItem, ok := got["item"].(map[string]any)
	if !ok || !strings.Contains(gotItem["content"].(string), "Alpha99") {
		t.Fatalf("memory_get mismatch: %s", raw)
	}

	// list enthält Altbestand + neuen Eintrag
	listRes, raw := runToolJSON(t, reg, "memory_list", map[string]any{"scope": "global", "limit": 20})
	if items, _ := listRes["items"].([]any); len(items) < 2 {
		t.Fatalf("expected >=2 items in memory_list, got %s", raw)
	}

	// update
	upd, raw := runToolJSON(t, reg, "memory_update", map[string]any{"id": newID, "scope": "global", "content": "Zentrale Rauchtest Notiz Beta77"})
	updItem, ok := upd["item"].(map[string]any)
	if !ok || !strings.Contains(updItem["content"].(string), "Beta77") {
		t.Fatalf("memory_update mismatch: %s", raw)
	}

	// consolidate strikt dry_run=true
	cons, raw := runToolJSON(t, reg, "memory_consolidate", map[string]any{"scope": "global"})
	if cons["dry_run"] != true {
		t.Fatalf("expected consolidate dry_run=true, got %s", raw)
	}

	// forget
	fgt, raw := runToolJSON(t, reg, "memory_forget", map[string]any{"id": newID, "scope": "global"})
	if fgt["deleted"] != true {
		t.Fatalf("expected memory_forget deleted=true, got %s", raw)
	}

	// Read-Only-Quelldatei ist bit-identisch geblieben.
	afterLegacy, err := os.ReadFile(legacyFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterLegacy) != legacyContent {
		t.Fatalf("read-only source modified: got %q, want %q", string(afterLegacy), legacyContent)
	}
}

func TestMemoryE2ESmokeProjectLocalRequiresTrust(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	work := t.TempDir()
	root := t.TempDir()

	writeJSONFile(t, filepath.Join(home, "config", ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled": true,
			"server":  "memory",
		},
	})
	writeJSONFile(t, filepath.Join(work, ".s0lite", "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   adapterBin,
				"args":      []string{"--root", root},
			},
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Chdir(work)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, nil)
	cfg, err := core.NewConfigWithHooks(work, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	memCfg := memory.LoadConfig(cfg, work)
	mcpExt := mcpplugin.NewExtension(cfg, hooks, cmds, ui)
	memExt := memory.NewExtension(memCfg, mcpExt, ui, false)
	memExt.Reserve()
	if err := mcpExt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mcpExt.Close(ctx)
	}()

	err = memExt.Start(context.Background())
	if err == nil {
		_ = memExt.Close()
		t.Fatal("expected permission_denied for untrusted project-local memory server")
	}
	if !strings.Contains(err.Error(), "/trust") {
		t.Fatalf("expected /trust error, got %v", err)
	}
}

func TestMemoryE2ESmokeGlobalAutoWritePolicyAndRepoTightening(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	globalCfgPath := filepath.Join(home, "config", ".s0lite", "config.json")
	writeJSONFile(t, globalCfgPath, map[string]any{
		"memory": map[string]any{
			"enabled":      true,
			"server":       "memory",
			"write_policy": "auto",
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Chdir(work)

	cfg, err := core.NewConfigWithHooks(work, "", core.NewHookRegistry())
	if err != nil {
		t.Fatal(err)
	}
	memCfg := memory.LoadConfig(cfg, work)
	if memCfg.WritePolicy != memory.WritePolicyAuto {
		t.Fatalf("expected global write_policy=auto from config/.s0lite/config.json, got %q", memCfg.WritePolicy)
	}

	// Repo-lokales confirm verschärft globales auto.
	writeJSONFile(t, filepath.Join(work, ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"write_policy": "confirm",
		},
	})
	cfg2, err := core.NewConfigWithHooks(work, "", core.NewHookRegistry())
	if err != nil {
		t.Fatal(err)
	}
	memCfg2 := memory.LoadConfig(cfg2, work)
	if memCfg2.WritePolicy != memory.WritePolicyConfirm {
		t.Fatalf("expected repo confirm to tighten global auto, got %q", memCfg2.WritePolicy)
	}
}

func TestMemoryE2ESmokeReserveActiveWhenDisabled(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	writeJSONFile(t, filepath.Join(home, "config", ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled": false,
			"server":  "memory",
		},
	})
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   "/bin/true",
			},
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Chdir(work)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	ui := core.NewUI(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, nil)
	cfg, err := core.NewConfigWithHooks(work, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	mcpExt := mcpplugin.NewExtension(cfg, hooks, cmds, ui)
	memExt := memory.NewExtension(memory.LoadConfig(cfg, work), mcpExt, ui, false)
	memExt.Reserve()
	if err := mcpExt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mcpExt.Close(ctx)
	}()
	for _, s := range mcpExt.MCP.ListServers() {
		if s.Name == "memory" {
			t.Fatal("reserved memory server leaked into generic MCP manager while disabled")
		}
	}

	var mcpOut bytes.Buffer
	disabledUI := core.NewUI(strings.NewReader(""), &mcpOut, &bytes.Buffer{}, nil)
	mcpExt.UI = disabledUI
	mcpCmd, ok := cmds.Find("mcp")
	if !ok {
		t.Fatal("expected /mcp command to be registered")
	}
	if code, err := mcpCmd.Run(context.Background(), "servers"); err != nil || code != 0 {
		t.Fatalf("/mcp servers failed: code=%d err=%v", code, err)
	}
	if got := mcpOut.String(); !strings.Contains(got, "- memory (stdio, reserved: memory)") {
		t.Fatalf("expected disabled reserved server in /mcp servers output, got %q", got)
	}
}

func TestMemoryE2ESmokeInfoAndMCPServersVisibility(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	work := t.TempDir()
	root := t.TempDir()
	source1 := t.TempDir()
	source2 := t.TempDir()

	writeJSONFile(t, filepath.Join(home, "config", ".s0lite", "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled":      true,
			"server":       "memory",
			"write_policy": "confirm",
		},
	})
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   adapterBin,
				"args": []string{
					"--root", root,
					"--source", source1,
					"--source=" + source2,
				},
			},
			{
				"name":      "other",
				"transport": "http",
				"url":       "http://127.0.0.1:1/mcp",
			},
		},
	})

	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_ISOLATE", "0")
	t.Chdir(work)

	runCLI := func(argv ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := executeWithRegistries(
			context.Background(),
			argv,
			strings.NewReader(""),
			&stdout,
			&stderr,
			nil,
			core.NewHookRegistry(),
			core.NewCommandRegistry(),
			core.NewPluginRegistry(),
		)
		if code != 0 {
			t.Fatalf("executeWithRegistries(%v) exit=%d stderr=%q stdout=%q", argv, code, stderr.String(), stdout.String())
		}
		return stdout.String()
	}

	infoOut := runCLI("/info")
	for _, want := range []string{
		"Memory:",
		"  Enabled: true",
		"  Server: memory",
		"  Write policy: confirm",
		"  Isolate: false",
		"memory_recall",
		"memory_remember",
		"memory_forget",
		"memory_list",
		"memory_get",
		"memory_update",
		"memory_consolidate",
		"memory_health",
		"  Directories:",
		"    " + root + " (read-write)",
		"    " + source1 + " (read-only)",
		"    " + source2 + " (read-only)",
	} {
		if !strings.Contains(infoOut, want) {
			t.Fatalf("missing %q in /info output:\n%s", want, infoOut)
		}
	}

	mcpOut := runCLI("/mcp", "servers")
	for _, want := range []string{
		"- other (http, trusted)",
		"- memory (stdio, reserved: memory)",
	} {
		if !strings.Contains(mcpOut, want) {
			t.Fatalf("missing %q in /mcp servers output:\n%s", want, mcpOut)
		}
	}
}

func TestMemoryE2ESmokeHarnessPreloadAndORRecall(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "brain")
	work := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_ISOLATE", "0")
	t.Chdir(work)

	cfgDir := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   adapterBin,
				"args":      []string{"--root", root},
			},
		},
	})
	writeJSONFile(t, filepath.Join(cfgDir, "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled":      true,
			"server":       "memory",
			"write_policy": "auto",
			"preload": map[string]any{
				"enabled":      true,
				"token_budget": 1000,
			},
		},
	})

	ui := core.NewUI(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, nil)
	hooks := core.NewHookRegistry()
	cfg, err := core.NewConfigWithHooks(work, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	mcpExt := mcpplugin.NewExtension(cfg, hooks, core.NewCommandRegistry(), ui)
	memCfg := memory.LoadConfig(cfg, work)
	if !memCfg.Preload.Enabled {
		t.Fatalf("expected preload enabled, got %+v", memCfg)
	}
	memExt := memory.NewExtension(memCfg, mcpExt, ui, false)
	memExt.CwdFunc = func() string { return work }
	memExt.Reserve()
	if err := mcpExt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mcpExt.Close(context.Background()) }()
	if err := memExt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = memExt.Close() }()

	reg := tools.NewRegistry(hooks)
	memExt.RegisterTools(reg)
	memExt.RegisterHooks(hooks)

	// Speichere prozedurale CI/CD-Regel mit Tags
	rem, rawRem := runToolJSON(t, reg, "memory_remember", map[string]any{
		"scope":   "global",
		"kind":    "procedural",
		"tags":    []string{"ci", "release"},
		"content": "Nach jedem autorisierten Push, PR-Merge oder Release die CI-Checks selbststaendig bis zum Abschluss ueberwachen.",
	})
	if rem == nil || rem["item"] == nil {
		t.Fatalf("memory_remember failed: %s", rawRem)
	}

	// Hook muss <memory>-Harness + vorab geladene prozedurale Regel enthalten
	var sections []agent.Section
	if err := func() error {
		_, err := hooks.Invoke("agent.sections", func(*core.Call) (any, error) { return nil, nil }, &sections)
		return err
	}(); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, s := range sections {
		if s.Name == "memory" {
			found = true
			if !strings.Contains(s.Text, "Long-term memory is active.") {
				t.Fatalf("missing harness text in memory section: %q", s.Text)
			}
			if !strings.Contains(s.Text, "CI-Checks selbststaendig") {
				t.Fatalf("missing preloaded procedural rule in memory section: %q", s.Text)
			}
		}
	}
	if !found {
		t.Fatalf("memory section missing: %+v", sections)
	}

	// Multi-Word-OR-Recall findet die Regel auch bei nicht exakt passender Query
	rec, rawRec := runToolJSON(t, reg, "memory_recall", map[string]any{
		"scope": "global",
		"query": "ueberwachen release unbekannt",
	})
	if rec == nil || rec["items"] == nil {
		t.Fatalf("memory_recall failed: %s", rawRec)
	}
	items, _ := rec["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("expected OR-scored recall hit, got %+v", rec)
	}
}

func TestMemoryE2ESmokeSessionEndSummary(t *testing.T) {
	adapterBin := buildMemoryMarkdownAdapter(t)
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "brain")
	work := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_ISOLATE", "0")
	t.Chdir(work)

	cfgDir := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(home, "mcp.json"), map[string]any{
		"servers": []map[string]any{
			{
				"name":      "memory",
				"transport": "stdio",
				"command":   adapterBin,
				"args":      []string{"--root", root},
			},
		},
	})
	writeJSONFile(t, filepath.Join(cfgDir, "config.json"), map[string]any{
		"memory": map[string]any{
			"enabled":         true,
			"server":          "memory",
			"write_policy":    "auto",
			"session_summary": true,
			"preload": map[string]any{
				"enabled":      true,
				"token_budget": 1000,
			},
		},
	})

	ui := core.NewUI(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, nil)
	hooks := core.NewHookRegistry()
	cfg, err := core.NewConfigWithHooks(work, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	mcpExt := mcpplugin.NewExtension(cfg, hooks, core.NewCommandRegistry(), ui)
	memCfg := memory.LoadConfig(cfg, work)
	if !memCfg.SessionSummary {
		t.Fatalf("expected session_summary=true, got %+v", memCfg)
	}
	memExt := memory.NewExtension(memCfg, mcpExt, ui, false)
	memExt.CwdFunc = func() string { return work }
	memExt.Reserve()
	if err := mcpExt.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mcpExt.Close(context.Background()) }()
	if err := memExt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = memExt.Close() }()

	reg := tools.NewRegistry(hooks)
	memExt.RegisterTools(reg)
	memExt.RegisterHooks(hooks)

	ok, err := memExt.RecordSessionSummary(context.Background(), "sess-e2e-1234", "Session End E2E", 2, time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC))
	if err != nil || !ok {
		t.Fatalf("RecordSessionSummary failed: ok=%v err=%v", ok, err)
	}

	// Abrufbar per memory_recall im project-Scope
	rec, rawRec := runToolJSON(t, reg, "memory_recall", map[string]any{
		"scope": "project",
		"query": "Session End E2E",
	})
	items, _ := rec["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("expected episodic summary in recall, got %s", rawRec)
	}

	// Nicht im procedural-Preload enthalten
	hints := memExt.StartupHints(context.Background(), nil)
	if strings.Contains(hints, "Session End E2E") {
		t.Fatalf("episodic session summary must not leak into procedural preload: %q", hints)
	}
}
