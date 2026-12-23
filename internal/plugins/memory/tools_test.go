package memory

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func newTestExtension(t *testing.T, advertised []string, callFn func(name string, args map[string]any) (any, error)) (*Extension, *tools.Registry) {
	t.Helper()
	var listItems []map[string]string
	for _, name := range advertised {
		listItems = append(listItems, map[string]string{"name": name})
	}
	listRaw, _ := json.Marshal(map[string]any{"tools": listItems})

	tr := &fakeTransport{
		listToolsFn: func(ctx context.Context) (json.RawMessage, error) {
			return listRaw, nil
		},
		callToolFn: func(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, err
			}
			var payload any
			var err error
			if callFn != nil {
				payload, err = callFn(p.Name, p.Arguments)
				if err != nil {
					return nil, err
				}
			} else {
				payload = map[string]any{"ok": true}
			}
			b, _ := json.Marshal(payload)
			return json.Marshal(map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(b)}},
			})
		},
	}
	mcpCli, err := mcpclient.NewClient(tr)
	if err != nil {
		t.Fatal(err)
	}
	cli := NewClient(2 * time.Second)
	if err := cli.Connect(context.Background(), mcpCli); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	cfg := DefaultConfig()
	cfg.Enabled = true
	ext := NewExtension(cfg, nil, nil, false)
	ext.Client = cli
	dir := t.TempDir()
	ext.CwdFunc = func() string { return dir }
	reg := tools.NewRegistry(nil)
	ext.RegisterTools(reg)
	return ext, reg
}

func TestRegisterToolsRequiredAndOptional(t *testing.T) {
	_, reg := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get"}, nil)
	for _, name := range []string{"memory_recall", "memory_remember", "memory_forget", "memory_list", "memory_get"} {
		if _, ok := reg.Get(name); !ok {
			t.Fatalf("expected required tool %s to be registered", name)
		}
	}
	for _, name := range []string{"memory_update", "memory_consolidate", "memory_health"} {
		if _, ok := reg.Get(name); ok {
			t.Fatalf("expected optional tool %s NOT to be registered", name)
		}
	}

	_, regFull := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get", "update", "consolidate", "health"}, nil)
	for _, name := range []string{"memory_update", "memory_consolidate", "memory_health"} {
		if _, ok := regFull.Get(name); !ok {
			t.Fatalf("expected optional tool %s to be registered", name)
		}
	}
}

func TestMemoryConsolidateForcesDryRun(t *testing.T) {
	var gotDryRun any
	_, reg := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get", "consolidate"}, func(name string, args map[string]any) (any, error) {
		if name == "consolidate" {
			gotDryRun = args["dry_run"]
		}
		return map[string]any{"dry_run": true, "proposals": []any{}}, nil
	})
	tool, ok := reg.Get("memory_consolidate")
	if !ok {
		t.Fatal("missing memory_consolidate")
	}
	res, err := tool.Run(context.Background(), map[string]any{"scope": "global", "dry_run": false})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK == nil || !*res.OK {
		t.Fatalf("expected ok result, got %+v", res)
	}
	if gotDryRun != true {
		t.Fatalf("expected dry_run=true to be forced, got %v", gotDryRun)
	}
}

func TestMemoryHealthAllowedInIsolation(t *testing.T) {
	ext, reg := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get", "health"}, func(name string, args map[string]any) (any, error) {
		return map[string]any{"ok": true, "backend": "fake", "version": "1.0"}, nil
	})
	ext.Isolate = true
	tool, _ := reg.Get("memory_health")
	res, err := tool.Run(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK == nil || !*res.OK {
		t.Fatalf("expected health to succeed in isolation, got %+v", res)
	}
}

func TestMemoryRememberEnforcesWriteGate(t *testing.T) {
	called := false
	ext, reg := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get"}, func(name string, args map[string]any) (any, error) {
		called = true
		return map[string]any{"id": "1"}, nil
	})
	ext.Config.WritePolicy = WritePolicyConfirm
	ext.Interactive = false
	tool, _ := reg.Get("memory_remember")
	res, err := tool.Run(context.Background(), map[string]any{"content": "test", "scope": "global"})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK == nil || *res.OK {
		t.Fatalf("expected write gate to reject non-interactive confirm, got %+v", res)
	}
	if called {
		t.Fatal("adapter remember should not have been called when write gate rejected")
	}
	if !strings.Contains(res.Text, ErrPermissionDenied) {
		t.Fatalf("expected permission_denied, got %s", res.Text)
	}
}

func TestShouldShowDreamReminder(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	tests := []struct {
		name string
		ts   string
		days int
		want bool
	}{
		{"older than interval", now.Add(-8 * 24 * time.Hour).Format(time.RFC3339), 7, true},
		{"exact boundary", now.Add(-7 * 24 * time.Hour).Format(time.RFC3339), 7, false},
		{"newer than interval", now.Add(-6 * 24 * time.Hour).Format(time.RFC3339), 7, false},
		{"empty timestamp", "", 7, false},
		{"invalid timestamp", "not-a-date", 7, false},
		{"disabled interval", now.Add(-30 * 24 * time.Hour).Format(time.RFC3339), 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ext, _ := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get", "health"}, func(name string, args map[string]any) (any, error) {
				return map[string]any{"ok": true, "last_consolidated_at": tc.ts}, nil
			})
			ext.Config.ConsolidateReminderDays = tc.days
			msg, ok := ext.ShouldShowDreamReminder(context.Background(), nowFn)
			if ok != tc.want {
				t.Fatalf("want %v, got %v (msg=%q)", tc.want, ok, msg)
			}
			if tc.want && msg == "" {
				t.Fatal("expected non-empty reminder message")
			}
		})
	}
}
