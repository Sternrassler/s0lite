package shellguard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAnalyzeTerminalCommandCoreCases(t *testing.T) {
	tests := []struct {
		name         string
		cmd          string
		wantDelivery bool
		wantBlock    bool
	}{
		{name: "read-only git status", cmd: "git status", wantDelivery: false, wantBlock: false},
		{name: "git push delivery", cmd: "git push origin main", wantDelivery: true, wantBlock: false},
		{name: "gh pr create delivery", cmd: "gh pr create --title test --body ok", wantDelivery: true, wantBlock: false},
		{name: "quoted non-delivery echo", cmd: `echo "git push origin main"`, wantDelivery: false, wantBlock: false},
		{name: "dynamic command substitution blocked", cmd: "git $(echo push) origin main", wantDelivery: false, wantBlock: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			intent, blockReason := AnalyzeTerminalCommand(tc.cmd)
			if tc.wantBlock {
				if blockReason == "" {
					t.Fatalf("expected blockReason for %q, got empty (intent=%+v)", tc.cmd, intent)
				}
				return
			}
			if blockReason != "" {
				t.Fatalf("unexpected blockReason for %q: %s", tc.cmd, blockReason)
			}
			if (intent != nil) != tc.wantDelivery {
				t.Fatalf("delivery=%v, want %v for %q", intent != nil, tc.wantDelivery, tc.cmd)
			}
		})
	}
}

func TestHasRelativeCdAndApplyPhysicalDirChanges(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	intent := &DeliveryIntent{
		DirChanges: []DirChange{{Path: "sub", IsCd: true}},
	}
	if !HasRelativeCd(intent) {
		t.Fatal("expected HasRelativeCd=true")
	}
	resolved, errMsg := ApplyPhysicalDirChanges(base, intent.DirChanges, "git push")
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if filepath.Base(resolved) != "sub" {
		t.Fatalf("resolved=%q, want suffix sub", resolved)
	}
}
