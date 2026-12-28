package extensions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/compact"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func setupExtensionTestEnv(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *core.UI, *bytes.Buffer) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	localDir := filepath.Join(base, "local")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfig(base, localDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SetHookRegistry(hooks)

	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	return cfg, hooks, cmds, ui, &stdout
}

func TestParamsMergeCleanAndSlashPaths(t *testing.T) {
	cfg, hooks, cmds, ui, stdout := setupExtensionTestEnv(t)

	if err := cfg.Save(map[string]any{
		"provider": "openrouter",
		"model":    "anthropic/claude-3.5-sonnet",
		"providers": map[string]any{
			"openrouter": map[string]any{
				"body": map[string]any{
					"temperature": 0.8,
					"keep":        "yes",
					"dropped":     "from-provider",
					"nested":      map[string]any{"a": nil},
				},
				"models": map[string]any{
					"anthropic/claude-3.5-sonnet": map[string]any{
						"body": map[string]any{
							"dropped":   nil,
							"empty_obj": map[string]any{},
							"deep":      map[string]any{"inner": nil},
						},
					},
				},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}

	modelExt := extensions.NewModelExtension(cfg, hooks, nil, ui)
	paramsExt := extensions.NewParamsExtension(cfg, hooks, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(paramsExt.Plugin(), hooks, cmds)

	cur, err := modelExt.Current(context.Background())
	if err != nil {
		t.Fatalf("Current Fehler: %v", err)
	}
	if cur.Body["temperature"] != 0.8 || cur.Body["keep"] != "yes" {
		t.Fatalf("Zusammengeführter Body unerwartet: %#v", cur.Body)
	}
	for _, removed := range []string{"dropped", "nested", "empty_obj", "deep"} {
		if _, exists := cur.Body[removed]; exists {
			t.Fatalf("Schlüssel %q (null/{}) hätte entfernt werden müssen: %#v", removed, cur.Body)
		}
	}

	// Relativer Pfad zum aktiven Modell und vollständiger Pfad ab providers/<name>/...
	code, err := cmds.Run(context.Background(), "/params temperature=0.3 extra/flag=true providers/openrouter/models/anthropic/claude-3.5-sonnet/body/top_p=0.9 providers/openrouter/body/seed=42")
	if err != nil || code != 0 {
		t.Fatalf("/params Fehler (%d, %v)", code, err)
	}

	cur, err = modelExt.Current(context.Background())
	if err != nil {
		t.Fatalf("Current nach /params Fehler: %v", err)
	}
	if cur.Body["temperature"] != 0.3 || cur.Body["top_p"] != 0.9 || cur.Body["seed"] != float64(42) {
		t.Fatalf("Body nach /params unerwartet: %#v", cur.Body)
	}
	extraMap, _ := cur.Body["extra"].(map[string]any)
	if extraMap["flag"] != true {
		t.Fatalf("Verschachtelter Pfad extra/flag unerwartet: %#v", cur.Body)
	}

	// /params ohne Argumente gibt JSON aus.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/params"); err != nil || code != 0 {
		t.Fatalf("/params ohne Args Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), `"temperature": 0.3`) {
		t.Fatalf("/params Ausgabe unerwartet: %q", stdout.String())
	}
}

func TestReasoningAliasesOptionsFieldAndDefaultNull(t *testing.T) {
	cfg, hooks, cmds, ui, stdout := setupExtensionTestEnv(t)

	if err := cfg.Save(map[string]any{
		"provider": "openai",
		"model":    "o3-mini",
	}, true); err != nil {
		t.Fatal(err)
	}

	modelExt := extensions.NewModelExtension(cfg, hooks, nil, ui)
	paramsExt := extensions.NewParamsExtension(cfg, hooks, ui)
	reasonExt := extensions.NewReasoningExtension(cfg, hooks, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(paramsExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(reasonExt.Plugin(), hooks, cmds)

	// Alle 8 Optionen inklusive Aliase /thinking und /effort testen
	for _, opt := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		cmdInput := "/reasoning " + opt
		if opt == "minimal" {
			cmdInput = "/thinking " + opt
		} else if opt == "xhigh" {
			cmdInput = "/effort " + opt
		}
		if code, err := cmds.Run(context.Background(), cmdInput); err != nil || code != 0 {
			t.Fatalf("%q Fehler (%d, %v)", cmdInput, code, err)
		}
		val, ok := cfg.Get("providers", "openai", "models", "o3-mini", "body", "reasoning_effort")
		if !ok || val != opt {
			t.Fatalf("reasoning_effort = (%v, %v), erwartet %q", val, ok, opt)
		}
	}

	// "default" setzt null in der Config und wird von params aus dem Request-Body bereinigt.
	if code, err := cmds.Run(context.Background(), "/reasoning default"); err != nil || code != 0 {
		t.Fatalf("/reasoning default Fehler (%d, %v)", code, err)
	}
	val, ok := cfg.Get("providers", "openai", "models", "o3-mini", "body", "reasoning_effort")
	if !ok || val != nil {
		t.Fatalf("default muss explizites nil in Config setzen, bekam (%v, %v)", val, ok)
	}
	cur, err := modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cur.Body["reasoning_effort"]; exists {
		t.Fatalf("params hätte reasoning_effort=null aus Body entfernen müssen: %#v", cur.Body)
	}

	// OpenRouter nutzt verschachteltes Feld "reasoning/effort".
	if err := cfg.Save(map[string]any{
		"provider": "openrouter",
		"model":    "openai/o3",
	}, true); err != nil {
		t.Fatal(err)
	}
	if code, err := cmds.Run(context.Background(), "/effort high"); err != nil || code != 0 {
		t.Fatalf("openrouter /effort high Fehler (%d, %v)", code, err)
	}
	cur, err = modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rm, _ := cur.Body["reasoning"].(map[string]any)
	if rm["effort"] != "high" {
		t.Fatalf("openrouter Body.reasoning.effort = %#v, erwartet \"high\"", cur.Body)
	}

	// default auf openrouter räumt reasoning/effort und leeres reasoning-Objekt auf.
	if code, err := cmds.Run(context.Background(), "/thinking default"); err != nil || code != 0 {
		t.Fatalf("openrouter /thinking default Fehler (%d, %v)", code, err)
	}
	cur, err = modelExt.Current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cur.Body["reasoning"]; exists {
		t.Fatalf("openrouter leeres reasoning-Objekt hätte entfernt werden müssen: %#v", cur.Body)
	}

	// Statusanzeige ohne Argumente und ungültige Stufe
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/reasoning"); err != nil || code != 0 {
		t.Fatalf("/reasoning ohne Args Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "default") {
		t.Fatalf("/reasoning Ausgabe unerwartet: %q", stdout.String())
	}
	if code, err := cmds.Run(context.Background(), "/reasoning invalid"); err == nil || code == 0 {
		t.Fatalf("Ungültige Reasoning-Stufe hätte fehlschlagen müssen")
	}
}

func TestCacheTrackingResetContextAndStatusline(t *testing.T) {
	cfg, hooks, cmds, ui, _ := setupExtensionTestEnv(t)

	cacheExt := compact.NewCacheExtension(cfg, hooks)
	testutil.InitPlugin(cacheExt.Plugin(), hooks, nil)
	modelExt := extensions.NewModelExtension(cfg, hooks, nil, ui)
	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)

	// 1. Request wird noch nicht getrackt ("ab dem 2. Request").
	if _, err := hooks.Invoke("llm.complete", nil, llm.Response{
		Usage: llm.Usage{PromptTokens: 1000, CachedTokens: 500},
	}); err != nil {
		t.Fatal(err)
	}
	st := cacheExt.Stats()
	if st.Known != 0 || st.Cached != 0 || st.Last != 0 {
		t.Fatalf("Nach 1. Request darf Cache noch nicht getrackt sein: %#v", st)
	}

	// 2. Request startet Tracking (970 / 1000 = 97%).
	if _, err := hooks.Invoke("llm.complete", nil, llm.Response{
		Usage: llm.Usage{PromptTokens: 1000, CachedTokens: 970},
	}); err != nil {
		t.Fatal(err)
	}
	st = cacheExt.Stats()
	if st.Known != 1000 || st.Cached != 970 || st.Last != 970 || st.Percent != 97 {
		t.Fatalf("Nach 2. Request unerwartete CacheStats: %#v", st)
	}

	// Standardmäßig ist Statusline für Cache "off".
	if got := cacheExt.StatusItem(); got != "" {
		t.Fatalf("Default StatusItem muss leer sein (off), bekam %q", got)
	}
	statusMap := map[string]string{}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatal(err)
	}
	if _, exists := statusMap["cache"]; exists {
		t.Fatalf("Default statusline darf cache nicht setzen: %#v", statusMap)
	}

	// Aktivierung über Config liefert "↺ 97%".
	if err := cfg.Save(map[string]any{"statusline": map[string]any{"cache": true}}, false); err != nil {
		t.Fatal(err)
	}
	if got := cacheExt.StatusItem(); got != "↺ 97%" {
		t.Fatalf("Aktiviertes StatusItem = %q, erwartet \"↺ 97%%\"", got)
	}
	if _, err := hooks.Invoke("statusline", nil, statusMap); err != nil {
		t.Fatal(err)
	}
	if statusMap["cache"] != "↺ 97%" {
		t.Fatalf("statusMap[\"cache\"] = %q, erwartet \"↺ 97%%\"", statusMap["cache"])
	}

	// Daten für /context über context.info-Hook prüfen.
	ctxRes, err := hooks.Invoke("context.info", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctxStats, ok := ctxRes.(compact.CacheStats)
	if !ok || ctxStats.Percent != 97 {
		t.Fatalf("context.info lieferte unerwartete Daten: %#v", ctxRes)
	}

	// Modellwechsel darf Cache NICHT zurücksetzen.
	if code, err := cmds.Run(context.Background(), "/model gpt-4o"); err != nil || code != 0 {
		t.Fatalf("/model Fehler (%d, %v)", code, err)
	}
	if st := cacheExt.Stats(); st.Known != 1000 || st.Cached != 970 {
		t.Fatalf("Modellwechsel darf Cache nicht zurücksetzen: %#v", st)
	}

	// Compaction setzt zurück.
	if _, err := hooks.Invoke("compaction.finish", nil); err != nil {
		t.Fatal(err)
	}
	if st := cacheExt.Stats(); st.Requests != 0 || st.Known != 0 || st.Cached != 0 || st.Last != 0 {
		t.Fatalf("Compaction muss Cache zurücksetzen: %#v", st)
	}

	// Neuer Request-Zyklus + Reset über chat.new.
	_, _ = hooks.Invoke("llm.complete", nil, llm.Response{Usage: llm.Usage{PromptTokens: 200, CachedTokens: 0}})
	_, _ = hooks.Invoke("llm.complete", nil, llm.Response{Usage: llm.Usage{PromptTokens: 400, CachedTokens: 300}})
	if st := cacheExt.Stats(); st.Known != 400 || st.Cached != 300 {
		t.Fatalf("Neuer Zyklus unerwartet: %#v", st)
	}
	if _, err := hooks.Invoke("chat.new", nil); err != nil {
		t.Fatal(err)
	}
	if st := cacheExt.Stats(); st.Known != 0 || st.Cached != 0 || st.Requests != 0 {
		t.Fatalf("chat.new muss Cache zurücksetzen: %#v", st)
	}
}

func TestModelExtensionCommandsAndHooksAndCompleteIntegration(t *testing.T) {
	var sentBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/models" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"data":[{"id":"z-model"},{"id":"a-model"}]}`)
		case r.URL.Path == "/chat/completions" && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &sentBody)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"total_tokens\":110,\"prompt_tokens_details\":{\"cached_tokens\":80}}}\n\ndata: [DONE]\n\n")
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg, hooks, cmds, ui, stdout := setupExtensionTestEnv(t)
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"localtest": map[string]any{
				"url": srv.URL,
				"key": "",
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}

	client := llm.NewClient(cfg, hooks, srv.Client())
	modelExt := extensions.NewModelExtension(cfg, hooks, client, ui)
	paramsExt := extensions.NewParamsExtension(cfg, hooks, ui)
	reasonExt := extensions.NewReasoningExtension(cfg, hooks, ui)
	cacheExt := compact.NewCacheExtension(cfg, hooks)

	testutil.InitPlugin(modelExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(paramsExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(reasonExt.Plugin(), hooks, cmds)
	testutil.InitPlugin(cacheExt.Plugin(), hooks, nil)

	// /provider ohne Argumente im CLI-Modus listet Provider auf.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider ohne Args Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "localtest") || !strings.Contains(stdout.String(), "openai") {
		t.Fatalf("/provider Liste unerwartet: %q", stdout.String())
	}

	// /provider <name> wechselt Provider.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/provider localtest"); err != nil || code != 0 {
		t.Fatalf("/provider localtest Fehler (%d, %v)", code, err)
	}

	// /model ohne Argumente fragt GET /models ab und listet sortiert.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/model"); err != nil || code != 0 {
		t.Fatalf("/model ohne Args Fehler (%d, %v)", code, err)
	}
	outLines := stdout.String()
	idxA := strings.Index(outLines, "a-model")
	idxZ := strings.Index(outLines, "z-model")
	if idxA < 0 || idxZ < 0 || idxA > idxZ {
		t.Fatalf("/model Sortierung unerwartet: %q", outLines)
	}

	// /model <id> wechselt Modell.
	if code, err := cmds.Run(context.Background(), "/model a-model"); err != nil || code != 0 {
		t.Fatalf("/model a-model Fehler (%d, %v)", code, err)
	}

	// Parameter + Reasoning setzen und vollständigen Client.Complete-Durchlauf prüfen.
	if code, err := cmds.Run(context.Background(), "/params temperature=0.4"); err != nil || code != 0 {
		t.Fatalf("/params Fehler (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/reasoning medium"); err != nil || code != 0 {
		t.Fatalf("/reasoning Fehler (%d, %v)", code, err)
	}

	for i := range 2 {
		if _, err := client.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: "user", Content: "ping"}},
		}); err != nil {
			t.Fatalf("Complete #%d Fehler: %v", i+1, err)
		}
	}
	if sentBody["model"] != "a-model" || sentBody["temperature"] != 0.4 || sentBody["reasoning_effort"] != "medium" {
		t.Fatalf("Gesendeter Request-Body unerwartet: %#v", sentBody)
	}
	if st := cacheExt.Stats(); st.Requests != 2 || st.Known != 100 || st.Cached != 80 || st.Percent != 80 {
		t.Fatalf("compact.CacheStats nach 2 Requests unerwartet: %#v", st)
	}

	// Erweiterbare ChooseProvider/ChooseModel-Hooks für #7 prüfen.
	hooks.Before("model.choose_provider", 0, func(c *core.Call) error {
		c.SetResult("openai")
		return nil
	})
	hooks.Before("model.choose_model", 0, func(c *core.Call) error {
		c.SetResult("gpt-4o-mini")
		return nil
	})

	if code, err := cmds.Run(context.Background(), "/provider"); err != nil || code != 0 {
		t.Fatalf("/provider mit Hook Fehler (%d, %v)", code, err)
	}
	if code, err := cmds.Run(context.Background(), "/model"); err != nil || code != 0 {
		t.Fatalf("/model mit Hook Fehler (%d, %v)", code, err)
	}
	prov, mod := modelExt.ActiveSelection()
	if prov != "openai" || mod != "gpt-4o-mini" {
		t.Fatalf("Hook-Auswahl unerwartet: provider=%q model=%q", prov, mod)
	}
}

func TestCacheExtensionIgnoresErrorInLLMComplete(t *testing.T) {
	cfg, hooks, _, _, _ := setupExtensionTestEnv(t)
	cacheExt := compact.NewCacheExtension(cfg, hooks)
	testutil.InitPlugin(cacheExt.Plugin(), hooks, nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"rejected"}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	client := llm.NewClient(cfg, hooks, nil)
	if _, err := client.Complete(context.Background(), llm.Request{
		Provider: llm.Provider{Name: "p", URL: srv.URL, HasKey: true, API: "chat"},
		Model:    "m",
		Messages: []llm.Message{{Role: "user", Content: "hi"}},
	}); err == nil {
		t.Fatal("Complete hätte HTTP-400-Fehler liefern müssen")
	}

	if st := cacheExt.Stats(); st.Requests != 0 || st.Known != 0 || st.Cached != 0 {
		t.Fatalf("compact.CacheExtension darf bei Fehler-Complete nichts zählen: %+v", st)
	}
}
