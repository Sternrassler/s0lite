package main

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
	"sync/atomic"

	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"

	"github.com/Sternrassler/s0lite/internal/llm"
)

func TestExecutePluginsLifecycleIntegration(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	globalPlug := filepath.Join(core.Personal("/"), "plugins", "acme", "integ")
	if err := os.MkdirAll(filepath.Join(globalPlug, "skills", "integ_skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPlug, "plugin.json"), []byte(`{"name":"acme/integ","title":"Integration","version":"0.2.0","description":"Demo plugin"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPlug, "skills", "integ_skill", "SKILL.md"), []byte("---\nname: integ-skill\ndescription: skill from integ plugin\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPlug, "config.json"), []byte(`{"providers":{"integprov":{"title":"Integ Provider","url":"https://integ.example/v1"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Session-Start lädt Disk-Plugin inkl. Skill & Provider-Preset, /plugins list und /plugin off/on funktionieren.
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins list\n/provider\n/info\n/plugin off acme/integ\n/plugin on acme/integ\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"plugins (on)",
		"github (on)",
		"acme/integ  on  0.2.0  Integration · Demo plugin",
		"integprov",
		"integ-skill",
		"acme/integ: off",
		"acme/integ: on",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("Integration-Ausgabe fehlt %q:\n%s", want, out)
		}
	}

	// 2. Bundled-Plugin kann per CLI nicht gelöscht werden (Exit 1).
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"plugins", "remove", "github"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 1 {
		t.Fatalf("plugins remove github Exit-Code = %d, erwartet 1", code)
	}

	// 3. Globales Disk-Plugin lässt sich sauber entfernen.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"plugins", "remove", "acme/integ"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("plugins remove acme/integ Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(globalPlug); !os.IsNotExist(err) {
		t.Fatalf("Globales Plugin %s wurde nicht entfernt", globalPlug)
	}
}

func TestExecuteProviderPluginsToggleOnOffAndHooks(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-toggle")
	t.Setenv("GEMINI_API_KEY", "AIza-toggle")

	// 1. Alle 3 Provider-Plugins sind als Bundled registriert und liefern ihre Presets via core.config.load.
	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("--provider Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	provOut := stdout.String()
	for _, want := range []string{"anthropic (Anthropic API)", "gemini (Google Gemini)", "codex (OpenAI Codex)"} {
		if !strings.Contains(provOut, want) {
			t.Fatalf("--provider fehlt Preset %q:\n%s", want, provOut)
		}
	}
	for _, wantBundled := range []string{"s0lite/anthropic", "s0lite/gemini", "s0lite/codex"} {
		found := false
		for _, pl := range plugins.Loaded() {
			if pl.Name == wantBundled && pl.Bundled {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("Bundled-Plugin %q nicht geladen", wantBundled)
		}
	}

	// 2. /plugins off deaktiviert Presets und alle Hooks (llm.api, llm.models, llm.auth, llm.fetch).
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins off s0lite/anthropic\n/plugins off s0lite/gemini\n/plugins off s0lite/codex\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins off Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	offHooks := core.NewHookRegistry()
	offCmds := core.NewCommandRegistry()
	offPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		offHooks,
		offCmds,
		offPlugins,
	)
	if code != 0 {
		t.Fatalf("--provider nach off Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	provOffOut := stdout.String()
	for _, unwanted := range []string{"anthropic (Anthropic API)", "gemini (Google Gemini)", "codex (OpenAI Codex)"} {
		if strings.Contains(provOffOut, unwanted) {
			t.Fatalf("Deaktiviertes Preset %q darf nicht mehr in --provider erscheinen:\n%s", unwanted, provOffOut)
		}
	}

	// Auch API-Dispatch, Models und Auth sind deaktiviert.
	var sawXAPIKey, sawGoogKey, sawModelsLimitQuery atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "" {
			sawXAPIKey.Store(true)
		}
		if r.Header.Get("x-goog-api-key") != "" {
			sawGoogKey.Store(true)
		}
		if r.URL.RawQuery == "limit=1000" {
			sawModelsLimitQuery.Store(true)
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"fallback"}]}`)
	}))
	defer srv.Close()

	offClient := llm.NewClient(nil, offHooks, srv.Client())
	for _, apiName := range []string{"anthropic", "gemini", "codex"} {
		if _, err := offClient.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "p-" + apiName, URL: srv.URL, Key: "", HasKey: true, API: apiName},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: "hi"}},
		}); err == nil || !strings.Contains(err.Error(), "unbekannte Provider-API") {
			t.Fatalf("Deaktivierte API %q hätte fehlschlagen müssen, bekam %v", apiName, err)
		}
	}
	_, _ = offClient.Models(context.Background(), llm.Provider{Name: "ant", URL: srv.URL, Key: "$ANTHROPIC_API_KEY", API: "anthropic"})
	_, _ = offClient.Models(context.Background(), llm.Provider{Name: "gem", URL: srv.URL, Key: "$GEMINI_API_KEY", API: "gemini"})
	if sawXAPIKey.Load() || sawGoogKey.Load() || sawModelsLimitQuery.Load() {
		t.Fatalf("Deaktivierte Auth-/Models-Hooks dürfen nicht greifen: x-api-key=%v goog=%v query=%v", sawXAPIKey.Load(), sawGoogKey.Load(), sawModelsLimitQuery.Load())
	}

	// 3. /plugins on aktiviert Presets, API-Dispatch und Hooks wieder.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/plugins on s0lite/anthropic\n/plugins on s0lite/gemini\n/plugins on s0lite/codex\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins on Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	onHooks := core.NewHookRegistry()
	onCmds := core.NewCommandRegistry()
	onPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--provider"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		onHooks,
		onCmds,
		onPlugins,
	)
	if code != 0 {
		t.Fatalf("--provider nach on Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	provOnOut := stdout.String()
	for _, want := range []string{"anthropic (Anthropic API)", "gemini (Google Gemini)", "codex (OpenAI Codex)"} {
		if !strings.Contains(provOnOut, want) {
			t.Fatalf("--provider nach /plugins on fehlt %q:\n%s", want, provOnOut)
		}
	}

	onClient := llm.NewClient(nil, onHooks, srv.Client())
	if _, err := onClient.Models(context.Background(), llm.Provider{Name: "ant", URL: srv.URL, Key: "$ANTHROPIC_API_KEY", API: "anthropic"}); err != nil {
		t.Fatalf("Anthropic Models nach /plugins on Fehler: %v", err)
	}
	if !sawXAPIKey.Load() || !sawModelsLimitQuery.Load() {
		t.Fatalf("Reaktivierte Anthropic-Hooks nicht ausgelöst: x-api-key=%v query=%v", sawXAPIKey.Load(), sawModelsLimitQuery.Load())
	}
}

func TestExecuteSteerAndSessionPluginsForwardingAndIsolatedMessage(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_SESSION", "")
	t.Setenv("S0LITE", "")
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	// 1. Plugins 'steer' und 'session' sind gebündelt registriert; --help dokumentiert --session=<id> und Befehle.
	helpHooks := core.NewHookRegistry()
	helpCmds := core.NewCommandRegistry()
	helpPlugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		helpHooks,
		helpCmds,
		helpPlugins,
	)
	if code != 0 {
		t.Fatalf("--help Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	loaded := make(map[string]bool)
	for _, p := range helpPlugins.Loaded() {
		loaded[p.Name] = true
	}
	for _, wantPlugin := range []string{"steer", "session"} {
		if !loaded[wantPlugin] {
			t.Fatalf("Gebündeltes Plugin %q nicht geladen", wantPlugin)
		}
	}
	helpOut := stdout.String()
	for _, want := range []string{"--session=<id>", "message", "pause", "sessions", "stop"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("--help fehlt %q:\n%s", want, helpOut)
		}
	}

	// Nachgestelltes --session=<id> bleibt fehlerhaft.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--version", "--session=abc123"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code == 0 || !strings.Contains(stderr.String(), "--session=abc123") {
		t.Fatalf("nachgestelltes --session=abc123: code=%d stderr=%q", code, stderr.String())
	}

	// 2. Laufende Session im Hintergrund starten und Weiterleitung per --session=<id>,
	// S0LITE_SESSION sowie Deaktivierung via --session= testen.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()

	sessHooks := core.NewHookRegistry()
	sessCmds := core.NewCommandRegistry()
	sessPlugins := core.NewPluginRegistry()

	readyCh := make(chan string, 1)
	sessHooks.After("kernel.start", 10, func(_ *core.Call) error {
		readyCh <- os.Getenv("S0LITE_SESSION")
		return nil
	})
	sessCmds.Register(core.Command{
		Name:        "ping-session",
		Description: "Test-Antwort aus laufender Session",
		Run: func(_ context.Context, args string) (int, error) {
			return 0, nil
		},
	})

	sessDone := make(chan int, 1)
	var sessOut, sessErr bytes.Buffer
	go func() {
		sessDone <- executeWithRegistries(
			context.Background(),
			nil,
			pr,
			&sessOut,
			&sessErr,
			nil,
			sessHooks,
			sessCmds,
			sessPlugins,
		)
	}()

	var activeSessionID string
	select {
	case activeSessionID = <-readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Hintergrund-Session startete nicht rechtzeitig")
	}
	if activeSessionID == "" {
		t.Fatal("S0LITE_SESSION wurde beim Session-Start nicht gesetzt")
	}

	// Explizites --session=<id> leitet /sessions an laufende Session weiter.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=" + activeSessionID, "sessions"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 || !strings.Contains(stdout.String(), activeSessionID) {
		t.Fatalf("--session=<id> sessions: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Weiterleitung über S0LITE_SESSION-Environment (ohne explizites --session=).
	t.Setenv("S0LITE_SESSION", activeSessionID)
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 || !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("S0LITE_SESSION Weiterleitung version: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// --session= deaktiviert Weiterleitung trotz gesetztem S0LITE_SESSION (auch bei ungültiger S0LITE_SESSION).
	t.Setenv("S0LITE_SESSION", "nicht-existierend")
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=", "--version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 || !strings.Contains(stdout.String(), core.Version) {
		t.Fatalf("--session= --version hätte lokal laufen müssen: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Laufende Session sauber beenden via --session=<id> exit.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=" + activeSessionID, "exit"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--session=<id> exit: code=%d err=%q", code, stderr.String())
	}
	select {
	case sCode := <-sessDone:
		if sCode != 0 {
			t.Fatalf("Beendete Session Exit-Code = %d, stderr=%q", sCode, sessErr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Hintergrund-Session beendete nach remote /exit nicht rechtzeitig")
	}

	// 3. Standalone 's0lite --isolated message <text>' umgeht S0LITE_SESSION und wartet strikt auf Turn-Abschluss.
	var turnFinished atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		time.Sleep(40 * time.Millisecond)
		turnFinished.Store(true)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Standalone-Antwort\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	globalRoot := filepath.Join(home, "config", ".s0lite")
	if err := os.MkdirAll(globalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"provider": "mock",
		"model":    "mock-model",
		"providers": map[string]any{
			"mock": map[string]any{
				"url": srv.URL,
				"key": "",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalRoot, "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Auch bei gesetztem ungültigem S0LITE_SESSION darf --isolated nicht weiterleiten.
	t.Setenv("S0LITE_SESSION", "nicht-existierend")
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "message", "Hallo standalone"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated message Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if !turnFinished.Load() {
		t.Fatal("--isolated message kehrte vor Abschluss des Turns zurück")
	}
	if !strings.Contains(stdout.String(), "Standalone-Antwort") {
		t.Fatalf("--isolated message Ausgabe fehlt Antwort: %q", stdout.String())
	}
}

func TestExecuteACPAndPipeCheckAndIsolatedResumeNoOrphanDir(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("S0LITE_SESSION", "nicht-existierend")
	t.Setenv("NO_COLOR", "1")
	t.Cleanup(func() {
		_ = os.RemoveAll(core.SessionSocketDir())
	})

	// 0. s0lite/acp und s0lite/pipe sind als Bundled-Plugins geladen und in --help sichtbar.
	helpPlugins := core.NewPluginRegistry()
	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		[]string{"--session=", "--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		helpPlugins,
	)
	if code != 0 {
		t.Fatalf("--session= --help Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	loadedPlugins := make(map[string]bool)
	for _, p := range helpPlugins.Loaded() {
		loadedPlugins[p.Name] = true
	}
	for _, wantPlugin := range []string{"s0lite/acp", "s0lite/pipe"} {
		if !loadedPlugins[wantPlugin] {
			t.Fatalf("Bundled-Plugin %q nicht geladen", wantPlugin)
		}
	}
	helpOut := stdout.String()
	for _, wantCmd := range []string{"acp", "pipe"} {
		if !strings.Contains(helpOut, wantCmd) {
			t.Fatalf("--help fehlt Befehl %q:\n%s", wantCmd, helpOut)
		}
	}

	// 1. --session= pipe --check gibt "s0lite pipe 1" aus und legt keinen Chat-Ordner an.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--session=", "pipe", "--check"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--session= pipe --check Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "s0lite pipe 1" {
		t.Fatalf("--session= pipe --check Ausgabe = %q, erwartet %q", stdout.String(), "s0lite pipe 1")
	}
	if entries, err := os.ReadDir(filepath.Join(home, "chats")); err == nil && len(entries) > 0 {
		t.Fatalf("pipe --check darf keinen Chat-Ordner anlegen: %v", entries)
	}

	// 2. --isolated resume <unbekannt> legt keinen verwaisten Chat-Ordner an.
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "resume", "missing123", "version"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code == 0 {
		t.Fatal("--isolated resume missing123 hätte fehlschlagen müssen")
	}
	if entries, err := os.ReadDir(filepath.Join(home, "chats")); err == nil && len(entries) > 0 {
		t.Fatalf("fehlgeschlagenes --isolated resume darf keinen verwaisten Chat-Ordner anlegen: %v", entries)
	}

	// 3. Vorhandenen isolierten Chat erzeugen und mit --isolated resume <id> pipe wiederaufnehmen:
	// Es darf exakt 1 Chat-Ordner existieren (kein verwaister temporärer Chat-Ordner).
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "pipe"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated pipe Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	entries, err := os.ReadDir(filepath.Join(home, "chats"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("erwartete exakt 1 Chat-Ordner nach --isolated pipe, bekam %v (err=%v)", entries, err)
	}
	chatID := entries[0].Name()

	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--isolated", "resume", chatID, "pipe"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("--isolated resume %s pipe Exit-Code = %d, stderr=%q", chatID, code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"`+chatID+`"`) {
		t.Fatalf("--isolated resume pipe Ausgabe enthält nicht Chat-ID %q: %q", chatID, stdout.String())
	}
	entriesAfter, err := os.ReadDir(filepath.Join(home, "chats"))
	if err != nil || len(entriesAfter) != 1 || entriesAfter[0].Name() != chatID {
		t.Fatalf("--isolated resume legte verwaisten Chat-Ordner an: %v (err=%v)", entriesAfter, err)
	}
}

func TestExecuteUtilityPluginsToggleOnOff(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", home)
	t.Setenv("NO_COLOR", "1")

	utilityPlugins := []string{
		"s0lite/goal",
		"s0lite/transcript",
		"s0lite/image",
		"s0lite/heal",
		"s0lite/tips",
		"s0lite/update",
		"s0lite/voice",
	}

	var offScript strings.Builder
	for _, name := range utilityPlugins {
		offScript.WriteString("/plugins off ")
		offScript.WriteString(name)
		offScript.WriteByte('\n')
	}
	offScript.WriteString("/exit\n")

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader(offScript.String()),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins off Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	offCmds := core.NewCommandRegistry()
	offPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		offCmds,
		offPlugins,
	)
	if code != 0 {
		t.Fatalf("--help nach /plugins off Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	loadedOff := make(map[string]bool)
	for _, p := range offPlugins.Loaded() {
		loadedOff[p.Name] = true
	}
	for _, name := range utilityPlugins {
		if loadedOff[name] {
			t.Fatalf("deaktiviertes Plugin %q wurde trotzdem geladen", name)
		}
	}
	for _, cmd := range []string{"goal", "transcript", "image", "tips", "update"} {
		if _, ok := offCmds.Find(cmd); ok {
			t.Fatalf("Befehl /%s dürfte bei deaktiviertem Plugin nicht registriert sein", cmd)
		}
	}

	var onScript strings.Builder
	for _, name := range utilityPlugins {
		onScript.WriteString("/plugins on ")
		onScript.WriteString(name)
		onScript.WriteByte('\n')
	}
	onScript.WriteString("/exit\n")

	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader(onScript.String()),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		core.NewCommandRegistry(),
		core.NewPluginRegistry(),
	)
	if code != 0 {
		t.Fatalf("/plugins on Session Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	onCmds := core.NewCommandRegistry()
	onPlugins := core.NewPluginRegistry()
	stdout.Reset()
	stderr.Reset()
	code = executeWithRegistries(
		context.Background(),
		[]string{"--help"},
		strings.NewReader(""),
		&stdout,
		&stderr,
		nil,
		core.NewHookRegistry(),
		onCmds,
		onPlugins,
	)
	if code != 0 {
		t.Fatalf("--help nach /plugins on Exit-Code = %d, stderr=%q", code, stderr.String())
	}
	loadedOn := make(map[string]bool)
	for _, p := range onPlugins.Loaded() {
		loadedOn[p.Name] = true
	}
	for _, name := range utilityPlugins {
		if !loadedOn[name] {
			t.Fatalf("wieder aktiviertes Plugin %q wurde nicht geladen", name)
		}
	}
	for _, cmd := range []string{"goal", "transcript", "image", "tips", "update"} {
		if _, ok := onCmds.Find(cmd); !ok {
			t.Fatalf("Befehl /%s fehlt nach /plugins on", cmd)
		}
	}
}

func TestExecuteBranchAndUsagePluginsStatuslineIntegration(t *testing.T) {
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWd)
	})

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	repoDir := filepath.Join(base, "user", "demo-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	plugins := core.NewPluginRegistry()

	var stdout, stderr bytes.Buffer
	code := executeWithRegistries(
		context.Background(),
		nil,
		strings.NewReader("/statusline\n/exit\n"),
		&stdout,
		&stderr,
		nil,
		hooks,
		cmds,
		plugins,
	)
	if code != 0 {
		t.Fatalf("Exit-Code = %d, stderr=%q", code, stderr.String())
	}

	loaded := make(map[string]bool)
	for _, p := range plugins.Loaded() {
		loaded[p.Name] = true
	}
	if !loaded["branch"] || !loaded["usage"] {
		t.Fatalf("Erwartete Plugins branch und usage nicht geladen: %v", plugins.Loaded())
	}

	out := stdout.String()
	wantLine := "Statusline aktiv: cwd branch model context input output token_cache cost limits wait terminals review title goal"
	if !strings.Contains(out, wantLine) {
		t.Fatalf("Statusline-Ausgabe fehlt erwartete Reihenfolge %q:\n%s", wantLine, out)
	}

	var above []string
	if _, err := hooks.Invoke("ui.bottom_lines", nil, nil, &above); err != nil {
		t.Fatalf("input.above Fehler: %v", err)
	}
	rendered := strings.Join(above, " ")
	for _, want := range []string{"~/demo-repo", "⌥ main", "↓ 0", "↑ 0", "⟲ 0", "¤ 0,00 $", "rev:assist"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("gerenderte Statuszeile fehlt %q:\n%s", want, rendered)
		}
	}
}
