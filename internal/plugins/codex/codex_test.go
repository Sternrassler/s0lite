package codex

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/tui"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func makeTestJWT(t *testing.T, expUnix int64, accountID string) string {
	t.Helper()
	hdr, err := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{
		"exp": expUnix,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
		},
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func setupCodexTestPlugin(t *testing.T, adapter *Adapter) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.PluginRegistry) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "s0home")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvAccessToken)
		_ = os.Unsetenv(EnvRefreshToken)
	})

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	k := core.NewKernel(cfg, hooks, cmds, plugins, nil)
	if adapter == nil {
		adapter = NewAdapter()
	}
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	return cfg, hooks, cmds, plugins
}

func TestCodexPresetModelsAndFetchTokenRefreshHeaders(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	// Token läuft in 30s ab (<= 60s) -> muss automatisch erneuert werden!
	expiringJWT := makeTestJWT(t, fakeNow.Add(30*time.Second).Unix(), "acct-old")
	freshJWT := makeTestJWT(t, fakeNow.Add(1*time.Hour).Unix(), "acct-fresh")

	var refreshHits atomic.Int32
	var gotModelsQuery, gotAuth, gotAccountID, gotSessionID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			refreshHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), "grant_type=refresh_token") || !strings.Contains(string(raw), "refresh_token=rt-initial") {
				http.Error(w, "bad refresh request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  freshJWT,
				"refresh_token": "rt-rotated",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/models":
			gotModelsQuery = r.URL.RawQuery
			gotAuth = r.Header.Get("Authorization")
			gotAccountID = r.Header.Get("ChatGPT-Account-ID")
			gotSessionID = r.Header.Get("session-id")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.3-codex"},{"slug":"gpt-5.2-codex"}]}`)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.AuthBaseURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return fakeNow }

	cfg, hooks, _, _ := setupCodexTestPlugin(t, adapter)

	prov, ok := llm.ProviderFromConfig(cfg, "codex")
	if !ok {
		t.Fatal("Codex-Preset fehlt nach core.config.load")
	}
	if prov.Title != "OpenAI Codex" || prov.URL != DefaultURL || prov.EffectiveKey() != "" || prov.EffectiveAPI() != "codex" {
		t.Fatalf("Codex-Preset unerwartet: %#v", prov)
	}
	if prov.Reasoning.Field != "reasoning/effort" {
		t.Fatalf("Reasoning-Config unerwartet: %#v", prov.Reasoning)
	}

	// Tokens direkt in .env schreiben (simuliert frisches Lesen pro Request aus .env)
	envPath := filepath.Join(cfg.Closest(), ".env")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte(EnvAccessToken+"="+expiringJWT+"\n"+EnvRefreshToken+"=rt-initial\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	testProv := prov
	testProv.URL = srv.URL

	models, err := client.Models(context.Background(), testProv)
	if err != nil {
		t.Fatalf("Models Fehler: %v", err)
	}
	if gotModelsQuery != "client_version="+core.Version {
		t.Fatalf("Models Query = %q, erwartet client_version=%s", gotModelsQuery, core.Version)
	}
	if !slices.Equal(models, []string{"gpt-5.2-codex", "gpt-5.3-codex"}) {
		t.Fatalf("Models = %v", models)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Auto-Refresh Aufrufe = %d, erwartet 1", refreshHits.Load())
	}
	if gotAuth != "Bearer "+freshJWT || gotAccountID != "acct-fresh" || gotSessionID == "" {
		t.Fatalf("llm.fetch Header unerwartet: auth=%q acct=%q session=%q", gotAuth, gotAccountID, gotSessionID)
	}

	// Prüfen, dass aktualisierte Tokens mit 0600 in .env gespeichert wurden und beim 2. Request nicht erneut refresht werden.
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("os.Stat(%s) Fehler: %v", envPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != freshJWT || envMap[EnvRefreshToken] != "rt-rotated" {
		t.Fatalf("Aktualisierte Tokens in .env unerwartet: %#v", envMap)
	}

	if _, err := client.Models(context.Background(), testProv); err != nil {
		t.Fatalf("2. Models Fehler: %v", err)
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("Frisches Token hätte keinen 2. Refresh auslösen dürfen (hits=%d)", refreshHits.Load())
	}
}

func TestCodexResponsesPayloadStreamingReasoningRoundtripAndCodexOnly(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	validJWT := makeTestJWT(t, fakeNow.Add(1*time.Hour).Unix(), "acct-1")

	var capturedCodexPayloads []map[string]any
	var capturedChatPayload map[string]any
	var codexSeq atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)

		if r.URL.Path == "/chat/completions" {
			capturedChatPayload = payload
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chat-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		if r.URL.Path != "/responses" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		capturedCodexPayloads = append(capturedCodexPayloads, payload)
		w.Header().Set("Content-Type", "text/event-stream")

		if codexSeq.Add(1) == 1 {
			_, _ = io.WriteString(w, strings.Join([]string{
				`event: response.reasoning_summary_text.delta`,
				`data: {"type":"response.reasoning_summary_text.delta","delta":"Planung..."}`,
				``,
				`event: response.output_item.done`,
				`data: {"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Planung..."}],"encrypted_content":"enc-blob-1"}}`,
				``,
				`event: response.output_text.delta`,
				`data: {"type":"response.output_text.delta","delta":"Ich starte terminal."}`,
				``,
				`event: response.output_item.added`,
				`data: {"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_codex_1","name":"terminal","arguments":""}}`,
				``,
				`event: response.function_call_arguments.delta`,
				`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"command\":\"id\"}"}`,
				``,
				`event: response.output_item.done`,
				`data: {"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_codex_1","name":"terminal","arguments":"{\"command\":\"id\"}"}}`,
				``,
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"model":"gpt-5.3-codex","usage":{"input_tokens":80,"output_tokens":20,"total_tokens":100,"input_tokens_details":{"cached_tokens":64}}}}`,
				``,
			}, "\n"))
			return
		}

		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"fertig\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n")
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupCodexTestPlugin(t, adapter)
	if err := cfg.SetEnv(EnvAccessToken, validJWT); err != nil {
		t.Fatal(err)
	}

	var callingCount atomic.Int32
	hooks.After("llm.calling", 0, func(_ *core.Call) error {
		callingCount.Add(1)
		return nil
	})

	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := Preset()
	prov.URL = srv.URL

	var streamedText, streamedThink strings.Builder
	var onCalls []llm.ToolCall

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.3-codex",
		Body: map[string]any{
			"instructions": "Explizite Instruktion",
			"reasoning":    map[string]any{"effort": "high"},
		},
		Messages: []llm.Message{
			{Role: "system", Content: "Systemregel"},
			{
				Role: "user",
				Content: []llm.ContentPart{
					{Type: "text", Text: "Prüfe Bild"},
					{Type: "image_url", ImageURL: &llm.ImageURL{URL: "https://example.com/a.png", Detail: "high"}},
				},
			},
		},
		Tools: []llm.ToolDef{
			{
				Type: "function",
				Function: llm.ToolDefFunction{
					Name:        "terminal",
					Description: "Shell",
					Parameters:  map[string]any{"type": "object"},
				},
			},
		},
		OnText:  func(s string) { streamedText.WriteString(s) },
		OnThink: func(s string) { streamedThink.WriteString(s) },
		OnCall:  func(tc llm.ToolCall) { onCalls = append(onCalls, tc) },
	})
	if err != nil {
		t.Fatalf("Codex Complete #1 Fehler: %v", err)
	}

	p0 := capturedCodexPayloads[0]
	if p0["store"] != false || p0["stream"] != true {
		t.Fatalf("store/stream unerwartet: store=%v stream=%v", p0["store"], p0["stream"])
	}
	if p0["instructions"] != "Explizite Instruktion" {
		t.Fatalf("body.instructions Override fehlgeschlagen: %#v", p0["instructions"])
	}
	inc := p0["include"].([]any)
	if !slices.Contains(inc, any("reasoning.encrypted_content")) {
		t.Fatalf("include fehlt reasoning.encrypted_content: %#v", inc)
	}
	rm := p0["reasoning"].(map[string]any)
	if rm["summary"] != "auto" || rm["effort"] != "high" {
		t.Fatalf("reasoning Feld unerwartet: %#v", rm)
	}
	tools0 := p0["tools"].([]any)
	tool0 := tools0[0].(map[string]any)
	if tool0["type"] != "function" || tool0["name"] != "terminal" || tool0["function"] != nil {
		t.Fatalf("Flache Tools erwartet, bekam %#v", tool0)
	}
	input0 := p0["input"].([]any)
	devItem := input0[0].(map[string]any)
	if devItem["role"] != "developer" || devItem["content"].([]any)[0].(map[string]any)["text"] != "Systemregel" {
		t.Fatalf("Führender developer-Input unerwartet: %#v", devItem)
	}
	usrContent := input0[1].(map[string]any)["content"].([]any)
	if usrContent[0].(map[string]any)["type"] != "input_text" || usrContent[1].(map[string]any)["type"] != "input_image" {
		t.Fatalf("User input_text/input_image unerwartet: %#v", usrContent)
	}

	if resp.Usage.PromptTokens != 80 || resp.Usage.CompletionTokens != 20 || resp.Usage.TotalTokens != 100 || resp.Usage.CachedTokens != 64 {
		t.Fatalf("Usage unerwartet: %#v", resp.Usage)
	}
	if streamedText.String() != "Ich starte terminal." || streamedThink.String() != "Planung..." {
		t.Fatalf("Stream-Callbacks unerwartet: text=%q think=%q", streamedText.String(), streamedThink.String())
	}
	if callingCount.Load() == 0 {
		t.Fatal("llm.Calling() wurde bei Codex function_call nicht ausgelöst")
	}
	if len(onCalls) != 1 || onCalls[0].ID != "call_codex_1" || onCalls[0].Function.Name != "terminal" {
		t.Fatalf("ToolCall unerwartet: %#v", onCalls)
	}
	if resp.Message.Extras["llm.reasoning"] != "Planung..." {
		t.Fatalf("Extras[llm.reasoning] = %#v", resp.Message.Extras["llm.reasoning"])
	}
	if _, ok := resp.Message.Extras["codex.reasoning"]; !ok {
		t.Fatalf("Extras[codex.reasoning] fehlt: %#v", resp.Message.Extras)
	}

	// 2. Turn an Codex: codex.reasoning, output_text, function_call und function_call_output werden gesendet; default instructions="".
	history := []llm.Message{
		{Role: "system", Content: "Systemregel"},
		{Role: "user", Content: "hi"},
		resp.Message,
		{Role: "tool", ToolCallID: "call_codex_1", Name: "terminal", Content: "uid=1000"},
	}
	if _, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.3-codex",
		Messages: history,
	}); err != nil {
		t.Fatalf("Codex Complete #2 Fehler: %v", err)
	}
	p1 := capturedCodexPayloads[1]
	if p1["instructions"] != "" {
		t.Fatalf("Default instructions = %#v, erwartet \"\"", p1["instructions"])
	}
	input1 := p1["input"].([]any)
	var sawEncReasoning, sawOutputText, sawFnCall, sawFnOut bool
	for _, rawItem := range input1 {
		m := rawItem.(map[string]any)
		switch m["type"] {
		case "reasoning":
			if m["encrypted_content"] == "enc-blob-1" {
				sawEncReasoning = true
			}
		case "function_call":
			if m["call_id"] == "call_codex_1" {
				sawFnCall = true
			}
		case "function_call_output":
			if m["call_id"] == "call_codex_1" && m["output"] == "uid=1000" {
				sawFnOut = true
			}
		}
		if m["role"] == "assistant" {
			if c, ok := m["content"].([]any); ok && len(c) > 0 && c[0].(map[string]any)["type"] == "output_text" {
				sawOutputText = true
			}
		}
	}
	if !sawEncReasoning || !sawOutputText || !sawFnCall || !sawFnOut {
		t.Fatalf("Codex Roundtrip unvollständig: enc=%v outText=%v fnCall=%v fnOut=%v input=%#v", sawEncReasoning, sawOutputText, sawFnCall, sawFnOut, input1)
	}

	// An Chat-Provider wird codex.reasoning NICHT mitgesendet (llm.Plain filtert _extras).
	if _, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "other-chat", URL: srv.URL, Key: "", HasKey: true, API: "chat"},
		Model:    "gpt-4o",
		Messages: history,
	}); err != nil {
		t.Fatalf("Chat Complete Fehler: %v", err)
	}
	chatRaw, _ := json.Marshal(capturedChatPayload)
	if strings.Contains(string(chatRaw), "codex.reasoning") || strings.Contains(string(chatRaw), "enc-blob-1") {
		t.Fatalf("codex.reasoning darf nicht an Nicht-Codex-Provider gesendet werden: %s", chatRaw)
	}
}

func testCodexDialogInfo(t *testing.T, arg any) (label string, choices []core.Choice, note string, ok bool) {
	t.Helper()
	switch b := arg.(type) {
	case *core.Box:
		ch, n := b.Snapshot()
		return b.DialogLabel(), ch, n, true
	case *tui.Box:
		ch, n := b.Snapshot()
		return b.DialogLabel(), ch, n, true
	default:
		t.Errorf("unerwarteter Dialog-Typ %T", arg)
		return "", nil, "", false
	}
}

func TestCodexDeviceLoginDialogKeepEscAndCLINoLogin(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	loginJWT := makeTestJWT(t, fakeNow.Add(1*time.Hour).Unix(), "acct-login")

	var userCodeHits atomic.Int32
	var pollHits atomic.Int32
	var cancelAfterFirstPoll atomic.Bool

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/accounts/deviceauth/usercode":
			userCodeHits.Add(1)
			// Enthält gezielt ANSI-Escape-Sequenzen zur Prüfung der Bereinigung via SanitizeTerminalText.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_auth_id":   "dev-1",
				"user_code":        "\x1b[31mABCD-1234\x1b[0m",
				"interval":         "1",
				"verification_uri": "https://auth.example/codex/device\x1b]0;evil\x07",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/accounts/deviceauth/token":
			n := pollHits.Add(1)
			if cancelAfterFirstPoll.Load() {
				http.Error(w, `{"error":"authorization_pending"}`, http.StatusForbidden)
				return
			}
			if n == 1 {
				http.Error(w, `{"error":"authorization_pending"}`, http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_code": "auth-code-9",
				"code_verifier":      "verifier-9",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  loginJWT,
				"refresh_token": "rt-from-login",
			})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer authSrv.Close()

	adapter := NewAdapter()
	adapter.AuthBaseURL = authSrv.URL
	adapter.HTTPClient = authSrv.Client()
	adapter.Now = func() time.Time { return fakeNow }
	adapter.Sleep = func(ctx context.Context, _ time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
			return nil
		}
	}

	cfg, hooks, cmds, _ := setupCodexTestPlugin(t, adapter)
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	modelExt := extensions.NewModelExtension(cfg, hooks, llm.NewClient(cfg, hooks, authSrv.Client()), ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. CLI `/provider codex` startet KEINEN Device-Code-Login.
	if code, err := cmds.Run(context.Background(), "/provider codex"); err != nil || code != 0 {
		t.Fatalf("/provider codex Fehler (%d, %v)", code, err)
	}
	if userCodeHits.Load() != 0 {
		t.Fatalf("CLI /provider codex darf keinen Login starten (userCodeHits=%d)", userCodeHits.Load())
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "codex" {
		t.Fatalf("Provider = %q, erwartet \"codex\"", prov)
	}

	// 2. Interaktives /provider -> codex -> Device-Code-Dialog (URL+Code+15m, Sanitized, Polling -> 0600 .env)
	hooks.After("input.asking", 0, func(c *core.Call) error {
		c.Result = true
		return nil
	})
	var seenNote string
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, _, note, ok := testCodexDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult("codex")
			return nil
		}
		seenNote = note
		<-c.Context.Done()
		return c.Context.Err()
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Interaktives /provider codex Login Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(seenNote, "https://auth.example/codex/device") || !strings.Contains(seenNote, "ABCD-1234") || !strings.Contains(seenNote, "15m") {
		t.Fatalf("Device-Code-Note unvollständig: %q", seenNote)
	}
	if strings.Contains(seenNote, "\x1b") || strings.Contains(seenNote, "\x07") {
		t.Fatalf("Device-Code-Note enthält nicht bereinigte Steuerzeichen: %q", seenNote)
	}
	envMap := cfg.Env()
	if envMap[EnvAccessToken] != loginJWT || envMap[EnvRefreshToken] != "rt-from-login" {
		t.Fatalf("Gespeicherte Tokens nach Login unerwartet: %#v", envMap)
	}
	envPath := filepath.Join(cfg.Closest(), ".env")
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("os.Stat(%s) Fehler: %v", envPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Dateirechte = %v, erwartet 0600", info.Mode().Perm())
	}

	// 3. Bestehender Login -> Nachfrage -> "keep" behält bestehende Tokens ohne neuen Device-Code-Request
	hitsBeforeKeep := userCodeHits.Load()
	hooks.Clear("input.run")
	var sawExistingChoice bool
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, choices, _, ok := testCodexDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult("codex")
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			sawExistingChoice = true
			c.SetResult("keep")
			return nil
		}
		return core.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider codex keep Fehler (%d, %v)", code, err)
	}
	if !sawExistingChoice || userCodeHits.Load() != hitsBeforeKeep {
		t.Fatalf("Bestehender Login hätte Nachfrage zeigen und keep wählen müssen: saw=%v hits=%d->%d", sawExistingChoice, hitsBeforeKeep, userCodeHits.Load())
	}

	// 4. Esc während neuem Device-Code-Polling bricht sauber ab und ändert aktiven Provider nicht.
	if err := cfg.Save(map[string]any{"provider": "openai"}, true); err != nil {
		t.Fatal(err)
	}
	cancelAfterFirstPoll.Store(true)
	hooks.Clear("input.run")
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, choices, _, ok := testCodexDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult("codex")
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("new")
			return nil
		}
		return core.ErrDialogCancelled
	})
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("Esc-Abbruch hätte (0, nil) liefern müssen, bekam (%d, %v)", code, err)
	}
	if prov, _ := modelExt.ActiveSelection(); prov != "openai" {
		t.Fatalf("Nach Esc-Abbruch darf aktiver Provider nicht geändert werden: %q", prov)
	}

	// 5. WithAskingSuppressed unterdrückt interaktiven Codex-Dialog.
	hooks.Clear("input.run")
	var suppressedDialogRan atomic.Bool
	hooks.Before("input.run", 0, func(_ *core.Call) error {
		suppressedDialogRan.Store(true)
		return core.ErrDialogCancelled
	})
	suppressedCtx := core.WithAskingSuppressed(context.Background())
	res, err := hooks.InvokeContext(suppressedCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui)
	if err != nil || res != PresetName || suppressedDialogRan.Load() {
		t.Fatalf("WithAskingSuppressed hätte Codex-Dialog unterdrücken müssen: res=%v err=%v ran=%v", res, err, suppressedDialogRan.Load())
	}

	// 6. Timeout während Device-Code-Polling liefert deterministisch context.DeadlineExceeded
	// (Deadline startet erst im Device-Login-Dialog, nicht vor dem HTTP-Device-Code-Request).
	hooks.Clear("input.run")
	var sawDeviceDialog atomic.Bool
	hooks.Before("input.run", 0, func(c *core.Call) error {
		label, choices, _, ok := testCodexDialogInfo(t, c.Args[0])
		if !ok {
			return core.ErrDialogCancelled
		}
		if label == "Provider" {
			c.SetResult("codex")
			return nil
		}
		if len(choices) == 2 && choices[0].Value == "keep" {
			c.SetResult("new")
			return nil
		}
		sawDeviceDialog.Store(true)
		dlgTimeoutCtx, dlgTimeoutCancel := context.WithTimeout(c.Context, 5*time.Millisecond)
		defer dlgTimeoutCancel()
		<-dlgTimeoutCtx.Done()
		return dlgTimeoutCtx.Err()
	})
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer timeoutCancel()
	if _, err := hooks.InvokeContext(timeoutCtx, "model.choose_provider", func(_ context.Context, _ *core.Call) (any, error) {
		return PresetName, nil
	}, llm.ListProviders(cfg), cfg, hooks, ui); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Timeout hätte context.DeadlineExceeded liefern müssen, bekam: %v", err)
	}
	if !sawDeviceDialog.Load() {
		t.Fatal("Timeout-Test hätte den Device-Login-Dialog erreichen müssen")
	}
}

func TestCodexRateLimitHeadersAndEventFallback(t *testing.T) {
	adapter := NewAdapter()
	cfg, hooks, _, _ := setupCodexTestPlugin(t, adapter)
	expFuture := time.Now().Add(time.Hour).Unix()
	t.Setenv(EnvAccessToken, makeTestJWT(t, expFuture, "acct-rl"))
	t.Setenv(EnvRefreshToken, "rt-rl")

	// 1. Header hat Vorrang vor Event; primary=10080min -> Secondary (Wk), secondary=300min -> FiveHour (5h);
	// leere Familie wird ignoriert; Modell-Match bevorzugt.
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if mode.Load() == 0 {
			w.Header().Set("x-codex-empty-limit-name", "leer")
			w.Header().Set("x-codex-primary-used-percent", "44")
			w.Header().Set("x-codex-primary-window-minutes", "10080")
			w.Header().Set("x-codex-primary-reset-at", "1792483863")
			w.Header().Set("x-codex-secondary-used-percent", "12")
			w.Header().Set("x-codex-secondary-window-minutes", "300")
			w.Header().Set("x-codex-secondary-reset-at", "1792400000")
			w.Header().Set("x-codex-bengalfox-limit-name", "gpt-5.3-codex-spark")
			w.Header().Set("x-codex-bengalfox-primary-used-percent", "7")
			w.Header().Set("x-codex-bengalfox-primary-window-minutes", "300")
			_, _ = io.WriteString(w, "data: {\"type\":\"codex.rate_limits\",\"primary\":{\"used_percent\":99,\"window_minutes\":300}}\n\n"+
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.3-codex-spark\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n")
			return
		}
		// Ohne Header -> Event codex.rate_limits wird als Sekundärquelle genutzt.
		_, _ = io.WriteString(w, "data: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary\":{\"used_percent\":15,\"window_minutes\":300,\"resets_at\":1792411111},\"secondary\":{\"used_percent\":60,\"limit_window_seconds\":604800,\"resets_at\":1792999999}}}\n\n"+
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ev\"}\n\n"+
			"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.4\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n")
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := llm.Provider{Name: "codex", URL: srv.URL, API: "codex", HasKey: true}

	resp, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.3-codex-spark",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete(Header) Fehler: %v", err)
	}
	if resp.RateLimits == nil || resp.RateLimits.FiveHour == nil || resp.RateLimits.FiveHour.UsedPercent != 7 {
		t.Fatalf("Modell-Match x-codex-bengalfox erwartet (7%%), bekam %+v", resp.RateLimits)
	}

	// Generisches Modell fällt auf Familie "codex" zurück (44% Woche, 12% 5h; Event 99% verworfen).
	respGen, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.4",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete(Codex) Fehler: %v", err)
	}
	if respGen.RateLimits == nil || respGen.RateLimits.FiveHour == nil || respGen.RateLimits.FiveHour.UsedPercent != 12 ||
		respGen.RateLimits.Secondary == nil || respGen.RateLimits.Secondary.UsedPercent != 44 || respGen.RateLimits.SecondaryLabel != "Wk" {
		t.Fatalf("Codex-Header Zuordnung unerwartet: %+v", respGen.RateLimits)
	}

	// Leerer Snapshot liefert nil.
	emptyHdr := http.Header{}
	emptyHdr.Set("x-codex-limit-name", "codex")
	if got := parseCodexRateLimitHeaders(emptyHdr, "codex", "gpt-5.4"); got != nil {
		t.Fatalf("Leerer Snapshot darf keine RateLimits erzeugen, bekam %+v", got)
	}

	// Event-Fallback ohne Header.
	mode.Store(1)
	respEv, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.4",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete(Event) Fehler: %v", err)
	}
	if respEv.RateLimits == nil || respEv.RateLimits.FiveHour == nil || respEv.RateLimits.FiveHour.UsedPercent != 15 ||
		respEv.RateLimits.Secondary == nil || respEv.RateLimits.Secondary.UsedPercent != 60 || respEv.RateLimits.Secondary.WindowMinutes != 10080 {
		t.Fatalf("codex.rate_limits Event-Fallback unerwartet: %+v", respEv.RateLimits)
	}
}

func TestCodexRateLimitHeadersIgnoreUnrelatedModelFamily(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("x-codex-bengalfox-limit-name", "gpt-5.3-codex-spark")
	hdr.Set("x-codex-bengalfox-primary-used-percent", "77")
	hdr.Set("x-codex-bengalfox-primary-window-minutes", "300")

	if got := parseCodexRateLimitHeaders(hdr, "codex", "gpt-5.4"); got != nil {
		t.Fatalf("Unpassende Header-Familie ohne generisches codex-Limit darf nicht für gpt-5.4 übernommen werden: %+v", got)
	}
	if got := parseCodexRateLimitHeaders(hdr, "codex", "gpt-5.3-codex-spark"); got == nil || got.FiveHour == nil || got.FiveHour.UsedPercent != 77 {
		t.Fatalf("Passendes Modell gpt-5.3-codex-spark muss Spark-Limit liefern: %+v", got)
	}
}

func TestCodexRateLimitHeadersBaseModelVsSparkWithGenericFallback(t *testing.T) {
	hdr := http.Header{}
	// Generisches codex-Limit (Basismodell) und Spark-Variante gleichzeitig vorhanden.
	hdr.Set("x-codex-primary-used-percent", "33")
	hdr.Set("x-codex-primary-window-minutes", "300")
	hdr.Set("x-codex-secondary-used-percent", "66")
	hdr.Set("x-codex-secondary-window-minutes", "10080")
	hdr.Set("x-codex-bengalfox-limit-name", "gpt-5.3-codex-spark")
	hdr.Set("x-codex-bengalfox-primary-used-percent", "9")
	hdr.Set("x-codex-bengalfox-primary-window-minutes", "300")

	baseLimits := parseCodexRateLimitHeaders(hdr, "codex", "gpt-5.3-codex")
	if baseLimits == nil || baseLimits.FiveHour == nil || baseLimits.FiveHour.UsedPercent != 33 ||
		baseLimits.Secondary == nil || baseLimits.Secondary.UsedPercent != 66 {
		t.Fatalf("Basismodell gpt-5.3-codex muss generisches Limit (33%%/66%%) statt Spark-Limit wählen: %+v", baseLimits)
	}

	sparkLimits := parseCodexRateLimitHeaders(hdr, "codex", "gpt-5.3-codex-spark")
	if sparkLimits == nil || sparkLimits.FiveHour == nil || sparkLimits.FiveHour.UsedPercent != 9 {
		t.Fatalf("Spark-Variante muss Spark-Limit (9%%) wählen: %+v", sparkLimits)
	}

	sparkSnapLimits := parseCodexRateLimitHeaders(hdr, "codex", "gpt-5.3-codex-spark-2026-03-01")
	if sparkSnapLimits == nil || sparkSnapLimits.FiveHour == nil || sparkSnapLimits.FiveHour.UsedPercent != 9 {
		t.Fatalf("Datierter Spark-Snapshot muss Spark-Limit (9%%) wählen: %+v", sparkSnapLimits)
	}
}

type codexTestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f codexTestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCodexRateLimitEvidenceHeaderAndEvent(t *testing.T) {
	fixedNow := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fixedNow }
	cfg, hooks, _, _ := setupCodexTestPlugin(t, adapter)

	validJWT := makeTestJWT(t, fixedNow.Add(1*time.Hour).Unix(), "acct-ev-1")
	t.Setenv(EnvAccessToken, validJWT)
	t.Setenv(EnvRefreshToken, "rt-ev-1")

	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if mode.Load() == 0 {
			w.Header().Set("x-codex-primary-used-percent", "35")
			w.Header().Set("x-codex-primary-window-minutes", "300")
			w.Header().Set("x-codex-primary-reset-at", "1792400000")
			w.Header().Set("x-codex-secondary-used-percent", "80")
			w.Header().Set("x-codex-secondary-window-minutes", "10080")
			w.Header().Set("x-codex-secondary-reset-at", "1792800000")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hdr\"}\n\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.4\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary\":{\"used_percent\":15,\"window_minutes\":300,\"resets_at\":1792411111}}}\n\n"+
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ev\"}\n\n"+
			"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.4\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n")
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := llm.Provider{Name: "codex", URL: srv.URL, API: "codex", HasKey: true}
	ar := client.CheckAuthReady(context.Background(), prov)

	respHdr, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.4",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete(Header) Fehler: %v", err)
	}
	if respHdr.RateLimits == nil || respHdr.RateLimits.Evidence == nil {
		t.Fatalf("Header RateLimitEvidence fehlt: %+v", respHdr.RateLimits)
	}
	evHdr := respHdr.RateLimits.Evidence
	if !evHdr.ObservedAt.Equal(fixedNow) || evHdr.MaxAgeSeconds != 120 || evHdr.Source != "codex-headers" {
		t.Fatalf("Header Evidence unerwartet: %+v", evHdr)
	}
	if evHdr.Endpoint != srv.URL+"/responses" || evHdr.AuthContextHash != ar.AuthContextHash || evHdr.Model != "gpt-5.4" {
		t.Fatalf("Header Evidence Kontext unerwartet: %+v (want hash %q)", evHdr, ar.AuthContextHash)
	}
	if evHdr.RemainingPct == nil || *evHdr.RemainingPct != 20 || !evHdr.ResetAt.Equal(time.Unix(1792800000, 0).UTC()) {
		t.Fatalf("Header Evidence RemainingPct/ResetAt unerwartet: %+v", evHdr)
	}

	mode.Store(1)
	respEv, err := client.Complete(context.Background(), llm.Request{
		Provider: prov,
		Model:    "gpt-5.4",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete(Event) Fehler: %v", err)
	}
	if respEv.RateLimits == nil || respEv.RateLimits.Evidence == nil {
		t.Fatalf("Event RateLimitEvidence fehlt: %+v", respEv.RateLimits)
	}
	ev := respEv.RateLimits.Evidence
	if !ev.ObservedAt.Equal(fixedNow) || ev.MaxAgeSeconds != 120 || ev.Source != "codex-event" {
		t.Fatalf("Event Evidence unerwartet: %+v", ev)
	}
	if ev.RemainingPct == nil || *ev.RemainingPct != 85 || !ev.ResetAt.Equal(time.Unix(1792411111, 0).UTC()) {
		t.Fatalf("Event Evidence RemainingPct/ResetAt unerwartet: %+v", ev)
	}
}

func TestCodexCheckAuthReadyScenarios(t *testing.T) {
	fakeNow := time.Unix(1_750_000_000, 0)
	adapter := NewAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupCodexTestPlugin(t, adapter)

	failHTTP := &http.Client{
		Transport: codexTestRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf auslösen")
			return nil, nil
		}),
	}
	client := llm.NewClient(cfg, hooks, failHTTP)
	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("Codex-Preset fehlt")
	}

	// 1. Fehlende Credentials -> excluded.
	missingRes := client.CheckAuthReady(context.Background(), prov)
	if missingRes.Status != llm.AuthStatusExcluded || missingRes.Mode != llm.AuthModeOAuth || len(missingRes.AuthContextHash) != 64 {
		t.Fatalf("Fehlende Credentials unerwartet: %+v", missingRes)
	}

	// 2. Gültiges JWT (exp > now + RefreshSkew) -> available, Hash ohne Klartext-JWT.
	validJWT1 := makeTestJWT(t, fakeNow.Add(1*time.Hour).Unix(), "acct-1")
	validJWT2 := makeTestJWT(t, fakeNow.Add(1*time.Hour).Unix(), "acct-2")
	t.Setenv(EnvAccessToken, validJWT1)
	t.Setenv(EnvRefreshToken, "rt-codex-secret")

	validRes1 := client.CheckAuthReady(context.Background(), prov)
	if validRes1.Status != llm.AuthStatusAvailable || validRes1.Mode != llm.AuthModeOAuth || len(validRes1.AuthContextHash) != 64 {
		t.Fatalf("Gültiges JWT unerwartet: %+v", validRes1)
	}
	if strings.Contains(validRes1.AuthContextHash, validJWT1) || strings.Contains(validRes1.AuthContextHash, "rt-codex-secret") || strings.Contains(validRes1.Reason, validJWT1) {
		t.Fatal("AuthReadiness darf keine Klartext-Secrets enthalten")
	}

	// Unterschiedliche Account-ID erzeugt anderen AuthContextHash.
	t.Setenv(EnvAccessToken, validJWT2)
	validRes2 := client.CheckAuthReady(context.Background(), prov)
	if validRes1.AuthContextHash == validRes2.AuthContextHash {
		t.Fatal("Unterschiedliche Account-ID muss anderen AuthContextHash erzeugen")
	}

	// 3. Abgelaufenes Token mit Refresh-Token -> unknown.
	t.Setenv(EnvAccessToken, makeTestJWT(t, fakeNow.Add(-5*time.Minute).Unix(), "acct-1"))
	expiredWithRT := client.CheckAuthReady(context.Background(), prov)
	if expiredWithRT.Status != llm.AuthStatusUnknown || expiredWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token + Refresh-Token muss unknown liefern: %+v", expiredWithRT)
	}

	// 4. Baldig ablaufendes Token (<= RefreshSkew) mit Refresh-Token -> unknown.
	t.Setenv(EnvAccessToken, makeTestJWT(t, fakeNow.Add(30*time.Second).Unix(), "acct-1"))
	expiringWithRT := client.CheckAuthReady(context.Background(), prov)
	if expiringWithRT.Status != llm.AuthStatusUnknown || expiringWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Baldig ablaufendes Token + Refresh-Token muss unknown liefern: %+v", expiringWithRT)
	}

	// 5. Fehlendes Access-Token mit Refresh-Token -> unknown.
	t.Setenv(EnvAccessToken, "")
	missingAT := client.CheckAuthReady(context.Background(), prov)
	if missingAT.Status != llm.AuthStatusUnknown || missingAT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlendes Access-Token + Refresh-Token muss unknown liefern: %+v", missingAT)
	}

	// 6. Unbekannte Ablaufzeit (kein JWT-exp) -> unknown.
	t.Setenv(EnvAccessToken, "opaque-token-without-exp")
	unknownExp := client.CheckAuthReady(context.Background(), prov)
	if unknownExp.Status != llm.AuthStatusUnknown || unknownExp.Mode != llm.AuthModeOAuth {
		t.Fatalf("Unbekannte Ablaufzeit muss unknown liefern: %+v", unknownExp)
	}

	// 7. Abgelaufenes Token ohne Refresh-Token -> excluded.
	t.Setenv(EnvRefreshToken, "")
	t.Setenv(EnvAccessToken, makeTestJWT(t, fakeNow.Add(-5*time.Minute).Unix(), "acct-1"))
	expiredNoRT := client.CheckAuthReady(context.Background(), prov)
	if expiredNoRT.Status != llm.AuthStatusExcluded || expiredNoRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token ohne Refresh-Token muss excluded liefern: %+v", expiredNoRT)
	}

	// 8. Ungültige OAuth-URL -> excluded.
	t.Setenv(EnvAccessToken, validJWT1)
	for _, badURL := range []string{"", "ftp://invalid.example/codex"} {
		badProv := prov.Clone()
		badProv.URL = badURL
		badRes := client.CheckAuthReady(context.Background(), badProv)
		if badRes.Status != llm.AuthStatusExcluded || badRes.Mode != llm.AuthModeOAuth {
			t.Fatalf("Ungültige OAuth-URL %q muss excluded liefern: %+v", badURL, badRes)
		}
	}

	// 9. API-Key / expliziter Authorization-Header hat Vorrang vor OAuth.
	apiHdrProv := prov.Clone()
	apiHdrProv.Headers = map[string]string{"Authorization": "Bearer sk-codex-direct"}
	apiRes := client.CheckAuthReady(context.Background(), apiHdrProv)
	if apiRes.Status != llm.AuthStatusAvailable || apiRes.Mode != llm.AuthModeAPIKey {
		t.Fatalf("Expliziter Auth-Header muss Mode api-key liefern: %+v", apiRes)
	}

	explicitAPIKey := prov.Clone()
	explicitAPIKey.Extras = map[string]any{"auth": "api-key"}
	explicitAPIKey.Key = "$MISSING_CODEX_API_KEY"
	explicitAPIKey.HasKey = true
	apiMissingRes := client.CheckAuthReady(context.Background(), explicitAPIKey)
	if apiMissingRes.Status != llm.AuthStatusExcluded || apiMissingRes.Mode != llm.AuthModeAPIKey {
		t.Fatalf("Expliziter api-key Modus ohne Key muss excluded liefern: %+v", apiMissingRes)
	}

	// 10. *handled == true wird respektiert.
	hooks.Before("llm.auth_ready", -10, func(c *core.Call) error {
		if h, ok := c.Args[1].(*bool); ok && h != nil {
			*h = true
		}
		if out, ok := c.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = llm.AuthReadiness{Status: llm.AuthStatusExcluded, Mode: llm.AuthModeNone, Reason: "preempted"}
		}
		return nil
	})
	preempted := client.CheckAuthReady(context.Background(), prov)
	if preempted.Status != llm.AuthStatusExcluded || preempted.Reason != "preempted" {
		t.Fatalf("*handled == true wurde nicht respektiert: %+v", preempted)
	}
}

func TestCodexCachesRateLimitsOn429AndServesHook(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("S0LITE_HOME", filepath.Join(tmp, "s0lite"))
	now := time.Date(2026, 12, 25, 22, 0, 0, 0, time.UTC)
	resetAt := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-codex-primary-used-percent", "100")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", resetAt)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"resets_in_seconds":1800}}`))
	}))
	defer srv.Close()

	adapter := NewAdapter()
	adapter.Now = func() time.Time { return now }
	hooks := core.NewHookRegistry()
	plugins := core.NewPluginRegistry()
	cfg, err := core.NewConfigWithHooks(t.TempDir(), "", hooks)
	if err != nil {
		t.Fatalf("NewConfigWithHooks: %v", err)
	}
	k := core.NewKernel(cfg, hooks, core.NewCommandRegistry(), plugins, nil)
	plugins.RegisterBundled(adapter.Plugin())
	if err := k.Configure(nil); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	client := llm.NewClient(cfg, hooks, srv.Client())
	prov := llm.Provider{
		Name:    "codex",
		URL:     srv.URL,
		API:     "codex",
		Headers: map[string]string{"Authorization": "Bearer sk-codex-test"},
	}

	_, err = adapter.Complete(context.Background(), client, llm.Request{
		Provider: prov,
		Model:    "gpt-6.2-sol",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	})
	var httpErr *llm.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("erwartete HTTP 429 Fehler, bekam %v", err)
	}

	handled := false
	res, hookErr := hooks.InvokeContext(context.Background(), "llm.rate_limits", nil, prov, "gpt-6.2-sol", &handled)
	if hookErr != nil {
		t.Fatalf("llm.rate_limits Hook-Fehler: %v", hookErr)
	}
	if !handled {
		t.Fatal("erwartete handled=true nach gecachter 429-Antwort")
	}
	rl, ok := res.(*llm.RateLimits)
	if !ok || rl == nil || rl.Evidence == nil || rl.Evidence.RemainingPct == nil {
		t.Fatalf("erwartete gecachte RateLimits mit Evidence, bekam %#v", res)
	}
	if *rl.Evidence.RemainingPct != 0 {
		t.Fatalf("erwartete RemainingPct=0 bei 100%% Auslastung, bekam %v", *rl.Evidence.RemainingPct)
	}
}
