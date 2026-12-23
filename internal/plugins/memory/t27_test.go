package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestT27ForgetHistoryRetainedFixture prüft per Datei-Fixture (stale Index,
// Git-Historie allein, Journal allein), dass ValidateForgetResult den Vertrag
// für history_retained=true korrekt validiert und im Adapter-Result erhalten bleibt.
func TestT27ForgetHistoryRetainedFixture(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, dir string)
		response ForgetResult
		wantErr  bool
	}{
		{
			name: "stale_index_removed_from_active_store_with_git_history",
			setup: func(t *testing.T, dir string) {
				_ = os.WriteFile(filepath.Join(dir, "index.json"), []byte(`{"entries":[{"id":"m1","stale":true}]}`), 0o600)
				_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o700)
			},
			response: ForgetResult{ID: "m1", Deleted: true, HistoryRetained: true},
			wantErr:  false,
		},
		{
			name: "git_alone_retains_history",
			setup: func(t *testing.T, dir string) {
				_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o700)
			},
			response: ForgetResult{ID: "m2", Deleted: true, HistoryRetained: true},
			wantErr:  false,
		},
		{
			name: "journal_alone_retains_history",
			setup: func(t *testing.T, dir string) {
				_ = os.WriteFile(filepath.Join(dir, "journal.log"), []byte("remember m3\nforget m3\n"), 0o600)
			},
			response: ForgetResult{ID: "m3", Deleted: true, HistoryRetained: true},
			wantErr:  false,
		},
		{
			name: "mismatched_id_rejected",
			setup: func(t *testing.T, dir string) {
				_ = os.WriteFile(filepath.Join(dir, "journal.log"), []byte("forget m4\n"), 0o600)
			},
			response: ForgetResult{ID: "other", Deleted: true, HistoryRetained: true},
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)

			ext, reg := newTestExtension(t, []string{"recall", "remember", "forget", "list", "get"}, func(name string, args map[string]any) (any, error) {
				return tc.response, nil
			})
			ext.Config.WritePolicy = WritePolicyAuto
			ext.CwdFunc = func() string { return dir }

			tool, ok := reg.Get("memory_forget")
			if !ok {
				t.Fatal("missing memory_forget")
			}
			targetID := tc.response.ID
			if tc.wantErr {
				targetID = "m4"
			}
			res, err := tool.Run(context.Background(), map[string]any{"id": targetID, "scope": "global"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr {
				if res.OK != nil && *res.OK {
					t.Fatalf("expected error for %s, got ok=%v text=%s", tc.name, *res.OK, res.Text)
				}
				return
			}
			if res.OK == nil || !*res.OK {
				t.Fatalf("expected ok for %s, got %+v", tc.name, res)
			}
			var got ForgetResult
			if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if !got.HistoryRetained {
				t.Fatalf("expected history_retained=true, got %+v", got)
			}
		})
	}
}
