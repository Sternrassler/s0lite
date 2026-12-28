package stats_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/plugins/stats"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func TestStatsHookIntegrationAllKinds(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "stats", "counters.json")
	hooks := core.NewHookRegistry()
	cfg, _ := core.DefaultConfig()
	ext := stats.NewExtension(cfg, hooks, nil)
	ext.Store = stats.NewStore(storePath)
	testutil.InitPlugin(ext.Plugin(), hooks, nil)

	// 1. tools.finish records tool calls (ok and error)
	okTrue, okFalse := true, false
	_, err := hooks.Invoke("tools.finish", nil, &tools.Step{Tool: "terminal", OK: &okTrue, Duration: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = hooks.Invoke("tools.finish", nil, &tools.Step{Tool: "web_search", OK: &okFalse, Duration: 40 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	// 2. stats.record records plugins and MCP calls
	for _, plug := range []string{"s0lite/voice", "s0lite/goal", "s0lite/update", "s0lite/image"} {
		if _, err := hooks.Invoke("stats.record", nil, "plugin", plug, true, 10*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hooks.Invoke("stats.record", nil, "mcp", "google-workspace/list_events", true, 220*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.Invoke("stats.record", nil, "mcp", "google-workspace/list_events", false, 80*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	// 3. Verify file permissions are 0600
	fi, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("expected counters.json to exist: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	// 4. Verify all rows across kinds
	_, allRows, err := ext.Store.Query("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(allRows) != 7 {
		t.Fatalf("expected 7 rows, got %d: %+v", len(allRows), allRows)
	}

	_, mcpRows, err := ext.Store.Query("", "mcp")
	if err != nil {
		t.Fatal(err)
	}
	if len(mcpRows) != 1 || mcpRows[0].Count != 2 || mcpRows[0].Errors != 1 || mcpRows[0].DurationMs != 300 {
		t.Fatalf("unexpected mcp rows: %+v", mcpRows)
	}

	// 5. Verify stats.enabled: false suppresses recording
	disDir := t.TempDir()
	cfgPath := filepath.Join(disDir, ".s0lite", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"stats":{"enabled":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	disCfg, err := core.NewConfig(disDir, filepath.Join(disDir, ".s0lite"))
	if err != nil {
		t.Fatal(err)
	}
	ext.Config = disCfg
	_, _ = hooks.Invoke("stats.record", nil, "plugin", "s0lite/disabled_test", true, time.Millisecond)
	_, afterRows, err := ext.Store.Query("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterRows) != 7 {
		t.Fatalf("expected recording suppressed when stats.enabled=false, got %d rows", len(afterRows))
	}
}

func TestStatsCLIE2E(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "s0lite")
	build := exec.Command("go", "build", "-o", bin, "../../../cmd/s0lite")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	home := filepath.Join(tmp, "s0lite-home")
	cfgDir := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "S0LITE_SESSION=") || strings.HasPrefix(kv, "S0LITE_HOME=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env,
			"S0LITE_HOME="+home,
			"S0LITE_ISOLATE=1",
		)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("s0lite %v failed: %v\nstdout: %s\nstderr: %s", args, err, out.String(), errBuf.String())
		}
		return out.String()
	}

	// 1. Empty store
	out := run("stats")
	if !strings.Contains(out, "(no entries)") {
		t.Fatalf("expected empty stats output, got:\n%s", out)
	}

	// 2. Seed store with current month and prior year month
	nowUTC := time.Now().UTC()
	curMonth := nowUTC.Format("2006-01")
	curYear := nowUTC.Format("2006")
	prevYear := nowUTC.AddDate(-1, 0, 0).Format("2006")
	statsDir := filepath.Join(home, "stats")
	if err := os.MkdirAll(statsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	seed := stats.StoreData{
		Version: 1,
		Monthly: map[string]stats.Bucket{
			curMonth: {
				"tool:terminal":              {Count: 5, Errors: 1, DurationMs: 500},
				"plugin:s0lite/voice":        {Count: 3, Errors: 0, DurationMs: 900},
				"mcp:google-workspace/gmail": {Count: 2, Errors: 0, DurationMs: 400},
			},
			prevYear + "-11": {
				"tool:terminal": {Count: 10, Errors: 2, DurationMs: 1000},
			},
			prevYear + "-12": {
				"plugin:s0lite/goal": {Count: 4, Errors: 0, DurationMs: 40},
			},
		},
	}
	raw, err := json.MarshalIndent(seed, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statsDir, "counters.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Default = current month
	curOut := run("stats")
	if !strings.Contains(curOut, curMonth) || !strings.Contains(curOut, "terminal") || strings.Contains(curOut, "goal") {
		t.Fatalf("unexpected current month output:\n%s", curOut)
	}

	// 4. Year query triggers rollup of 2025-11 + 2025-12
	yrJSON := run("stats", prevYear, "--json")
	var yrPayload struct {
		Period string      `json:"period"`
		Rows   []stats.Row `json:"rows"`
	}
	if err := json.Unmarshal([]byte(yrJSON), &yrPayload); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, yrJSON)
	}
	if yrPayload.Period != prevYear || len(yrPayload.Rows) != 2 {
		t.Fatalf("unexpected 2025 payload: %+v", yrPayload)
	}

	// 5. Verify yearly rollup persisted in counters.json
	afterRaw, err := os.ReadFile(filepath.Join(statsDir, "counters.json"))
	if err != nil {
		t.Fatal(err)
	}
	var afterData stats.StoreData
	if err := json.Unmarshal(afterRaw, &afterData); err != nil {
		t.Fatal(err)
	}
	if len(afterData.Yearly[prevYear]) != 2 {
		t.Fatalf("expected 2025 rolled up into yearly map, got: %+v", afterData)
	}

	// 6. Filter by --kind mcp
	mcpOut := run("stats", "--kind", "mcp")
	if !strings.Contains(mcpOut, "google-workspace/gmail") || strings.Contains(mcpOut, "terminal") {
		t.Fatalf("unexpected mcp filter output:\n%s", mcpOut)
	}

	// 7. Range query 2025..2026
	rangeJSON := run("stats", prevYear+".."+curYear, "--kind", "tool", "--json")
	var rangePayload struct {
		Period string      `json:"period"`
		Rows   []stats.Row `json:"rows"`
	}
	if err := json.Unmarshal([]byte(rangeJSON), &rangePayload); err != nil {
		t.Fatalf("invalid range json: %v\n%s", err, rangeJSON)
	}
	if len(rangePayload.Rows) != 1 || rangePayload.Rows[0].Count != 15 {
		t.Fatalf("expected 15 terminal calls in 2025..2026, got: %+v", rangePayload)
	}

	// 8. Reset clears store
	resetOut := run("stats", "reset")
	if !strings.Contains(resetOut, "reset") {
		t.Fatalf("unexpected reset output: %s", resetOut)
	}
	emptyAfter := run("stats")
	if !strings.Contains(emptyAfter, "(no entries)") {
		t.Fatalf("expected empty store after reset, got:\n%s", emptyAfter)
	}
}
