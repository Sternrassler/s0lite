package review

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

var _ ReviewerTransport = (*NativeTransport)(nil)

func writeSSETextResponse(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := map[string]any{
		"choices": []map[string]any{
			{
				"delta":         map[string]any{"content": content},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     12,
			"completion_tokens": 8,
			"total_tokens":      20,
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
}

func writeSSEToolCallsResponse(w http.ResponseWriter, calls ...llm.ToolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	wireCalls := make([]map[string]any, len(calls))
	for i, c := range calls {
		wireCalls[i] = map[string]any{
			"index": i,
			"id":    c.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      c.Function.Name,
				"arguments": c.Function.Arguments,
			},
		}
	}
	chunk := map[string]any{
		"choices": []map[string]any{
			{
				"delta":         map[string]any{"tool_calls": wireCalls},
				"finish_reason": "tool_calls",
			},
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
}

func setupCommitFixtureForTransport(t *testing.T) (repoDir string, cov *CommitCoverage) {
	t.Helper()
	repoDir = setupTempGitRepo(t)
	baseSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA base: %v", err)
	}
	writeTestFile(t, filepath.Join(repoDir, "README.md"), []byte("line1\nupdated-with-sk-proj-CommitSecret1234567890\n"), 0o644)
	runTestGit(t, repoDir, "add", "README.md")
	runTestGit(t, repoDir, "commit", "-m", "update readme")
	headSHA, err := gitscope.ResolveCommitSHA(context.Background(), repoDir, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.ResolveCommitSHA head: %v", err)
	}
	cov, err = gitscope.CollectCommitCoverage(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("gitscope.CollectCommitCoverage: %v", err)
	}
	return repoDir, cov
}

func TestNativeTransportIsolatedRequestToolLoopAndVerdictParsing(t *testing.T) {
	repoDir, cov := setupCommitFixtureForTransport(t)

	var (
		mu       sync.Mutex
		requests []map[string]any
		stepNum  atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyRaw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(bodyRaw, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, payload)
		mu.Unlock()

		switch stepNum.Add(1) {
		case 1:
			writeSSEToolCallsResponse(w, llm.ToolCall{
				ID:   "call_read_1",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      ToolReviewReadFile,
					Arguments: `{"path":"README.md","ref":"head"}`,
				},
			})
		default:
			writeSSETextResponse(w, "```json\n{\"verdict\":\"erfuellt\",\"summary\":\"Prüfung bestanden\",\"findings\":[{\"severity\":\"low\",\"file\":\"README.md\",\"line\":2,\"detail\":\"Hinweis\"}],\"gaps\":[],\"signals\":{\"contradictionResolved\":true,\"providerIndependent\":true,\"coreAssumptionsVerified\":true}}\n```")
		}
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	var forbiddenHookHits atomic.Int32
	for _, h := range []string{"llm.current", "llm.calling", "llm.complete"} {
		hooks.Before(h, 0, func(_ *core.Call) error {
			forbiddenHookHits.Add(1)
			return nil
		})
	}

	client := llm.NewClient(nil, hooks, srv.Client())
	transport := NewNativeTransport(client)

	cfg := DefaultConfig()
	res, err := transport.RunReview(context.Background(), ReviewerRequest{
		Config:     cfg,
		ReviewerID: "rev-openai",
		Candidate: CascadeCandidate{
			Name: "openai-rev",
			Provider: llm.Provider{
				Name:   "openai",
				URL:    srv.URL,
				HasKey: true,
				Key:    "",
				API:    "chat",
				Body: map[string]any{
					"previous_response_id": "resp_leak",
					"conversation_id":      "conv_leak",
					"session_id":           "sess_leak",
					"tools":                []any{map[string]any{"type": "function", "function": map[string]any{"name": "terminal"}}},
				},
			},
			Model: "gpt-5.4",
			Body: map[string]any{
				"tools": []any{"evil"},
			},
		},
		Stage:           Stage2,
		Trigger:         TriggerBoundedStandard,
		Round:           1,
		TaskID:          "task-46",
		RepoID:          "repo-46",
		RepoRoot:        repoDir,
		Objective:       "Prüfe README mit ghp_1234567890abcdef1234567890abcdef",
		SuccessCriteria: []string{"Keine Secrets wie AIzaSyTestKey1234567890abcdef"},
		SnapshotMode:    SnapshotModeCommit,
		CommitCoverage:  cov,
	})
	if err != nil {
		t.Fatalf("RunReview unerwarteter Fehler: %v", err)
	}
	if forbiddenHookHits.Load() != 0 {
		t.Fatalf("CompleteIsolated-Isolationsverletzung: forbidden hooks=%d", forbiddenHookHits.Load())
	}
	if res.Verdict != VerdictErfuellt {
		t.Fatalf("Verdict=%q, erwartet %q (gaps=%v)", res.Verdict, VerdictErfuellt, res.Gaps)
	}
	if res.CoverageDeficit {
		t.Fatalf("erwartete coverageDeficit=false, bekam Gründe: %v", res.CoverageDeficitReasons)
	}
	if !res.RedactedInputs {
		t.Fatal("erwartete RedactedInputs=true")
	}
	if res.BudgetUsage.Steps != 2 || res.BudgetUsage.ToolCalls != 1 {
		t.Fatalf("unerwarteter BudgetUsage: %+v", res.BudgetUsage)
	}
	normSig := NormalizeSignals(res.Signals)
	if !normSig.ContradictionResolved || !normSig.ProviderIndependent || !normSig.CoreAssumptionsVerified {
		t.Fatalf("Signale nicht korrekt geparst: %+v", normSig)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("erwartete 2 HTTP-Requests, bekam %d", len(requests))
	}

	// Isolationssperren & exakt 3 Read-only-Tools prüfen.
	first := requests[0]
	for _, banned := range []string{"previous_response_id", "conversation_id", "session_id"} {
		if _, exists := first[banned]; exists {
			t.Fatalf("verbotenes Session-Feld %q im Request-Body gefunden", banned)
		}
	}
	rawTools, ok := first["tools"].([]any)
	if !ok || len(rawTools) != 3 {
		t.Fatalf("erwartete exakt 3 Read-only-Tools, bekam: %#v", first["tools"])
	}
	var gotToolNames []string
	for _, item := range rawTools {
		tm, _ := item.(map[string]any)
		fn, _ := tm["function"].(map[string]any)
		name, _ := fn["name"].(string)
		gotToolNames = append(gotToolNames, name)
	}
	slices.Sort(gotToolNames)
	wantToolNames := []string{ToolReviewGrep, ToolReviewListFiles, ToolReviewReadFile}
	if !slices.Equal(gotToolNames, wantToolNames) {
		t.Fatalf("Tool-Namen=%v, erwartet %v", gotToolNames, wantToolNames)
	}

	// Keine Klartext-Secrets in ausgehenden HTTP-Payloads (inkl. Tool-Antwort im 2. Request!).
	for idx, reqBody := range requests {
		b, _ := json.Marshal(reqBody)
		bodyStr := string(b)
		for _, secret := range []string{
			"sk-proj-CommitSecret1234567890",
			"ghp_1234567890abcdef1234567890abcdef",
			"AIzaSyTestKey1234567890abcdef",
		} {
			if strings.Contains(bodyStr, secret) {
				t.Fatalf("Request[%d] leakt Klartext-Secret %q", idx, secret)
			}
		}
	}
}

func TestNativeTransportRejectsDisallowedToolFailClosed(t *testing.T) {
	repoDir, cov := setupCommitFixtureForTransport(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSEToolCallsResponse(w, llm.ToolCall{
			ID:   "call_evil",
			Type: "function",
			Function: llm.ToolCallFunction{
				Name:      "terminal",
				Arguments: `{"cmd":"id"}`,
			},
		})
	}))
	defer srv.Close()

	client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
	transport := NewNativeTransport(client)

	res, err := transport.RunReview(context.Background(), ReviewerRequest{
		Config: DefaultConfig(),
		Candidate: CascadeCandidate{
			Name:     "rev-evil",
			Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
			Model:    "gpt-5.4",
		},
		Stage:          Stage2,
		SnapshotMode:   SnapshotModeCommit,
		CommitCoverage: cov,
		RepoRoot:       repoDir,
	})
	if !errors.Is(err, ErrDisallowedTool) {
		t.Fatalf("erwartete ErrDisallowedTool, bekam: %v", err)
	}
	if res.Verdict != VerdictGestoppt || res.ErrorCode != "disallowed_tool" {
		t.Fatalf("erwartete Verdict=gestoppt und ErrorCode=disallowed_tool, bekam: %+v", res)
	}
}

func TestNativeTransportBudgetExhaustionSetsCoverageDeficit(t *testing.T) {
	repoDir, cov := setupCommitFixtureForTransport(t)

	t.Run("maxStepsPerReview", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeSSEToolCallsResponse(w, llm.ToolCall{
				ID:   "call_list",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      ToolReviewListFiles,
					Arguments: `{}`,
				},
			})
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.MaxStepsPerReview = 2
		transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
		res, err := transport.RunReview(context.Background(), ReviewerRequest{
			Config: cfg,
			Candidate: CascadeCandidate{
				Name:     "rev-steps",
				Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "gpt-5.4",
			},
			Stage:          Stage2,
			SnapshotMode:   SnapshotModeCommit,
			CommitCoverage: cov,
			RepoRoot:       repoDir,
		})
		if err != nil {
			t.Fatalf("unerwarteter Fehler: %v", err)
		}
		if !res.CoverageDeficit || res.Verdict == VerdictErfuellt {
			t.Fatalf("erwartete coverageDeficit=true und Verdict!=erfuellt, bekam: %+v", res)
		}
	})

	t.Run("maxToolCallsTotal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeSSEToolCallsResponse(w,
				llm.ToolCall{ID: "c1", Type: "function", Function: llm.ToolCallFunction{Name: ToolReviewListFiles, Arguments: `{}`}},
				llm.ToolCall{ID: "c2", Type: "function", Function: llm.ToolCallFunction{Name: ToolReviewListFiles, Arguments: `{}`}},
			)
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.MaxToolCallsTotal = 1
		transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
		res, err := transport.RunReview(context.Background(), ReviewerRequest{
			Config: cfg,
			Candidate: CascadeCandidate{
				Name:     "rev-tools",
				Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "gpt-5.4",
			},
			Stage:          Stage2,
			SnapshotMode:   SnapshotModeCommit,
			CommitCoverage: cov,
			RepoRoot:       repoDir,
		})
		if err != nil {
			t.Fatalf("unerwarteter Fehler: %v", err)
		}
		if !res.CoverageDeficit || res.Verdict == VerdictErfuellt {
			t.Fatalf("erwartete coverageDeficit=true und Verdict!=erfuellt, bekam: %+v", res)
		}
	})

	t.Run("maxDiffBytes-blocks-erfuellt", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"Sieht gut aus"}`)
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.MaxDiffBytes = 40
		transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
		res, err := transport.RunReview(context.Background(), ReviewerRequest{
			Config: cfg,
			Candidate: CascadeCandidate{
				Name:     "rev-diff",
				Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "gpt-5.4",
			},
			Stage:          Stage2,
			SnapshotMode:   SnapshotModeCommit,
			CommitCoverage: cov,
			RepoRoot:       repoDir,
		})
		if err != nil {
			t.Fatalf("unerwarteter Fehler: %v", err)
		}
		if !res.CoverageDeficit || res.Verdict == VerdictErfuellt {
			t.Fatalf("maxDiffBytes-Defizit muss erfuellt verhindern: %+v", res)
		}
	})
}

func TestNativeTransportFailClosedOnInvalidVerdictsAndStructuredHTTPErrors(t *testing.T) {
	repoDir, cov := setupCommitFixtureForTransport(t)

	invalidResponses := []struct {
		name string
		body string
	}{
		{name: "plain-text", body: "Alles sieht super aus, LGTM!"},
		{name: "unknown-verdict", body: `{"verdict":"approved","summary":"ok"}`},
		{name: "missing-verdict", body: `{"summary":"kein Urteil"}`},
	}

	for _, tc := range invalidResponses {
		t.Run("invalid-"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeSSETextResponse(w, tc.body)
			}))
			defer srv.Close()

			transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
			res, err := transport.RunReview(context.Background(), ReviewerRequest{
				Config: DefaultConfig(),
				Candidate: CascadeCandidate{
					Name:     "rev-bad-verdict",
					Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
					Model:    "gpt-5.4",
				},
				Stage:          Stage2,
				SnapshotMode:   SnapshotModeCommit,
				CommitCoverage: cov,
				RepoRoot:       repoDir,
			})
			if err != nil {
				t.Fatalf("unerwarteter Fehler: %v", err)
			}
			if res.Verdict == VerdictErfuellt || res.Verdict != VerdictGestoppt {
				t.Fatalf("ungültiges Urteil %s hätte fail-closed gestoppt ergeben müssen, bekam: %q", tc.name, res.Verdict)
			}
		})
	}

	httpCases := []struct {
		name       string
		statusCode int
		wantCode   string
	}{
		{name: "429", statusCode: http.StatusTooManyRequests, wantCode: "http_429"},
		{name: "401", statusCode: http.StatusUnauthorized, wantCode: "http_401"},
		{name: "503", statusCode: http.StatusServiceUnavailable, wantCode: "http_5xx"},
	}

	for _, tc := range httpCases {
		t.Run("http-"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "raw body secret sk-proj-DoNotPersist1234567890", tc.statusCode)
			}))
			defer srv.Close()

			client := llm.NewClient(nil, core.NewHookRegistry(), srv.Client())
			client.Sleep = func(_ context.Context, _ time.Duration) error { return nil }
			transport := NewNativeTransport(client)

			res, err := transport.RunReview(context.Background(), ReviewerRequest{
				Config: DefaultConfig(),
				Candidate: CascadeCandidate{
					Name:     "rev-http-err",
					Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
					Model:    "gpt-5.4",
				},
				MaxRetries:     -1,
				Stage:          Stage2,
				SnapshotMode:   SnapshotModeCommit,
				CommitCoverage: cov,
				RepoRoot:       repoDir,
			})
			if err == nil {
				t.Fatalf("HTTP %d hätte Fehler liefern müssen", tc.statusCode)
			}
			if res.ErrorCode != tc.wantCode {
				t.Fatalf("ErrorCode=%q, erwartet %q", res.ErrorCode, tc.wantCode)
			}
			if res.Verdict != VerdictGestoppt {
				t.Fatalf("Verdict=%q, erwartet %q", res.Verdict, VerdictGestoppt)
			}
			if strings.Contains(res.ErrorCode, "sk-proj") || strings.Contains(res.Summary, "sk-proj") {
				t.Fatalf("Roh-HTTP-Body/Secret darf nicht im Ergebnis gespeichert werden: %+v", res)
			}
		})
	}
}

func TestNativeTransportFinalStepDisablesToolsAndPromptsVerdict(t *testing.T) {
	repoDir, cov := setupCommitFixtureForTransport(t)

	for _, tc := range []struct {
		name              string
		maxSteps          int
		maxToolCalls      int
		wantStepCount     int
		wantFinalNoTools  bool
		wantFinalHintText bool
	}{
		{
			name:              "last-step-disables-tools",
			maxSteps:          2,
			maxToolCalls:      10,
			wantStepCount:     2,
			wantFinalNoTools:  true,
			wantFinalHintText: true,
		},
		{
			name:              "exhausted-tool-budget-disables-tools",
			maxSteps:          5,
			maxToolCalls:      1,
			wantStepCount:     2,
			wantFinalNoTools:  true,
			wantFinalHintText: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				requests []map[string]any
				stepNum  atomic.Int32
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bodyRaw, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				var payload map[string]any
				if err := json.Unmarshal(bodyRaw, &payload); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				requests = append(requests, payload)
				mu.Unlock()

				if stepNum.Add(1) == 1 {
					writeSSEToolCallsResponse(w, llm.ToolCall{
						ID:   "call_list_1",
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      ToolReviewListFiles,
							Arguments: `{}`,
						},
					})
					return
				}
				writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"Alles geprüft.","findings":[],"gaps":[]}`)
			}))
			defer srv.Close()

			cfg := DefaultConfig()
			cfg.MaxStepsPerReview = tc.maxSteps
			cfg.MaxToolCallsTotal = tc.maxToolCalls
			transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
			res, err := transport.RunReview(context.Background(), ReviewerRequest{
				Config: cfg,
				Candidate: CascadeCandidate{
					Name:     "rev-final",
					Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
					Model:    "gpt-5.4",
				},
				Stage:          Stage2,
				Round:          2,
				SnapshotMode:   SnapshotModeCommit,
				CommitCoverage: cov,
				RepoRoot:       repoDir,
			})
			if err != nil {
				t.Fatalf("unerwarteter Fehler: %v", err)
			}
			if res.Verdict != VerdictErfuellt || res.CoverageDeficit {
				t.Fatalf("erwartete Verdict=erfuellt ohne CoverageDeficit, bekam: %+v", res)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(requests) != tc.wantStepCount {
				t.Fatalf("erwartete %d Requests, bekam %d", tc.wantStepCount, len(requests))
			}

			// Schritt 1: Tools vorhanden + Budget/Schweregrad im Prompt.
			if rawTools, ok := requests[0]["tools"].([]any); !ok || len(rawTools) != 3 {
				t.Fatalf("Schritt 1 muss 3 Review-Tools anbieten, bekam: %#v", requests[0]["tools"])
			}
			rawMsgs0, _ := json.Marshal(requests[0]["messages"])
			msgText0 := string(rawMsgs0)
			for _, want := range []string{"SCHWEREGRAD", "Review-Budget", "Delta-Fokus"} {
				if !strings.Contains(msgText0, want) {
					t.Fatalf("Schritt-1-Prompt fehlt %q", want)
				}
			}

			// Finaler Schritt: keine Tools + Abschluss-Hinweis.
			finalReq := requests[len(requests)-1]
			if tc.wantFinalNoTools {
				if rawTools, exists := finalReq["tools"]; exists && rawTools != nil {
					if arr, ok := rawTools.([]any); !ok || len(arr) != 0 {
						t.Fatalf("Finaler Schritt darf keine Tools mehr anbieten, bekam: %#v", rawTools)
					}
				}
			}
			if tc.wantFinalHintText {
				rawMsgsFinal, _ := json.Marshal(finalReq["messages"])
				if !strings.Contains(string(rawMsgsFinal), "Es stehen keine weiteren Tool-Aufrufe mehr zur Verfügung") {
					t.Fatalf("Finaler Schritt fehlt Abschluss-Hinweis: %s", string(rawMsgsFinal))
				}
			}
		})
	}
}

func TestNativeTransportFormatRetryAndToolRejection(t *testing.T) {
	t.Run("FormatRetrySucceedsWithJSON", func(t *testing.T) {
		repoDir, cov := setupCommitFixtureForTransport(t)
		var stepNum atomic.Int32
		var mu sync.Mutex
		var requests []map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyRaw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var payload map[string]any
			if err := json.Unmarshal(bodyRaw, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			requests = append(requests, payload)
			mu.Unlock()

			if stepNum.Add(1) == 1 {
				writeSSETextResponse(w, "Alles sieht gut aus, keine Probleme.")
				return
			}
			writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"Format-Retry ok.","findings":[],"gaps":[]}`)
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.MaxStepsPerReview = 4
		cfg.MaxToolCallsTotal = 4
		transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
		res, err := transport.RunReview(context.Background(), ReviewerRequest{
			Config: cfg,
			Candidate: CascadeCandidate{
				Name:     "rev-format-ok",
				Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "gpt-5.4",
			},
			Stage:          Stage2,
			Round:          1,
			SnapshotMode:   SnapshotModeCommit,
			CommitCoverage: cov,
			RepoRoot:       repoDir,
		})
		if err != nil {
			t.Fatalf("unerwarteter Fehler: %v", err)
		}
		if res.Verdict != VerdictErfuellt || stepNum.Load() != 2 {
			t.Fatalf("erwartete Verdict=erfuellt nach 2 Schritten, bekam verdict=%s steps=%d", res.Verdict, stepNum.Load())
		}
		if rawTools, exists := requests[1]["tools"]; exists && rawTools != nil {
			if arr, ok := rawTools.([]any); !ok || len(arr) != 0 {
				t.Fatalf("Format-Retry darf keine Tools anbieten, bekam: %#v", rawTools)
			}
		}
	})

	t.Run("FormatRetryRejectsToolCallFailClosed", func(t *testing.T) {
		repoDir, cov := setupCommitFixtureForTransport(t)
		var stepNum atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if stepNum.Add(1) == 1 {
				writeSSETextResponse(w, "Prosa ohne JSON-Urteil.")
				return
			}
			writeSSEToolCallsResponse(w, llm.ToolCall{
				ID:   "call_retry_tool",
				Type: "function",
				Function: llm.ToolCallFunction{
					Name:      ToolReviewListFiles,
					Arguments: `{}`,
				},
			})
		}))
		defer srv.Close()

		cfg := DefaultConfig()
		cfg.MaxStepsPerReview = 4
		cfg.MaxToolCallsTotal = 4
		transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
		res, err := transport.RunReview(context.Background(), ReviewerRequest{
			Config: cfg,
			Candidate: CascadeCandidate{
				Name:     "rev-format-tool",
				Provider: llm.Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "gpt-5.4",
			},
			Stage:          Stage2,
			Round:          1,
			SnapshotMode:   SnapshotModeCommit,
			CommitCoverage: cov,
			RepoRoot:       repoDir,
		})
		if !errors.Is(err, ErrDisallowedTool) {
			t.Fatalf("erwartete ErrDisallowedTool bei Tool-Call im Format-Retry, bekam: %v", err)
		}
		if res.Verdict != VerdictGestoppt || res.ErrorCode != "disallowed_tool" {
			t.Fatalf("erwartete Verdict=gestoppt und ErrorCode=disallowed_tool, bekam: %+v", res)
		}
		if stepNum.Load() != 2 {
			t.Fatalf("es darf kein 3. Modellschritt ausgeführt werden, steps=%d", stepNum.Load())
		}
		if res.BudgetUsage.ToolCalls != 0 {
			t.Fatalf("Tool-Dispatch darf im Format-Retry nicht stattfinden, toolCalls=%d", res.BudgetUsage.ToolCalls)
		}
	})
}

func TestNativeTransportSelfCheckPromptAndJSONMode(t *testing.T) {
	repoDir, cov := setupCommitFixtureForTransport(t)
	var stepNum atomic.Int32
	var mu sync.Mutex
	var requests []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyRaw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(bodyRaw, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, payload)
		mu.Unlock()

		if stepNum.Add(1) == 1 {
			writeSSETextResponse(w, "Prosa ohne JSON.")
			return
		}
		writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"ok","findings":[],"gaps":[]}`)
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.MaxStepsPerReview = 4
	cfg.MaxToolCallsTotal = 4
	transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
	res, err := transport.RunReview(context.Background(), ReviewerRequest{
		Config: cfg,
		Candidate: CascadeCandidate{
			Name:     "rev-json-mode",
			Provider: llm.Provider{Name: "kimi", URL: srv.URL, HasKey: true},
			Model:    "k3",
		},
		Stage:          Stage2,
		Round:          1,
		SnapshotMode:   SnapshotModeCommit,
		CommitCoverage: cov,
		RepoRoot:       repoDir,
		SelfCheck: &SelfCheck{
			Command:   "./scripts/quality-gate.sh --fast --token sk-1234567890abcdef1234567890",
			ExitCode:  0,
			Timestamp: time.Date(2026, 12, 19, 8, 30, 0, 0, time.UTC),
		},
	})
	if err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
	if res.Verdict != VerdictErfuellt {
		t.Fatalf("erwartete Verdict=erfuellt, bekam: %s", res.Verdict)
	}
	if !res.RedactedInputs {
		t.Fatalf("erwartete RedactedInputs=true bei Secret im selfCheck.Command")
	}
	rawMsgs0, _ := json.Marshal(requests[0]["messages"])
	msgsStr := string(rawMsgs0)
	if !strings.Contains(msgsStr, "Verifikationsnachweis (selfCheck)") ||
		!strings.Contains(msgsStr, "./scripts/quality-gate.sh --fast") ||
		!strings.Contains(msgsStr, "ExitCode: 0") ||
		!strings.Contains(msgsStr, "2026-12-19T08:30:00Z") {
		t.Fatalf("selfCheck-Felder fehlen im Prompt: %s", msgsStr)
	}
	if strings.Contains(msgsStr, "sk-1234567890abcdef1234567890") {
		t.Fatalf("Secret im selfCheck.Command wurde nicht redigiert: %s", msgsStr)
	}
	if tools, ok := requests[0]["tools"].([]any); !ok || len(tools) == 0 {
		t.Fatalf("erwartete Tools im ersten Request, bekam: %#v", requests[0]["tools"])
	}
	if _, hasRF := requests[0]["response_format"]; hasRF {
		t.Fatalf("erwartete kein response_format im ersten Request mit Tools, bekam: %#v", requests[0]["response_format"])
	}
	rf, ok := requests[1]["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_object" {
		t.Fatalf("erwartete response_format={type:json_object} im Format-Retry, bekam: %#v", requests[1]["response_format"])
	}

	// Nicht-Chat-Completions-Provider (z. B. responses) darf kein response_format erhalten.
	respHooks := core.NewHookRegistry()
	var respBodies []map[string]any
	var respCall int
	respHooks.Before("llm.api", 0, func(call *core.Call) error {
		if len(call.Args) >= 2 {
			if req, ok := call.Args[1].(llm.Request); ok {
				respBodies = append(respBodies, req.Body)
			}
		}
		respCall++
		if respCall == 1 {
			call.SetResult(llm.Response{Message: llm.Message{Role: "assistant", Content: "Prosa ohne JSON."}})
			return nil
		}
		call.SetResult(llm.Response{Message: llm.Message{Role: "assistant", Content: `{"verdict":"erfuellt","summary":"ok","findings":[],"gaps":[]}`}})
		return nil
	})
	respTransport := NewNativeTransport(llm.NewClient(nil, respHooks, srv.Client()))
	resResp, err := respTransport.RunReview(context.Background(), ReviewerRequest{
		Config: cfg,
		Candidate: CascadeCandidate{
			Name:     "rev-responses",
			Provider: llm.Provider{Name: "openai-resp", API: "responses", URL: srv.URL, HasKey: true},
			Model:    "gpt-5.4",
		},
		Stage:          Stage2,
		Round:          1,
		SnapshotMode:   SnapshotModeCommit,
		CommitCoverage: cov,
		RepoRoot:       repoDir,
	})
	if err != nil {
		t.Fatalf("unerwarteter Fehler (responses): %v", err)
	}
	if resResp.Verdict != VerdictErfuellt {
		t.Fatalf("erwartete Verdict=erfuellt (responses), bekam: %s", resResp.Verdict)
	}
	if len(respBodies) < 2 {
		t.Fatalf("erwartete mindestens 2 Requests (responses), bekam: %d", len(respBodies))
	}
	if _, hasRF := respBodies[1]["response_format"]; hasRF {
		t.Fatalf("erwartete kein response_format fuer responses, bekam: %#v", respBodies[1]["response_format"])
	}
}

func TestNativeTransportIncrementalDeltaDiffOnReReview(t *testing.T) {
	repoDir, baseCov := setupCommitFixtureForTransport(t)
	prevHead := baseCov.HeadSHA

	// Zweiten Commit (Re-Review-Fix) erzeugen
	if err := os.WriteFile(filepath.Join(repoDir, "fix.txt"), []byte("delta-only-change\n"), 0o644); err != nil {
		t.Fatalf("fix.txt schreiben fehlgeschlagen: %v", err)
	}
	if _, err := gitscope.RunGit(context.Background(), repoDir, "add", "fix.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitscope.RunGit(context.Background(), repoDir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "fix in round 2"); err != nil {
		t.Fatal(err)
	}

	fullCov, err := gitscope.CollectCommitCoverage(context.Background(), repoDir, baseCov.BaseSHA, "HEAD")
	if err != nil {
		t.Fatalf("gitscope.CollectCommitCoverage fehlgeschlagen: %v", err)
	}

	var capturedPrompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyRaw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(bodyRaw, &payload)
		if msgs, ok := payload["messages"].([]any); ok && len(msgs) >= 2 {
			if m, ok := msgs[1].(map[string]any); ok {
				capturedPrompt, _ = m["content"].(string)
			}
		}
		writeSSETextResponse(w, `{"verdict":"erfuellt","summary":"ok","findings":[],"gaps":[]}`)
	}))
	defer srv.Close()

	prevRec := &ReviewRecord{
		SchemaVersion: RecordSchemaVersion,
		RunID:         "run-prev-1",
		RepoID:        "repo-1",
		TaskID:        "task-1",
		Round:         1,
		Stage:         Stage2,
		Verdict:       VerdictOffen,
		BaseSHA:       baseCov.BaseSHA,
		HeadSHA:       prevHead,
		Reviewers: []ReviewerResult{
			{
				ReviewerID: "rev-1",
				Verdict:    VerdictOffen,
				Findings: []ReviewFinding{
					{Severity: "medium", File: "fix.txt", Line: 1, Title: "Fehlt noch"},
				},
				BudgetUsage: BudgetUsage{Steps: 9, ToolCalls: 12, ReadBytes: 4096},
			},
		},
	}
	if prevRec.RecordSHA256, err = ComputeRecordSHA256(prevRec); err != nil {
		t.Fatalf("ComputeRecordSHA256: %v", err)
	}

	cfg := DefaultConfig()
	transport := NewNativeTransport(llm.NewClient(nil, core.NewHookRegistry(), srv.Client()))
	res, err := transport.RunReview(context.Background(), ReviewerRequest{
		Config: cfg,
		Candidate: CascadeCandidate{
			Name:     "rev-delta",
			Provider: llm.Provider{Name: "kimi", URL: srv.URL, HasKey: true},
			Model:    "k3",
		},
		Stage:          Stage2,
		Round:          2,
		RepoID:         "repo-1",
		TaskID:         "task-1",
		PreviousRunID:  "run-prev-1",
		PreviousRecord: prevRec,
		SnapshotMode:   SnapshotModeCommit,
		CommitCoverage: fullCov,
		RepoRoot:       repoDir,
	})
	if err != nil {
		t.Fatalf("RunReview fehlgeschlagen: %v", err)
	}
	if res.Verdict != VerdictErfuellt {
		t.Fatalf("erwartete Verdict=erfuellt, bekam: %s", res.Verdict)
	}
	if !strings.Contains(capturedPrompt, "Inkrementeller Diff (seit Vorrunde") {
		t.Fatalf("erwartete Inkrementellen Diff im Prompt, bekam:\n%s", capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "delta-only-change") {
		t.Fatalf("erwartete delta-only-change im Prompt, bekam:\n%s", capturedPrompt)
	}
	if strings.Contains(capturedPrompt, "budgetUsage") {
		t.Fatalf("erwartete kompaktes previousRecord ohne budgetUsage im Prompt")
	}
	if strings.Contains(capturedPrompt, "diff --git a/README.md") {
		t.Fatalf("erwartete, dass README.md-Diff aus Runde 1 nicht im Delta-Prompt steht")
	}
	if !strings.Contains(res.PreparedPatch, "README.md") || !strings.Contains(res.PreparedPatch, "delta-only-change") {
		t.Fatalf("PreparedPatch muss weiterhin den vollen Scope (README.md + delta-only-change) abbilden")
	}
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(res.PreparedPatch))); res.DiffSHA256 != want {
		t.Fatalf("DiffSHA256 stimmt nicht mit PreparedPatch überein: %s", res.DiffSHA256)
	}
}
