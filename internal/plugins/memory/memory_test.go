package memory

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveWritePolicy(t *testing.T) {
	cases := []struct {
		name   string
		global string
		repo   string
		want   string
	}{
		{"defaults", "", "", WritePolicyConfirm},
		{"repo_cannot_escalate_empty_global", "", "auto", WritePolicyConfirm},
		{"repo_cannot_escalate_confirm_global", "confirm", "auto", WritePolicyConfirm},
		{"repo_can_tighten_global_auto", "auto", "confirm", WritePolicyConfirm},
		{"global_auto_without_repo_override", "auto", "", WritePolicyAuto},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveWritePolicy(tc.global, tc.repo); got != tc.want {
				t.Fatalf("ResolveWritePolicy(%q, %q) = %q, want %q", tc.global, tc.repo, got, tc.want)
			}
		})
	}
}

func TestResolveProjectIDGitAndSymlink(t *testing.T) {
	repo := t.TempDir()
	cmd := exec.Command("git", "init", repo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v (%s)", err, string(out))
	}
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}

	id1, err := resolveProjectID(repo)
	if err != nil {
		t.Fatalf("ResolveProjectID(repo): %v", err)
	}
	id2, err := resolveProjectID(sub)
	if err != nil {
		t.Fatalf("ResolveProjectID(sub): %v", err)
	}
	id3, err := resolveProjectID(link)
	if err != nil {
		t.Fatalf("ResolveProjectID(link): %v", err)
	}
	if len(id1) != 16 || id1 != id2 || id1 != id3 {
		t.Fatalf("project IDs mismatch: %q, %q, %q", id1, id2, id3)
	}

	nonRepo := t.TempDir()
	id4, err := resolveProjectID(nonRepo)
	if err != nil {
		t.Fatalf("ResolveProjectID(nonRepo): %v", err)
	}
	if len(id4) != 16 || id4 == id1 {
		t.Fatalf("unexpected non-repo project ID: %q", id4)
	}
}

func TestValidateAndBindScope(t *testing.T) {
	// Default fällt auf project mit harness-ID.
	s, pid, err := validateAndBindScope("recall", "", false, "proj-a")
	if err != nil || s != ScopeProject || pid != "proj-a" {
		t.Fatalf("default scope failed: %q %q %v", s, pid, err)
	}
	// Isolation sperrt global und all.
	for _, blocked := range []string{ScopeGlobal, ScopeAll} {
		_, _, err := validateAndBindScope("recall", blocked, true, "proj-a")
		var merr *memoryError
		if !errors.As(err, &merr) || merr.Code != ErrPermissionDenied {
			t.Fatalf("expected permission_denied for %q in isolation, got %v", blocked, err)
		}
	}
	// all außerhalb recall/list ist invalid_argument.
	_, _, err = validateAndBindScope("remember", ScopeAll, false, "proj-a")
	var merr *memoryError
	if !errors.As(err, &merr) || merr.Code != ErrInvalidArgument {
		t.Fatalf("expected invalid_argument for remember+all, got %v", err)
	}
	// global lässt project_id leer.
	s, pid, err = validateAndBindScope("remember", ScopeGlobal, false, "proj-a")
	if err != nil || s != ScopeGlobal || pid != "" {
		t.Fatalf("global scope must clear project_id: %q %q %v", s, pid, err)
	}
}

func TestDefenseInDepthResponses(t *testing.T) {
	mixed := recallResult{
		Items: []recallItem{
			{memoryItem: memoryItem{ID: "1", Scope: ScopeProject, ProjectID: "proj-a"}},
			{memoryItem: memoryItem{ID: "2", Scope: ScopeProject, ProjectID: "proj-b"}},
		},
	}
	var merr *memoryError
	if err := validateRecallResult(ScopeProject, "proj-a", mixed); !errors.As(err, &merr) || merr.Code != ErrInvalidResponse {
		t.Fatalf("expected invalid_response for mixed recall, got %v", err)
	}

	allOK := recallResult{
		Items: []recallItem{
			{memoryItem: memoryItem{ID: "1", Scope: ScopeProject, ProjectID: "proj-a"}},
			{memoryItem: memoryItem{ID: "2", Scope: ScopeGlobal}},
		},
	}
	if err := validateRecallResult(ScopeAll, "proj-a", allOK); err != nil {
		t.Fatalf("unexpected error for valid scope=all: %v", err)
	}

	if err := validateIDItem("id-1", ScopeProject, "proj-a", memoryItem{ID: "id-2", Scope: ScopeProject, ProjectID: "proj-a"}); !errors.As(err, &merr) || merr.Code != ErrInvalidResponse {
		t.Fatalf("expected invalid_response for mismatched id, got %v", err)
	}
	if err := validateForgetResult("id-1", forgetResult{Deleted: false, ID: "id-1"}); !errors.As(err, &merr) || merr.Code != ErrInvalidResponse {
		t.Fatalf("expected invalid_response for deleted=false, got %v", err)
	}
}

func TestDecodeMCPTextPayload(t *testing.T) {
	if _, err := decodeMCPTextPayload(mcpToolResult{}); err == nil {
		t.Fatal("expected error for empty content")
	}
	_, err := decodeMCPTextPayload(mcpToolResult{
		IsError: true,
		Content: []mcpContentBlock{{Type: "text", Text: `{"code":"bogus","message":"x"}`}},
	})
	var merr *memoryError
	if !errors.As(err, &merr) || merr.Code != ErrInvalidResponse {
		t.Fatalf("expected invalid_response for unknown error code, got %v", err)
	}
	_, err = decodeMCPTextPayload(mcpToolResult{
		IsError: true,
		Content: []mcpContentBlock{{Type: "text", Text: `{"code":"not_found","message":"gone"}`}},
	})
	if !errors.As(err, &merr) || merr.Code != ErrNotFound {
		t.Fatalf("expected not_found, got %v", err)
	}
}

func TestWriteGate(t *testing.T) {
	var merr *memoryError
	req := WriteRequest{Operation: "remember", Scope: ScopeProject, Preview: "hi"}
	if err := checkWriteGate(WritePolicyConfirm, false, func(WriteRequest) bool { return true }, req); !errors.As(err, &merr) || merr.Code != ErrPermissionDenied {
		t.Fatalf("non-interactive confirm must deny, got %v", err)
	}
	if err := checkWriteGate(WritePolicyConfirm, true, func(WriteRequest) bool { return false }, req); !errors.As(err, &merr) || merr.Code != ErrPermissionDenied {
		t.Fatalf("rejected confirm must deny, got %v", err)
	}
	if err := checkWriteGate(WritePolicyConfirm, true, func(WriteRequest) bool { return true }, req); err != nil {
		t.Fatalf("accepted confirm failed: %v", err)
	}
	if err := checkWriteGate(WritePolicyAuto, false, nil, req); err != nil {
		t.Fatalf("auto policy failed: %v", err)
	}
}

func TestFormatPreloadBudget(t *testing.T) {
	items := []recallItem{
		{memoryItem: memoryItem{Content: "abcdefghij"}},
		{memoryItem: memoryItem{Content: "0123456789"}},
	}
	if got := formatPreload(items, 3); got != "" {
		t.Fatalf("expected empty for maxRunes<=3, got %q", got)
	}
	got := formatPreload(items, 8)
	if len([]rune(got)) != 8 || !strings.HasSuffix(got, "...") {
		t.Fatalf("unexpected truncated preload: %q", got)
	}
	got2 := formatPreload(items, 12)
	if got2 != "abcdefghij" {
		t.Fatalf("expected only first item to fit, got %q", got2)
	}
}
