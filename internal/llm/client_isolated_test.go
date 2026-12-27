package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestCompleteIsolatedFailsClosedWithoutHooksOrCalls(t *testing.T) {
	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	var hookCalls atomic.Int32
	for _, name := range []string{
		"llm.current",
		"llm.api",
		"llm.auth",
		"llm.fetch",
		"llm.calling",
		"llm.complete",
		"llm.pace",
		"llm.waiting",
	} {
		hooks.Before(name, 0, func(_ *core.Call) error {
			hookCalls.Add(1)
			return nil
		})
	}

	client := NewClient(nil, hooks, srv.Client())
	cases := []struct {
		name string
		req  Request
	}{
		{
			name: "empty-provider",
			req: Request{
				Provider: Provider{Name: "", URL: srv.URL, HasKey: true},
				Model:    "gpt-test",
				Messages: []Message{{Role: "user", Content: "hi"}},
			},
		},
		{
			name: "whitespace-provider",
			req: Request{
				Provider: Provider{Name: "   \t", URL: srv.URL, HasKey: true},
				Model:    "gpt-test",
				Messages: []Message{{Role: "user", Content: "hi"}},
			},
		},
		{
			name: "empty-model",
			req: Request{
				Provider: Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "",
				Messages: []Message{{Role: "user", Content: "hi"}},
			},
		},
		{
			name: "whitespace-model",
			req: Request{
				Provider: Provider{Name: "openai", URL: srv.URL, HasKey: true},
				Model:    "  \n ",
				Messages: []Message{{Role: "user", Content: "hi"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.CompleteIsolated(context.Background(), tc.req); err == nil {
				t.Fatalf("%s: erwartete Fail-Closed-Fehler", tc.name)
			}
			if hookCalls.Load() != 0 {
				t.Fatalf("%s: Hooks dürfen bei Fail-Closed nicht ausgelöst werden (count=%d)", tc.name, hookCalls.Load())
			}
			if httpHits.Load() != 0 {
				t.Fatalf("%s: HTTP-Server darf bei Fail-Closed nicht aufgerufen werden (hits=%d)", tc.name, httpHits.Load())
			}
		})
	}

	// Paket-Wrapper CompleteIsolated schlägt ebenfalls fail-closed fehl.
	if _, err := DefaultClient.CompleteIsolated(context.Background(), Request{
		Provider: Provider{Name: " ", URL: srv.URL, HasKey: true},
		Model:    "m",
	}); err == nil {
		t.Fatal("Paket-Wrapper CompleteIsolated hätte bei leerem Provider fehlschlagen müssen")
	}
	if hookCalls.Load() != 0 || httpHits.Load() != 0 {
		t.Fatalf("Paket-Wrapper Fail-Closed darf keine Hooks/HTTP auslösen (hooks=%d, http=%d)", hookCalls.Load(), httpHits.Load())
	}
}

func TestCompleteIsolatedSkipsAndRetainsHooksAcrossAdapters(t *testing.T) {
	var hits atomic.Int32
	var hdrMu sync.Mutex
	var gotAuthHdr string
	var gotFetchHdr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdrMu.Lock()
		gotAuthHdr = r.Header.Get("X-Isolated-Auth")
		gotFetchHdr = r.Header.Get("X-Isolated-Fetch")
		hdrMu.Unlock()
		if hits.Add(1) == 1 {
			http.Error(w, "temporary unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"review_read_file\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	var currentCalls, callingCalls, completeCalls atomic.Int32
	var apiCalls, authCalls, fetchCalls, paceCalls, waitingCalls atomic.Int32

	hooks.Before("llm.current", 0, func(c *core.Call) error {
		currentCalls.Add(1)
		if cur, ok := c.Args[0].(Current); ok {
			c.SetResult(cur)
		}
		return nil
	})
	hooks.Before("llm.calling", 0, func(_ *core.Call) error {
		callingCalls.Add(1)
		return nil
	})
	hooks.After("llm.complete", 0, func(_ *core.Call) error {
		completeCalls.Add(1)
		return nil
	})
	hooks.Before("llm.api", 0, func(c *core.Call) error {
		apiCalls.Add(1)
		apiName, _ := c.Args[0].(string)
		switch apiName {
		case "anthropic", "codex", "gemini":
			c.SetResult(APIFunc(func(ctx context.Context, cl *Client, req Request) (Response, error) {
				if !IsIsolatedContext(ctx) && req.Isolated {
					return Response{}, errors.New("erwartete isolierten Kontext im Adapter")
				}
				resp, err := cl.Fetch(ctx, req.Provider, http.MethodPost, "custom", nil, nil)
				if err != nil {
					return Response{}, err
				}
				_ = resp.Body.Close()
				if resp.StatusCode >= 400 {
					return Response{}, ReadHTTPError(resp)
				}
				cl.Calling(ctx, "adapter_tool")
				return Response{
					Message:  Message{Role: "assistant", Content: "ok-" + apiName},
					Model:    req.Model,
					Provider: req.Provider.Name,
				}, nil
			}))
		}
		return nil
	})
	hooks.Before("llm.auth", 0, func(c *core.Call) error {
		authCalls.Add(1)
		if req, ok := c.Args[0].(*http.Request); ok && req != nil {
			req.Header.Set("X-Isolated-Auth", "auth-ok")
		}
		return nil
	})
	hooks.Before("llm.fetch", 0, func(c *core.Call) error {
		fetchCalls.Add(1)
		if req, ok := c.Args[0].(*http.Request); ok && req != nil {
			req.Header.Set("X-Isolated-Fetch", "fetch-ok")
		}
		return nil
	})
	hooks.After("llm.pace", 0, func(_ *core.Call) error {
		paceCalls.Add(1)
		return nil
	})
	hooks.After("llm.waiting", 0, func(_ *core.Call) error {
		waitingCalls.Add(1)
		return nil
	})

	client := NewClient(nil, hooks, srv.Client())
	resp, err := client.CompleteIsolated(context.Background(), Request{
		Provider: Provider{Name: "chatprov", URL: srv.URL, HasKey: true, API: "chat"},
		Model:    "gpt-review",
		Messages: []Message{{Role: "user", Content: "review"}},
	})
	if err != nil {
		t.Fatalf("CompleteIsolated(chat) Fehler: %v", err)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Name != "review_read_file" {
		t.Fatalf("ChatAPI ToolCalls unerwartet: %#v", resp.Message.ToolCalls)
	}
	if currentCalls.Load() != 0 || callingCalls.Load() != 0 || completeCalls.Load() != 0 {
		t.Fatalf("Übersprungene Hooks wurden ausgelöst: current=%d calling=%d complete=%d",
			currentCalls.Load(), callingCalls.Load(), completeCalls.Load())
	}
	if apiCalls.Load() != 1 || authCalls.Load() != 2 || fetchCalls.Load() != 2 || paceCalls.Load() != 1 || waitingCalls.Load() != 1 {
		t.Fatalf("Beibehaltene Hooks unerwartet: api=%d auth=%d fetch=%d pace=%d waiting=%d",
			apiCalls.Load(), authCalls.Load(), fetchCalls.Load(), paceCalls.Load(), waitingCalls.Load())
	}
	hdrMu.Lock()
	authVal, fetchVal := gotAuthHdr, gotFetchHdr
	hdrMu.Unlock()
	if authVal != "auth-ok" || fetchVal != "fetch-ok" {
		t.Fatalf("Auth-/Fetch-Header unerwartet: auth=%q fetch=%q", authVal, fetchVal)
	}

	// Simulierte Adapter (anthropic, codex, gemini): Calling(ctx, ...) wird im isolierten Kontext unterdrückt.
	for _, apiName := range []string{"anthropic", "codex", "gemini"} {
		hits.Store(1) // direkt 200 liefern
		callingCalls.Store(0)
		out, err := client.CompleteIsolated(context.Background(), Request{
			Provider: Provider{Name: apiName + "-prov", URL: srv.URL, HasKey: true, API: apiName},
			Model:    "m-" + apiName,
			Messages: []Message{{Role: "user", Content: "review"}},
		})
		if err != nil {
			t.Fatalf("CompleteIsolated(%s) Fehler: %v", apiName, err)
		}
		if out.Message.Text() != "ok-"+apiName {
			t.Fatalf("Adapter-Antwort unerwartet: %q", out.Message.Text())
		}
		if callingCalls.Load() != 0 || currentCalls.Load() != 0 || completeCalls.Load() != 0 {
			t.Fatalf("%s: isolierte Hook-Unterdrückung verletzt: current=%d calling=%d complete=%d",
				apiName, currentCalls.Load(), callingCalls.Load(), completeCalls.Load())
		}
	}

	// Auch im Fehlerfall darf llm.complete im Isolationsmodus nicht ausgelöst werden.
	hits.Store(0)
	if _, err := client.CompleteIsolated(context.Background(), Request{
		Provider:   Provider{Name: "errprov", URL: srv.URL, HasKey: true, API: "chat"},
		Model:      "m-err",
		MaxRetries: -1,
		Messages:   []Message{{Role: "user", Content: "review"}},
	}); err == nil {
		t.Fatal("Erwartete Fehler bei MaxRetries=-1 und 503")
	}
	if completeCalls.Load() != 0 {
		t.Fatalf("llm.complete darf auch bei Fehler nicht ausgelöst werden (count=%d)", completeCalls.Load())
	}

	// Nicht-isolierter Gegenbeweis: Complete ruft llm.current, llm.calling und llm.complete auf.
	hits.Store(1)
	if _, err := client.Complete(context.Background(), Request{
		Provider: Provider{Name: "anthropic-prov", URL: srv.URL, HasKey: true, API: "anthropic"},
		Model:    "m-normal",
		Messages: []Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatalf("Reguläres Complete Fehler: %v", err)
	}
	if currentCalls.Load() == 0 || callingCalls.Load() == 0 || completeCalls.Load() == 0 {
		t.Fatalf("Reguläres Complete muss Hooks auslösen: current=%d calling=%d complete=%d",
			currentCalls.Load(), callingCalls.Load(), completeCalls.Load())
	}
}

func TestCompleteIsolatedWithoutToolsFallbackIsRunLocal(t *testing.T) {
	var payloadsMu sync.Mutex
	var requestPayloads []map[string]any
	var return501 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		payloadsMu.Lock()
		requestPayloads = append(requestPayloads, payload)
		payloadsMu.Unlock()

		if _, hasTools := payload["tools"]; hasTools {
			if return501.Load() {
				http.Error(w, `{"error":"tools not supported on endpoint"}`, http.StatusNotImplemented)
			} else {
				http.Error(w, `{"error":"This model does not support tools"}`, http.StatusBadRequest)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		reply := "OK\n<tool_call>\n{\"name\":\"review_read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>"
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"delta": map[string]any{"content": reply}, "finish_reason": "stop"},
			},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	defer srv.Close()

	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, srv.Client())
	prov := Provider{Name: "iso-notools", URL: srv.URL, HasKey: true, API: "chat"}
	toolDefs := []ToolDef{
		{Type: "function", Function: ToolDefFunction{Name: "review_read_file"}},
	}

	takePayloads := func() []map[string]any {
		payloadsMu.Lock()
		defer payloadsMu.Unlock()
		out := requestPayloads
		requestPayloads = nil
		return out
	}

	// 1. Ausgangszustand withoutTools == false: HTTP 400 fällt lokal auf tooltext zurück, ohne c.withoutTools zu setzen.
	resp, err := client.CompleteIsolated(context.Background(), Request{
		Provider: prov,
		Model:    "m1",
		Messages: []Message{{Role: "user", Content: "check"}},
		Tools:    toolDefs,
	})
	if err != nil {
		t.Fatalf("Isolierter 400-Fallback Fehler: %v", err)
	}
	if client.WithoutTools(prov) {
		t.Fatal("CompleteIsolated darf c.withoutTools nicht mutieren")
	}
	gotPayloads := takePayloads()
	if len(gotPayloads) != 2 {
		t.Fatalf("Erwartete 2 Requests (nativ + tooltext), bekam %d", len(gotPayloads))
	}
	if _, hasTools := gotPayloads[0]["tools"]; !hasTools {
		t.Fatal("Erster Request hätte natives tools-Feld senden müssen")
	}
	if _, hasTools := gotPayloads[1]["tools"]; hasTools {
		t.Fatal("Fallback-Request darf kein natives tools-Feld senden")
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Name != "review_read_file" {
		t.Fatalf("ToolCalls aus isoliertem tooltext-Fallback unerwartet: %#v", resp.Message.ToolCalls)
	}

	// 2. HTTP 501 ebenfalls lokal ohne Mutation von c.withoutTools.
	return501.Store(true)
	_, err = client.CompleteIsolated(context.Background(), Request{
		Provider: prov,
		Model:    "m1",
		Messages: []Message{{Role: "user", Content: "check 501"}},
		Tools:    toolDefs,
	})
	if err != nil {
		t.Fatalf("Isolierter 501-Fallback Fehler: %v", err)
	}
	if client.WithoutTools(prov) {
		t.Fatal("CompleteIsolated nach 501 darf c.withoutTools nicht mutieren")
	}
	gotPayloads = takePayloads()
	if len(gotPayloads) != 2 {
		t.Fatalf("Erwartete beim 2. isolierten Lauf erneut 2 Requests, bekam %d", len(gotPayloads))
	}

	// 3. Vorbestehendes c.withoutTools der Writer-Session wird im Isolationsmodus ignoriert und bleibt erhalten.
	client.SetWithoutTools(prov, true)
	_, err = client.CompleteIsolated(context.Background(), Request{
		Provider: prov,
		Model:    "m1",
		Messages: []Message{{Role: "user", Content: "check writer state"}},
		Tools:    toolDefs,
	})
	if err != nil {
		t.Fatalf("CompleteIsolated bei gesetztem Writer-withoutTools Fehler: %v", err)
	}
	gotPayloads = takePayloads()
	if len(gotPayloads) != 2 {
		t.Fatalf("CompleteIsolated hätte Writer-withoutTools ignorieren und 2 Requests senden müssen, bekam %d", len(gotPayloads))
	}
	if _, hasTools := gotPayloads[0]["tools"]; !hasTools {
		t.Fatal("Erster isolierter Request hätte trotz Writer-withoutTools natives tools-Feld senden müssen")
	}
	if !client.WithoutTools(prov) {
		t.Fatal("Vorbestehendes c.withoutTools der Writer-Session muss unverändert erhalten bleiben")
	}
}

func TestCompleteIsolated429ImmediateAbortAndMaxRetries(t *testing.T) {
	// 1. HTTP 429: Sofortiger Abbruch nach 1 Versuch ohne llm.pace, llm.waiting und ohne Sleep.
	var hits429 atomic.Int32
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits429.Add(1)
		w.Header().Set("Retry-After", "5")
		http.Error(w, `{"error":"rate limit"}`, http.StatusTooManyRequests)
	}))
	defer srv429.Close()

	hooks := core.NewHookRegistry()
	var paceCalls, waitingCalls, sleepCalls atomic.Int32
	hooks.After("llm.pace", 0, func(_ *core.Call) error {
		paceCalls.Add(1)
		return nil
	})
	hooks.After("llm.waiting", 0, func(_ *core.Call) error {
		waitingCalls.Add(1)
		return nil
	})

	client := NewClient(nil, hooks, srv429.Client())
	client.Sleep = func(_ context.Context, _ time.Duration) error {
		sleepCalls.Add(1)
		return nil
	}

	_, err := client.CompleteIsolated(context.Background(), Request{
		Provider:   Provider{Name: "p429", URL: srv429.URL, HasKey: true, API: "chat"},
		Model:      "m",
		MaxRetries: 3,
		Messages:   []Message{{Role: "user", Content: "hi"}},
	})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("Erwartete HTTPError 429, bekam %v", err)
	}
	if httpErr.SanitizedCode() != "http_429" {
		t.Fatalf("SanitizedCode() = %q, erwartet http_429", httpErr.SanitizedCode())
	}
	if hits429.Load() != 1 || paceCalls.Load() != 0 || waitingCalls.Load() != 0 || sleepCalls.Load() != 0 {
		t.Fatalf("HTTP 429 muss sofort ohne Retry/Hooks/Sleep abbrechen: hits=%d pace=%d waiting=%d sleep=%d",
			hits429.Load(), paceCalls.Load(), waitingCalls.Load(), sleepCalls.Load())
	}

	// 2. HTTP 503 mit Default MaxRetries=1 -> maximal 2 Versuche.
	var hits503 atomic.Int32
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits503.Add(1)
		http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
	}))
	defer srv503.Close()

	paceCalls.Store(0)
	waitingCalls.Store(0)
	sleepCalls.Store(0)
	_, err = client.CompleteIsolated(context.Background(), Request{
		Provider: Provider{Name: "p503", URL: srv503.URL, HasKey: true, API: "chat"},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable || httpErr.SanitizedCode() != "http_5xx" {
		t.Fatalf("Erwartete HTTPError 503 (http_5xx), bekam %v", err)
	}
	if hits503.Load() != 2 || paceCalls.Load() != 1 || waitingCalls.Load() != 1 {
		t.Fatalf("Default MaxRetries=1 erwartet 2 Versuche: hits=%d pace=%d waiting=%d",
			hits503.Load(), paceCalls.Load(), waitingCalls.Load())
	}

	// 3. Negatives MaxRetries (-1) -> 0 Retries (nur 1 Versuch).
	hits503.Store(0)
	paceCalls.Store(0)
	waitingCalls.Store(0)
	_, err = client.CompleteIsolated(context.Background(), Request{
		Provider:   Provider{Name: "p503", URL: srv503.URL, HasKey: true, API: "chat"},
		Model:      "m",
		MaxRetries: -1,
		Messages:   []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Erwartete HTTPError 503 bei MaxRetries=-1, bekam %v", err)
	}
	if hits503.Load() != 1 || paceCalls.Load() != 0 || waitingCalls.Load() != 0 {
		t.Fatalf("MaxRetries=-1 erwartet genau 1 Versuch ohne Retries: hits=%d pace=%d waiting=%d",
			hits503.Load(), paceCalls.Load(), waitingCalls.Load())
	}

	// 4. Konfiguriertes MaxRetries=2 -> bis zu 3 Versuche (2x 503 -> 3. Versuch 200).
	var hitsRecover atomic.Int32
	srvRecover := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hitsRecover.Add(1) < 3 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-3\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srvRecover.Close()

	paceCalls.Store(0)
	waitingCalls.Store(0)
	sleepCalls.Store(0)
	resp, err := client.CompleteIsolated(context.Background(), Request{
		Provider:   Provider{Name: "precover", URL: srvRecover.URL, HasKey: true, API: "chat"},
		Model:      "m",
		MaxRetries: 2,
		Messages:   []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("MaxRetries=2 Recovery fehlgeschlagen: %v", err)
	}
	if resp.Message.Text() != "ok-3" || hitsRecover.Load() != 3 || paceCalls.Load() != 2 || waitingCalls.Load() != 2 || sleepCalls.Load() != 1 {
		t.Fatalf("MaxRetries=2 unerwartet: text=%q hits=%d pace=%d waiting=%d sleep=%d",
			resp.Message.Text(), hitsRecover.Load(), paceCalls.Load(), waitingCalls.Load(), sleepCalls.Load())
	}

	// 5. Transiente EOF-Fehler nutzen Default MaxRetries=1 und erholen sich im 2. Versuch.
	var eofAttempts atomic.Int32
	eofHooks := core.NewHookRegistry()
	eofHooks.Before("llm.api", 0, func(c *core.Call) error {
		c.SetResult(APIFunc(func(_ context.Context, _ *Client, req Request) (Response, error) {
			if eofAttempts.Add(1) == 1 {
				return Response{}, io.ErrUnexpectedEOF
			}
			return Response{
				Message:  Message{Role: "assistant", Content: "ok-eof"},
				Model:    req.Model,
				Provider: req.Provider.Name,
			}, nil
		}))
		return nil
	})
	eofClient := NewClient(nil, eofHooks, nil)
	eofResp, err := eofClient.CompleteIsolated(context.Background(), Request{
		Provider: Provider{Name: "peof", API: "mock"},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("EOF-Retry fehlgeschlagen: %v", err)
	}
	if eofResp.Message.Text() != "ok-eof" || eofAttempts.Load() != 2 {
		t.Fatalf("EOF-Retry unerwartet: text=%q attempts=%d", eofResp.Message.Text(), eofAttempts.Load())
	}
}

func TestCompleteIsolatedDeadlinePreservesLastHTTPErrorAndCancelPropagates(t *testing.T) {
	// 1. Kandidaten-Deadline läuft nach HTTP 503 ab -> letzter *HTTPError mit StatusCode und Code bleibt erhalten.
	var hits atomic.Int32
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if hits.Add(1) == 1 {
			http.Error(w, "sensitive-backend-error", http.StatusServiceUnavailable)
			return
		}
		// Zweiter Versuch blockiert bis zur Kandidaten-Deadline oder Testende.
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()
	defer close(unblock)

	client := NewClient(nil, core.NewHookRegistry(), srv.Client())
	parentCtx := context.Background()
	candCtx, candCancel := context.WithTimeout(parentCtx, 150*time.Millisecond)
	defer candCancel()

	_, err := client.CompleteIsolated(candCtx, Request{
		Provider:   Provider{Name: "deadline503", URL: srv.URL, HasKey: true, API: "chat"},
		Model:      "m",
		MaxRetries: 1,
		Messages:   []Message{{Role: "user", Content: "hi"}},
	})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Bei Kandidaten-Deadline nach 503 muss *HTTPError erhalten bleiben, bekam %v", err)
	}
	if httpErr.StatusCode != http.StatusServiceUnavailable || httpErr.Code != "http_5xx" || httpErr.SanitizedCode() != "http_5xx" {
		t.Fatalf("Erhaltener HTTPError unerwartet: %#v", httpErr)
	}

	// 2. Kandidaten-Deadline läuft während Sleep nach HTTP 408 ab -> *HTTPError 408 (timeout) bleibt erhalten.
	hooks := core.NewHookRegistry()
	hooks.Before("llm.api", 0, func(c *core.Call) error {
		c.SetResult(APIFunc(func(_ context.Context, _ *Client, _ Request) (Response, error) {
			return Response{}, &HTTPError{StatusCode: http.StatusRequestTimeout, Body: "gateway timeout"}
		}))
		return nil
	})
	hooks.After("llm.pace", 0, func(c *core.Call) error {
		c.SetResult(5 * time.Second)
		return nil
	})
	sleepClient := NewClient(nil, hooks, nil)
	candCtx408, candCancel408 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer candCancel408()

	_, err = sleepClient.CompleteIsolated(candCtx408, Request{
		Provider:   Provider{Name: "deadline408", API: "mock"},
		Model:      "m",
		MaxRetries: 1,
		Messages:   []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusRequestTimeout || httpErr.SanitizedCode() != "timeout" {
		t.Fatalf("Bei Deadline im Sleep nach 408 muss *HTTPError (408/timeout) erhalten bleiben, bekam %v", err)
	}

	// 3. Expliziter Abbruch des Eltern-Kontexts nach 503 -> context.Canceled wird durchgereicht.
	parentCancelCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	candChildCtx, candChildCancel := context.WithTimeout(parentCancelCtx, 5*time.Second)
	defer candChildCancel()

	var cancelAttempt atomic.Int32
	cancelHooks := core.NewHookRegistry()
	cancelHooks.Before("llm.api", 0, func(c *core.Call) error {
		c.SetResult(APIFunc(func(callCtx context.Context, _ *Client, _ Request) (Response, error) {
			if cancelAttempt.Add(1) == 1 {
				return Response{}, &HTTPError{StatusCode: http.StatusServiceUnavailable, Body: "first 503"}
			}
			parentCancel()
			<-callCtx.Done()
			return Response{}, callCtx.Err()
		}))
		return nil
	})

	cancelClient := NewClient(nil, cancelHooks, nil)
	_, err = cancelClient.CompleteIsolated(candChildCtx, Request{
		Provider:   Provider{Name: "parentcancel", API: "mock"},
		Model:      "m",
		MaxRetries: 1,
		Messages:   []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Bei explizitem Cancel des Eltern-Kontexts muss context.Canceled durchgereicht werden, bekam %v", err)
	}
}

func TestReviewRequestBuilderStages1To4AndConflictError(t *testing.T) {
	prov := Provider{
		Name: "openrouter",
		API:  "chat",
		Body: map[string]any{
			"temperature":      0.8,
			"top_p":            0.95,
			"from_provider":    "p",
			"dropped":          "from-provider",
			"reasoning_effort": "low",
			"reasoning": map[string]any{
				"effort":  "low",
				"summary": "auto",
			},
			"output_config": map[string]any{
				"effort": "low",
			},
		},
		Reasoning: ReasoningConfig{
			Field: "reasoning/effort",
		},
		Models: map[string]any{
			"openai/gpt-5": map[string]any{
				"body": map[string]any{
					"temperature": 0.5,
					"from_model":  "m",
					"dropped":     nil,
					"reasoning": map[string]any{
						"effort": "medium",
					},
					"generationConfig": map[string]any{
						"thinkingConfig": map[string]any{
							"thinkingLevel": "low",
						},
					},
				},
			},
		},
	}

	triggerBody := map[string]any{
		"temperature":  0.1,
		"from_trigger": "t",
	}

	req, err := NewReviewRequestBuilder(prov, "openai/gpt-5").
		WithMessages([]Message{{Role: "user", Content: "review diff"}}).
		WithTriggerBody(triggerBody).
		WithReasoning("high").
		WithMaxRetries(2).
		Build()
	if err != nil {
		t.Fatalf("ReviewRequestBuilder.Build Fehler: %v", err)
	}

	if !req.Isolated {
		t.Fatal("Request.Isolated muss true sein")
	}
	if req.Tools != nil {
		t.Fatalf("Request.Tools muss nil sein, bekam %#v", req.Tools)
	}
	if req.MaxRetries != 2 {
		t.Fatalf("Request.MaxRetries = %d, erwartet 2", req.MaxRetries)
	}
	if req.Body["from_provider"] != "p" || req.Body["from_model"] != "m" || req.Body["from_trigger"] != "t" {
		t.Fatalf("Merge-Werte unerwartet: %#v", req.Body)
	}
	if req.Body["temperature"] != 0.1 || req.Body["top_p"] != 0.95 {
		t.Fatalf("Merge-Priorität (Provider -> Model -> Trigger) verletzt: %#v", req.Body)
	}
	if _, exists := req.Body["dropped"]; exists {
		t.Fatalf("Mit nil überschriebener Schlüssel hätte entfernt werden müssen: %#v", req.Body)
	}

	reasoningObj, ok := req.Body["reasoning"].(map[string]any)
	if !ok || reasoningObj["effort"] != "high" || reasoningObj["summary"] != "auto" {
		t.Fatalf("Gemapptes Reasoning-Feld unerwartet: %#v", req.Body["reasoning"])
	}
	for _, stale := range []string{"reasoning_effort", "output_config", "generationConfig"} {
		if _, exists := req.Body[stale]; exists {
			t.Fatalf("Widersprechendes Reasoning-Feld %q hätte entfernt/überschrieben werden müssen: %#v", stale, req.Body)
		}
	}

	// Fallback auf reasoning_effort bei leerem Provider.Reasoning.Field.
	fallbackProv := Provider{
		Name: "openai",
		API:  "chat",
		Body: map[string]any{"reasoning_effort": "low"},
	}
	fallbackReq, err := NewReviewRequestBuilder(fallbackProv, "o3").
		WithReasoning("xhigh").
		Build()
	if err != nil {
		t.Fatalf("Fallback Reasoning Build Fehler: %v", err)
	}
	if fallbackReq.Body["reasoning_effort"] != "xhigh" {
		t.Fatalf("Fallback reasoning_effort = %#v, erwartet xhigh", fallbackReq.Body["reasoning_effort"])
	}

	// Konfliktfehler bei widersprechendem triggerBody (gleiches Feld, abweichender Wert).
	_, err = NewReviewRequestBuilder(prov, "openai/gpt-5").
		WithTriggerBody(map[string]any{
			"reasoning": map[string]any{"effort": "low"},
		}).
		WithReasoning("high").
		Build()
	if err == nil {
		t.Fatal("Erwartete Konfigurationsfehler bei widersprechendem triggerBody.reasoning.effort")
	}

	// Konfliktfehler bei widersprechendem alternativen Reasoning-Feld im triggerBody.
	_, err = NewReviewRequestBuilder(prov, "openai/gpt-5").
		WithTriggerBody(map[string]any{
			"reasoning_effort": "low",
		}).
		WithReasoning("high").
		Build()
	if err == nil {
		t.Fatal("Erwartete Konfigurationsfehler bei widersprechendem triggerBody.reasoning_effort")
	}

	// Konfliktfehler bei skalarem Blockierer im triggerBody.
	_, err = NewReviewRequestBuilder(prov, "openai/gpt-5").
		WithTriggerBody(map[string]any{
			"reasoning": "low",
		}).
		WithReasoning("high").
		Build()
	if err == nil {
		t.Fatal("Erwartete Konfigurationsfehler bei skalarem triggerBody.reasoning")
	}

	// Identischer Reasoning-Wert im triggerBody verursacht keinen Konflikt.
	sameReq, err := NewReviewRequestBuilder(prov, "openai/gpt-5").
		WithTriggerBody(map[string]any{
			"reasoning": map[string]any{"effort": "high"},
		}).
		WithReasoning("high").
		Build()
	if err != nil {
		t.Fatalf("Identischer Reasoning-Wert im triggerBody darf keinen Fehler liefern: %v", err)
	}
	if rm, _ := sameReq.Body["reasoning"].(map[string]any); rm["effort"] != "high" {
		t.Fatalf("Identischer Reasoning-Wert unerwartet: %#v", sameReq.Body)
	}

	// Fail-closed bei leerem Provider oder Modell.
	if _, err := NewReviewRequestBuilder(Provider{Name: ""}, "m").Build(); err == nil {
		t.Fatal("Leerer Provider muss fehlschlagen")
	}
	if _, err := NewReviewRequestBuilder(Provider{Name: "openai"}, " ").Build(); err == nil {
		t.Fatal("Leeres Modell muss fehlschlagen")
	}
}

func TestReviewRequestBuilderStage5IsolationAndNoInputMutation(t *testing.T) {
	provTags := []string{"a", "b"}
	origProv := Provider{
		Name: "codex",
		API:  "codex",
		Body: map[string]any{
			"previous_response_id": "resp_123",
			"conversation_id":      "conv_456",
			"session_id":           "sess_789",
			"tools":                []any{map[string]any{"name": "terminal"}},
			"include":              provTags,
			"nested":               map[string]any{"k": "v"},
		},
		Headers: map[string]string{"X-Orig": "1"},
		Models: map[string]any{
			"gpt-5-codex": map[string]any{
				"body": map[string]any{
					"store": true,
				},
			},
		},
	}
	origTriggerBody := map[string]any{
		"session_id": "sess_override",
		"extra":      map[string]any{"flag": true},
	}
	origMsgs := []Message{
		{
			Role:    "user",
			Content: []ContentPart{{Type: "text", Text: "hi"}},
			Extras:  map[string]any{"meta": "keep-orig"},
		},
	}

	snapProv := origProv.Clone()
	snapTrigger := cloneAnyValue(origTriggerBody).(map[string]any)
	snapMsgs := CloneMessages(origMsgs)

	req, err := NewReviewRequestBuilder(origProv, "gpt-5-codex").
		WithMessages(origMsgs).
		WithTriggerBody(origTriggerBody).
		Build()
	if err != nil {
		t.Fatalf("Codex Build Fehler: %v", err)
	}

	for _, forbidden := range []string{"previous_response_id", "conversation_id", "session_id", "tools"} {
		if _, exists := req.Body[forbidden]; exists {
			t.Fatalf("Stufe 5 hätte %q entfernen müssen: %#v", forbidden, req.Body)
		}
	}
	if req.Body["store"] != false {
		t.Fatalf("Codex store muss false sein, bekam %#v", req.Body["store"])
	}

	// Built Request mutieren und Eingaben auf Unveränderlichkeit prüfen.
	req.Body["nested"].(map[string]any)["k"] = "mutated"
	req.Body["extra"].(map[string]any)["flag"] = false
	req.Body["include"].([]string)[0] = "mutated"
	req.Messages[0].Extras["meta"] = "mutated"
	req.Messages[0].Content.([]ContentPart)[0].Text = "mutated"

	if !reflect.DeepEqual(origProv, snapProv) || provTags[0] != "a" {
		t.Fatalf("Eingabe-Provider wurde mutiert: got=%#v want=%#v", origProv, snapProv)
	}
	if !reflect.DeepEqual(origTriggerBody, snapTrigger) {
		t.Fatalf("Eingabe-TriggerBody wurde mutiert: got=%#v want=%#v", origTriggerBody, snapTrigger)
	}
	if !reflect.DeepEqual(origMsgs, snapMsgs) {
		t.Fatalf("Eingabe-Messages wurden mutiert: got=%#v want=%#v", origMsgs, snapMsgs)
	}

	// Bedingtes store: false Verhalten über alle API-Typen.
	storeCases := []struct {
		name      string
		prov      Provider
		trigBody  map[string]any
		wantStore bool
		wantVal   bool
	}{
		{
			name:      "codex-without-store",
			prov:      Provider{Name: "codex", API: "codex"},
			wantStore: true,
			wantVal:   false,
		},
		{
			name:      "responses-api-without-store",
			prov:      Provider{Name: "openai-resp", API: "responses"},
			wantStore: true,
			wantVal:   false,
		},
		{
			name:      "chat-with-responses-payload",
			prov:      Provider{Name: "openai", API: "chat"},
			trigBody:  map[string]any{"input": "hi"},
			wantStore: true,
			wantVal:   false,
		},
		{
			name:      "chat-with-explicit-store-true",
			prov:      Provider{Name: "openai", API: "chat"},
			trigBody:  map[string]any{"store": true},
			wantStore: true,
			wantVal:   false,
		},
		{
			name:      "chat-standard-no-store-injection",
			prov:      Provider{Name: "openai", API: "chat"},
			trigBody:  map[string]any{"temperature": 0.2},
			wantStore: false,
		},
		{
			name:      "anthropic-no-store-injection",
			prov:      Provider{Name: "anthropic", API: "anthropic"},
			trigBody:  map[string]any{"temperature": 0.2},
			wantStore: false,
		},
		{
			name:      "gemini-no-store-injection",
			prov:      Provider{Name: "gemini", API: "gemini"},
			trigBody:  map[string]any{"temperature": 0.2},
			wantStore: false,
		},
		{
			name:      "anthropic-existing-store-forced-false",
			prov:      Provider{Name: "anthropic", API: "anthropic"},
			trigBody:  map[string]any{"store": true},
			wantStore: true,
			wantVal:   false,
		},
	}

	for _, tc := range storeCases {
		t.Run(tc.name, func(t *testing.T) {
			built, err := NewReviewRequestBuilder(tc.prov, "model-x").
				WithTriggerBody(tc.trigBody).
				Build()
			if err != nil {
				t.Fatalf("%s Build Fehler: %v", tc.name, err)
			}
			val, hasStore := built.Body["store"]
			if hasStore != tc.wantStore {
				t.Fatalf("%s: hasStore=%v, erwartet %v (body=%#v)", tc.name, hasStore, tc.wantStore, built.Body)
			}
			if tc.wantStore && val != tc.wantVal {
				t.Fatalf("%s: store=%v, erwartet %v", tc.name, val, tc.wantVal)
			}
		})
	}
}

func TestCompleteIsolatedContextHelper(t *testing.T) {
	var nilCtx context.Context
	if IsIsolatedContext(nilCtx) {
		t.Fatal("nil context darf nicht isoliert sein")
	}
	if IsIsolatedContext(context.Background()) {
		t.Fatal("Background context darf nicht isoliert sein")
	}
	isoCtx := WithIsolatedContext(context.Background())
	if !IsIsolatedContext(isoCtx) {
		t.Fatal("WithIsolatedContext muss isolierten Kontext liefern")
	}
	childCtx, cancel := context.WithTimeout(isoCtx, time.Second)
	defer cancel()
	if !IsIsolatedContext(childCtx) {
		t.Fatal("Abgeleiteter Child-Context muss Isolationsmarker behalten")
	}
}
