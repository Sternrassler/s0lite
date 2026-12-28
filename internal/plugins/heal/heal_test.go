package heal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func setupHealTest(t *testing.T, handler http.HandlerFunc) (*core.Config, *core.HookRegistry, *llm.Client, *chat.Store, *httptest.Server) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{"url": srv.URL, "key": ""},
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient(cfg, hooks, srv.Client())
	hooks.After("llm.current", -10, func(call *core.Call) error {
		cur, _ := call.Result.(llm.Current)
		if cur.Provider.URL == "" {
			cur.Provider = llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true}
		}
		if cur.Model == "" {
			cur.Model = "mock-model"
		}
		call.SetResult(cur)
		return nil
	})
	store := chat.NewStore(cfg, hooks, cmds, nil)
	ext := NewExtension(cfg, hooks, client)
	testutil.InitPlugin(ext.Plugin(), hooks, nil)
	return cfg, hooks, client, store, srv
}

func TestHealNormalReplyNoRetry(t *testing.T) {
	var calls atomic.Int32
	_, _, client, _, srv := setupHealTest(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"normale antwort\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete Fehler: %v", err)
	}
	if resp.Message.Text() != "normale antwort" || calls.Load() != 1 {
		t.Fatalf("Unerwartet: text=%q calls=%d", resp.Message.Text(), calls.Load())
	}
}

func TestHealFirstRetryUnchangedAndSecondRetryWithTempUserHint(t *testing.T) {
	// Fall 1: 1. Antwort leer, 2. unveränderte Wiederholung liefert Text.
	t.Run("first-retry-succeeds-unchanged", func(t *testing.T) {
		var calls atomic.Int32
		var firstMsgs, secondMsgs []llm.Message
		_, _, client, _, srv := setupHealTest(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Messages []llm.Message `json:"messages"`
			}
			_ = json.Unmarshal(raw, &payload)
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				firstMsgs = payload.Messages
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			secondMsgs = payload.Messages
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"geheilt 1\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		})

		resp, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: "hallo"}},
		})
		if err != nil || resp.Message.Text() != "geheilt 1" {
			t.Fatalf("Heal Retry 1 unerwartet: resp=%#v err=%v", resp, err)
		}
		if calls.Load() != 2 || len(firstMsgs) != len(secondMsgs) {
			t.Fatalf("1. Retry muss unverändert sein: calls=%d len1=%d len2=%d", calls.Load(), len(firstMsgs), len(secondMsgs))
		}
	})

	// Fall 2: 2x leer, 3. Versuch mit temporärer User-Nachricht (nicht im Store persistiert!).
	t.Run("second-retry-uses-temp-user-hint-not-persisted", func(t *testing.T) {
		var calls atomic.Int32
		var thirdMsgs []llm.Message
		cfg, hooks, client, store, _ := setupHealTest(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Messages []llm.Message `json:"messages"`
			}
			_ = json.Unmarshal(raw, &payload)
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n <= 2 {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"   \"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			thirdMsgs = payload.Messages
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"geheilt 2\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		})

		ag := agent.NewAgent(store, client, nil, hooks, core.NewCommandRegistry(), cfg)
		if err := ag.Turn(context.Background(), "bitte antworten"); err != nil {
			t.Fatalf("Turn Fehler: %v", err)
		}
		if calls.Load() != 3 {
			t.Fatalf("Aufrufe = %d, erwartet 3", calls.Load())
		}
		if len(thirdMsgs) == 0 || thirdMsgs[len(thirdMsgs)-1].Role != "user" || !strings.Contains(thirdMsgs[len(thirdMsgs)-1].Text(), "empty") {
			t.Fatalf("2. Retry fehlte temporäre Hinweis-Nachricht: %#v", thirdMsgs)
		}
		// Temporärer Hinweis darf NICHT in store.Messages() stehen.
		for _, m := range store.Messages() {
			if strings.Contains(m.Text(), "previous reply was empty") {
				t.Fatalf("Temporäre Hinweis-Nachricht darf nicht persistiert werden: %#v", m)
			}
		}
	})
}

func TestHealThreeEmptyRepliesReturnsExactError(t *testing.T) {
	var calls atomic.Int32
	_, _, client, _, srv := setupHealTest(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})

	_, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
		Model:    "m",
		Messages: []llm.Message{{Role: "user", Content: "hallo"}},
	})
	if err == nil || err.Error() != ThreeEmptyRepliesErr {
		t.Fatalf("Fehler = %v, erwartet %q", err, ThreeEmptyRepliesErr)
	}
	if calls.Load() != 3 {
		t.Fatalf("Aufrufe = %d, erwartet exakt 3 (Initial + 2 Retries)", calls.Load())
	}
}

func TestHealTypedHookErrorsResultOverrideAndPluginRegistrar(t *testing.T) {
	t.Run("type-errors-and-call-result-and-err-guards", func(t *testing.T) {
		var calls atomic.Int32
		_, hooks, client, _, srv := setupHealTest(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		})

		req := llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: "hi"}},
		}

		// Typfehler auf Arg 0 / Arg 1 / Arg 2 werden explizit als Fehler propagiert.
		if _, err := hooks.Invoke("llm.complete", nil, "not-a-response", req, client); err == nil {
			t.Fatal("erwartete Typfehler für Arg 0 (llm.Response)")
		}
		if _, err := hooks.Invoke("llm.complete", nil, llm.Response{}, "not-a-request", client); err == nil {
			t.Fatal("erwartete Typfehler für Arg 1 (llm.Request)")
		}
		if _, err := hooks.Invoke("llm.complete", nil, llm.Response{}, req, "not-a-client"); err == nil {
			t.Fatal("erwartete Typfehler für Arg 2 (*llm.Client)")
		}

		// call.Err != nil darf keinen Retry auslösen.
		origErr := io.EOF
		if _, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
			return llm.Response{}, origErr
		}, llm.Response{}, req, client); !errors.Is(err, origErr) || err.Error() != origErr.Error() {
			t.Fatalf("erwartete origErr=%v, bekam %v", origErr, err)
		}

		// Ein nicht-leeres call.Result überschreibt leeres Args[0] und verhindert unnötigen Retry.
		nonEmpty := llm.Response{Message: llm.Message{Role: "assistant", Content: "from-result"}}
		res, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
			return nonEmpty, nil
		}, llm.Response{}, req, client)
		if err != nil {
			t.Fatalf("unerwarteter Fehler mit call.Result: %v", err)
		}
		if got, ok := res.(llm.Response); !ok || got.Message.Text() != "from-result" {
			t.Fatalf("call.Result unerwartet: %#v", res)
		}
		if calls.Load() != 0 {
			t.Fatalf("bei nicht-leerem call.Result darf kein Retry erfolgen (calls=%d)", calls.Load())
		}
	})

	t.Run("plugin-registrar-after-typed2", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("HOME", filepath.Join(base, "user"))
		t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"registrar-healed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)

		hooks := core.NewHookRegistry()
		cmds := core.NewCommandRegistry()
		cfg, err := core.NewConfigWithHooks(base, "", hooks)
		if err != nil {
			t.Fatal(err)
		}
		client := llm.NewClient(cfg, hooks, srv.Client())
		ext := NewExtension(cfg, hooks, client)

		plugins := core.NewPluginRegistry()
		core.NewKernel(cfg, hooks, cmds, plugins, nil)
		plugins.RegisterBundled(ext.Plugin())
		cfg.SetPluginRegistry(plugins)
		plugins.Load(base, cfg)

		resp, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: "hi"}},
		})
		if err != nil || resp.Message.Text() != "registrar-healed" {
			t.Fatalf("Plugin-Heal unerwartet: resp=%#v err=%v", resp, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("Aufrufe = %d, erwartet 2", calls.Load())
		}

		// Nach Deaktivieren des Plugins darf der über reg.After registrierte Hook nicht mehr laufen.
		if err := cfg.Save(map[string]any{"plugins": map[string]any{PluginName: false}}, false); err != nil {
			t.Fatal(err)
		}
		plugins.Load(base, cfg)
		calls.Store(0)
		resp, err = client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: "hi"}},
		})
		if err != nil || resp.Message.Text() != "" || calls.Load() != 1 {
			t.Fatalf("deaktiviertes Plugin durfte nicht heilen: resp=%#v err=%v calls=%d", resp, err, calls.Load())
		}
	})
}
