package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func TestSearchSuccessAndDeduplicatesSources(t *testing.T) {
	var gotKey string
	var gotPath string
	var gotPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {"parts": [{"text": "Go 1.26 released."}]},
				"groundingMetadata": {
					"groundingChunks": [
						{"web": {"uri": "https://go.dev/doc/go1.26", "title": "Go 1.26 Release Notes"}},
						{"web": {"uri": "https://go.dev/doc/go1.26", "title": "Duplicate"}},
						{"web": {"uri": "https://go.dev/blog", "title": "The Go Blog"}}
					]
				}
			}]
		}`))
	}))
	defer srv.Close()

	ext := NewExtension(nil, nil, nil, nil)
	ext.BaseURL = srv.URL
	ext.APIKeyFunc = func() string { return "test-key" }

	res, err := ext.Search(context.Background(), "Go 1.26 release", "")
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if gotPath != "/models/gemini-3.5-flash-lite:generateContent" {
		t.Fatalf("path = %q, want /models/gemini-3.5-flash-lite:generateContent", gotPath)
	}
	if gotKey != "test-key" {
		t.Fatalf("x-goog-api-key = %q, want %q", gotKey, "test-key")
	}
	toolsList, ok := gotPayload["tools"].([]any)
	if !ok || len(toolsList) != 1 {
		t.Fatalf("unexpected tools payload: %#v", gotPayload["tools"])
	}
	toolMap, ok := toolsList[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected tool entry: %#v", toolsList[0])
	}
	if _, hasSearch := toolMap["google_search"]; !hasSearch {
		t.Fatalf("expected google_search key in tools payload: %#v", toolMap)
	}
	if res.Answer != "Go 1.26 released." {
		t.Fatalf("Answer = %q", res.Answer)
	}
	if len(res.Sources) != 2 {
		t.Fatalf("Sources len = %d, want 2", len(res.Sources))
	}
	formatted := formatResult(res)
	if !strings.Contains(formatted, "[1] Go 1.26 Release Notes — https://go.dev/doc/go1.26") {
		t.Fatalf("unexpected formatted output:\n%s", formatted)
	}
}

func TestSearchValidationAndHTTPError(t *testing.T) {
	ext := NewExtension(nil, nil, nil, nil)
	ext.APIKeyFunc = func() string { return "" }
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	if _, err := ext.Search(context.Background(), "   ", ""); err == nil {
		t.Fatal("expected error for empty query")
	}
	if _, err := ext.Search(context.Background(), "test", ""); err == nil {
		t.Fatal("expected error for missing API key")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota exceeded"}}`))
	}))
	defer srv.Close()

	ext.BaseURL = srv.URL
	ext.APIKeyFunc = func() string { return "test-key" }
	if _, err := ext.Search(context.Background(), "test", ""); err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("expected HTTP 429 error, got: %v", err)
	}
}

func TestToolAndCommandIntegration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {"parts": [{"text": "Result text"}]},
				"groundingMetadata": {"groundingChunks": [{"web": {"uri": "https://example.com", "title": "Example"}}]}
			}]
		}`))
	}))
	defer srv.Close()

	var out bytes.Buffer
	ui := core.NewUI(nil, &out, &out, nil)
	reg := tools.NewRegistry(nil)
	cmds := core.NewCommandRegistry()

	ext := NewExtension(nil, nil, reg, ui)
	ext.BaseURL = srv.URL
	ext.APIKeyFunc = func() string { return "test-key" }
	ext.RegisterTools(reg)
	testutil.InitPlugin(ext.Plugin(), nil, cmds)

	toolRes := reg.Run(context.Background(), llm.ToolCall{Function: llm.ToolCallFunction{Name: "web_search", Arguments: `{"query":"hello"}`}})
	if toolRes.OK != nil && !*toolRes.OK {
		t.Fatalf("web_search tool failed: %s", toolRes.Text)
	}
	if !strings.Contains(toolRes.Text, "Result text") || !strings.Contains(toolRes.Text, "https://example.com") {
		t.Fatalf("unexpected tool output: %q", toolRes.Text)
	}

	code, err := cmds.Run(context.Background(), "/search hello")
	if err != nil || code != 0 {
		t.Fatalf("/search command failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(out.String(), "Result text") {
		t.Fatalf("unexpected command UI output: %q", out.String())
	}
}

func TestSearchRejectsRedirectAndUngroundedAnswer(t *testing.T) {
	otherCalled := false
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer otherSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherSrv.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	ext := NewExtension(nil, nil, nil, nil)
	ext.BaseURL = redirSrv.URL
	ext.APIKeyFunc = func() string { return "secret-key" }
	if _, err := ext.Search(context.Background(), "redirect test", ""); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("expected HTTP 302 error without following redirect, got: %v", err)
	}
	if otherCalled {
		t.Fatal("redirect target must not be contacted")
	}

	ungroundedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"plain model answer"}]}}]}`))
	}))
	defer ungroundedSrv.Close()

	ext.BaseURL = ungroundedSrv.URL
	if _, err := ext.Search(context.Background(), "ungrounded test", ""); err == nil || !strings.Contains(err.Error(), "Grounding") {
		t.Fatalf("expected ungrounded answer error, got: %v", err)
	}
}
