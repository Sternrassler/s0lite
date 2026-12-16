package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigHierarchyDeepMergeAndProviders(t *testing.T) {
	base := t.TempDir()
	s0Home := filepath.Join(base, "s0home")
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", s0Home)

	parent := filepath.Join(base, "org")
	cwd := filepath.Join(parent, "repo")
	localDir := filepath.Join(base, "chat-local")
	for _, d := range []string{cwd, localDir, Personal("/"), Personal(parent), filepath.Join(cwd, ".s0lite")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetTrust(cwd, true); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(Personal("/"), "config.json"), []byte(`{"model":{"name":"global","temp":0.5},"providers":{"openai":{"key":"global-key"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Personal(parent), "config.json"), []byte(`{"model":{"name":"parent"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".s0lite", "config.json"), []byte(`{"model":{"name":"project"},"extra":"proj"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "config.json"), []byte(`{"model":{"name":"local"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := NewConfig(cwd, localDir)
	if err != nil {
		t.Fatalf("NewConfig fehlgeschlagen: %v", err)
	}

	if got, ok := cfg.Get("model", "name"); !ok || got != "local" {
		t.Fatalf("model.name = (%v, %v), erwartet \"local\"", got, ok)
	}
	if got, ok := cfg.Get("model", "temp"); !ok || got != 0.5 {
		t.Fatalf("model.temp (Deep-Merge) = (%v, %v), erwartet 0.5", got, ok)
	}
	if got, ok := cfg.Get("extra"); !ok || got != "proj" {
		t.Fatalf("extra = (%v, %v), erwartet \"proj\"", got, ok)
	}

	// Alle 27 eingebetteten Provider-Presets prüfen
	expectedProviders := []string{
		"a0", "openrouter", "venice", "openai", "groq", "deepseek",
		"mistral", "xai", "together", "fireworks", "cerebras", "nvidia",
		"huggingface", "moonshot", "alibaba", "zai", "minimax", "deepinfra",
		"sambanova", "vercel", "opencode", "opencode-go", "ollama", "lmstudio",
		"llamacpp", "vllm", "custom",
	}
	providers := cfg.Providers()
	if len(providers) != 27 {
		t.Fatalf("Anzahl Provider = %d, erwartet 27", len(providers))
	}
	for _, name := range expectedProviders {
		if _, ok := cfg.Provider(name); !ok {
			t.Fatalf("Provider %q fehlt", name)
		}
	}

	or, _ := cfg.Provider("openrouter")
	if or["url"] != "https://openrouter.ai/api/v1" {
		t.Fatalf("openrouter url = %v", or["url"])
	}
	reasoning, _ := or["reasoning"].(map[string]any)
	if reasoning["field"] != "reasoning/effort" {
		t.Fatalf("openrouter reasoning.field = %v", reasoning["field"])
	}
	headers, _ := or["headers"].(map[string]any)
	for _, hk := range []string{"HTTP-Referer", "X-Title", "X-OpenRouter-Categories"} {
		if _, exists := headers[hk]; !exists {
			t.Fatalf("openrouter header %q fehlt", hk)
		}
	}

	a0, _ := cfg.Provider("a0")
	body, _ := a0["body"].(map[string]any)
	veniceParams, _ := body["venice_parameters"].(map[string]any)
	if veniceParams["include_venice_system_prompt"] != false {
		t.Fatalf("a0 body.venice_parameters = %v", veniceParams)
	}

	custom, _ := cfg.Provider("custom")
	if custom["placement"] != "last" || custom["url"] != "" {
		t.Fatalf("custom preset unerwartet: %v", custom)
	}
}

func TestClosestSaveAndForget(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	proj := filepath.Join(base, "proj")
	sub := filepath.Join(proj, "sub")
	if err := os.MkdirAll(filepath.Join(proj, ".s0lite"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SetTrust(proj, true); err != nil {
		t.Fatal(err)
	}

	cfg, err := NewConfig(sub, "")
	if err != nil {
		t.Fatal(err)
	}

	// Darf niemals in projektlokales proj/.s0lite schreiben, sondern Personal(proj)
	wantClosest := Personal(proj)
	if got := cfg.Closest(); got != wantClosest {
		t.Fatalf("Closest() = %q, erwartet %q", got, wantClosest)
	}

	// Nicht-persistentes Save verändert nur Speicher
	if err := cfg.Save(map[string]any{"ephemeral": "mem"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wantClosest, "config.json")); !os.IsNotExist(err) {
		t.Fatalf("persist=false darf keine Datei schreiben")
	}

	// Persistentes Save legt Datei mit 0600 an
	if err := cfg.Save(map[string]any{"nested": map[string]any{"a": "1", "b": "2"}}, true); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(wantClosest, "config.json")
	info, err := os.Stat(targetFile)
	if err != nil {
		t.Fatalf("config.json nicht angelegt: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("Dateirechte = %o, erwartet 0600", info.Mode().Perm())
	}

	// Bestehende Dateirechte bleiben erhalten
	if err := os.Chmod(targetFile, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{"nested": map[string]any{"c": "3"}}, true); err != nil {
		t.Fatal(err)
	}
	info2, err := os.Stat(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	if info2.Mode().Perm() != 0o640 {
		t.Fatalf("bestehende Dateirechte nicht erhalten: %o", info2.Mode().Perm())
	}

	// Forget entfernt im Speicher und in config.json
	if err := cfg.Forget("nested.b"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Get("nested", "b"); ok {
		t.Fatal("nested.b hätte aus Speicher entfernt sein müssen")
	}
	if got, ok := cfg.Get("nested", "a"); !ok || got != "1" {
		t.Fatalf("nested.a = (%v, %v), erwartet \"1\"", got, ok)
	}
	reloaded, err := NewConfig(sub, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.Get("nested", "b"); ok {
		t.Fatal("nested.b hätte persistent entfernt sein müssen")
	}
	if got, ok := reloaded.Get("nested", "c"); !ok || got != "3" {
		t.Fatalf("nested.c nach Reload = (%v, %v), erwartet \"3\"", got, ok)
	}

	// LocalDir hat Vorrang in Closest()
	localDir := filepath.Join(base, "local")
	cfgLocal, err := NewConfig(sub, localDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfgLocal.Closest(); got != localDir {
		t.Fatalf("Closest() mit LocalDir = %q, erwartet %q", got, localDir)
	}
}

func TestEnvParseBootstrapStartedEnvSetEnvAndResolve(t *testing.T) {
	parsed := ParseEnv(`
# Kommentar
SIMPLE=wert
export EXPORTED = "hallo welt # kein kommentar"
SINGLE='mit # und leerzeichen'
INLINE=abc # kommentar
URL=https://example.org/a#frag
`)
	if parsed["SIMPLE"] != "wert" ||
		parsed["EXPORTED"] != "hallo welt # kein kommentar" ||
		parsed["SINGLE"] != "mit # und leerzeichen" ||
		parsed["INLINE"] != "abc" ||
		parsed["URL"] != "https://example.org/a#frag" {
		t.Fatalf("ParseEnv Ergebnis unerwartet: %#v", parsed)
	}

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("S0LITE_EXISTING_VAR", "vor-boot")
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_BOOT_VAR")
		_ = os.Unsetenv("S0LITE_SETENV_VAR")
	})

	globalRoot := Personal("/")
	if err := os.MkdirAll(globalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	envContent := "S0LITE_EXISTING_VAR=aus-dotenv\nS0LITE_BOOT_VAR=gesetzt-beim-boot\n"
	if err := os.WriteFile(filepath.Join(globalRoot, ".env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StartedEnv["S0LITE_EXISTING_VAR"] != "vor-boot" {
		t.Fatalf("StartedEnv hat vor-boot-Wert nicht gemerkt: %q", cfg.StartedEnv["S0LITE_EXISTING_VAR"])
	}
	if err := cfg.ApplyEnv(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("S0LITE_EXISTING_VAR"); got != "vor-boot" {
		t.Fatalf("vorhandene Variable überschrieben: %q", got)
	}
	if got := os.Getenv("S0LITE_BOOT_VAR"); got != "gesetzt-beim-boot" {
		t.Fatalf("fehlende Variable nicht ergänzt: %q", got)
	}
	if got := Resolve("$S0LITE_BOOT_VAR"); got != "gesetzt-beim-boot" {
		t.Fatalf("Resolve($S0LITE_BOOT_VAR) = %q", got)
	}
	if got := Resolve("literal-value"); got != "literal-value" {
		t.Fatalf("Resolve(literal) = %q", got)
	}

	if err := cfg.SetEnv("S0LITE_SETENV_VAR", "geheim wert"); err != nil {
		t.Fatalf("SetEnv fehlgeschlagen: %v", err)
	}
	envFile := filepath.Join(globalRoot, ".env")
	info, err := os.Stat(envFile)
	if err != nil {
		t.Fatalf(".env Stat Fehler: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf(".env Rechte = %o, erwartet 0600", info.Mode().Perm())
	}
	if got := Resolve("$S0LITE_SETENV_VAR"); got != "geheim wert" {
		t.Fatalf("Resolve nach SetEnv = %q", got)
	}
}

func TestPromptResolutionAndAll13EmbeddedPrompts(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	pluginDir := filepath.Join(base, "plugin-demo")
	if err := os.MkdirAll(filepath.Join(pluginDir, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "prompts", "date.md"), []byte("plugin-date"), 0o644); err != nil {
		t.Fatal(err)
	}

	rootPrompts := filepath.Join(Personal("/"), "prompts")
	if err := os.MkdirAll(rootPrompts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootPrompts, "cwd.md"), []byte("root-cwd"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.PluginDirs = []string{pluginDir}
	SetDefaultConfig(cfg)

	if got, err := cfg.Prompt("cwd"); err != nil || got != "root-cwd" {
		t.Fatalf("Config-Root Prompt = (%q, %v), erwartet \"root-cwd\"", got, err)
	}
	if got, err := cfg.Prompt("date"); err != nil || got != "plugin-date" {
		t.Fatalf("Plugin Prompt = (%q, %v), erwartet \"plugin-date\"", got, err)
	}

	// Embedded Prompts ohne Überschreibungen testen
	cleanCfg, err := NewConfig(filepath.Join(base, "clean"), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(rootPrompts, "cwd.md"))
	SetDefaultConfig(cleanCfg)

	embeddedNames := []string{
		"system", "terminal", "tools", "cwd", "date", "context", "skills",
		"steer", "compaction", "compaction-summary", "compaction-continue",
		"goal", "image",
	}
	for _, name := range embeddedNames {
		content, err := Prompt(name)
		if err != nil {
			t.Fatalf("Prompt(%q) Fehler: %v", name, err)
		}
		if len(content) == 0 {
			t.Fatalf("Prompt(%q) ist leer", name)
		}
	}

	sysPrompt, _ := Prompt("system")
	if !strings.HasPrefix(sysPrompt, "s0lite") {
		t.Fatalf("system.md beginnt unerwartet: %q", sysPrompt)
	}
}

func TestSetEnvEnforces0600AndDeduplicates(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_ROTATE_KEY")
		_ = os.Unsetenv("S0LITE_LOCAL_KEY")
	})

	globalRoot := Personal("/")
	if err := os.MkdirAll(globalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	globalEnv := filepath.Join(globalRoot, ".env")
	initial := "# header\nS0LITE_ROTATE_KEY=alt1\nOTHER_VAR=bleibt\nexport S0LITE_ROTATE_KEY=alt2\n"
	if err := os.WriteFile(globalEnv, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(globalEnv, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv("S0LITE_ROTATE_KEY", "neu-secret"); err != nil {
		t.Fatalf("SetEnv fehlgeschlagen: %v", err)
	}

	info, err := os.Stat(globalEnv)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("globale .env Dateirechte = %o, erwartet 0600", info.Mode().Perm())
	}

	raw, err := os.ReadFile(globalEnv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "alt1") || strings.Contains(string(raw), "alt2") {
		t.Fatalf("alte Duplikat-Werte wurden nicht entfernt: %q", string(raw))
	}

	reloaded, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	envMap := reloaded.Env()
	if envMap["S0LITE_ROTATE_KEY"] != "neu-secret" {
		t.Fatalf("Env()[S0LITE_ROTATE_KEY] = %q, erwartet \"neu-secret\"", envMap["S0LITE_ROTATE_KEY"])
	}
	if envMap["OTHER_VAR"] != "bleibt" {
		t.Fatalf("Env()[OTHER_VAR] = %q, erwartet \"bleibt\"", envMap["OTHER_VAR"])
	}

	// Auch bei LocalDir mit bestehender 0644-.env muss SetEnv 0600 erzwingen.
	localDir := filepath.Join(base, "chat-local")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localEnv := filepath.Join(localDir, ".env")
	if err := os.WriteFile(localEnv, []byte("S0LITE_LOCAL_KEY=v1\nS0LITE_LOCAL_KEY=v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(localEnv, 0o644); err != nil {
		t.Fatal(err)
	}
	cfgLocal, err := NewConfig(base, localDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgLocal.SetEnv("S0LITE_LOCAL_KEY", "v3"); err != nil {
		t.Fatalf("SetEnv(LocalDir) fehlgeschlagen: %v", err)
	}
	localInfo, err := os.Stat(localEnv)
	if err != nil {
		t.Fatal(err)
	}
	if localInfo.Mode().Perm() != 0o600 {
		t.Fatalf("LocalDir .env Dateirechte = %o, erwartet 0600", localInfo.Mode().Perm())
	}
	if got := cfgLocal.Env()["S0LITE_LOCAL_KEY"]; got != "v3" {
		t.Fatalf("LocalDir Env()[S0LITE_LOCAL_KEY] = %q, erwartet \"v3\"", got)
	}
}

func TestStartedEnvPreservedAcrossMultipleConfigs(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	_ = os.Unsetenv("S0LITE_MULTI_ENV_VAR")
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_MULTI_ENV_VAR")
	})

	dir1 := filepath.Join(base, "chat1")
	dir2 := filepath.Join(base, "chat2")
	for _, d := range []string{dir1, dir2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir1, ".env"), []byte("S0LITE_MULTI_ENV_VAR=eins\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, ".env"), []byte("S0LITE_MULTI_ENV_VAR=zwei\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg1, err := NewConfig(base, dir1)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg1.ApplyEnv(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("S0LITE_MULTI_ENV_VAR"); got != "eins" {
		t.Fatalf("nach cfg1.ApplyEnv = %q, erwartet \"eins\"", got)
	}

	cfg2, err := NewConfig(base, dir2)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := cfg2.StartedEnv["S0LITE_MULTI_ENV_VAR"]; leaked {
		t.Fatal("cfg2.StartedEnv darf keine zuvor per .env geladene Variable enthalten")
	}
	if _, leaked := StartedEnv["S0LITE_MULTI_ENV_VAR"]; leaked {
		t.Fatal("globales StartedEnv darf keine zuvor per .env geladene Variable enthalten")
	}
	if err := cfg2.ApplyEnv(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("S0LITE_MULTI_ENV_VAR"); got != "zwei" {
		t.Fatalf("nach cfg2.ApplyEnv = %q, erwartet \"zwei\"", got)
	}
}

func TestStartedEnvPreservesOriginalValueAcrossSetEnv(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("S0LITE_ORIG_KEY", "original")
	_ = os.Unsetenv("S0LITE_MISSING_SETENV")
	t.Cleanup(func() {
		_ = os.Unsetenv("S0LITE_MISSING_SETENV")
	})

	cfg1, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg1.StartedEnv["S0LITE_ORIG_KEY"] != "original" {
		t.Fatalf("cfg1.StartedEnv[S0LITE_ORIG_KEY] = %q, erwartet \"original\"", cfg1.StartedEnv["S0LITE_ORIG_KEY"])
	}
	if StartedEnv["S0LITE_ORIG_KEY"] != "original" {
		t.Fatalf("StartedEnv[S0LITE_ORIG_KEY] = %q, erwartet \"original\"", StartedEnv["S0LITE_ORIG_KEY"])
	}

	if err := cfg1.SetEnv("S0LITE_ORIG_KEY", "neu"); err != nil {
		t.Fatalf("SetEnv(S0LITE_ORIG_KEY) fehlgeschlagen: %v", err)
	}
	if err := cfg1.SetEnv("S0LITE_MISSING_SETENV", "neu-gesetzt"); err != nil {
		t.Fatalf("SetEnv(S0LITE_MISSING_SETENV) fehlgeschlagen: %v", err)
	}
	if got := os.Getenv("S0LITE_ORIG_KEY"); got != "neu" {
		t.Fatalf("os.Getenv(S0LITE_ORIG_KEY) = %q, erwartet \"neu\"", got)
	}

	cfg2, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.StartedEnv["S0LITE_ORIG_KEY"] != "original" {
		t.Fatalf("cfg2.StartedEnv[S0LITE_ORIG_KEY] = %q, erwartet \"original\"", cfg2.StartedEnv["S0LITE_ORIG_KEY"])
	}
	if StartedEnv["S0LITE_ORIG_KEY"] != "original" {
		t.Fatalf("globales StartedEnv[S0LITE_ORIG_KEY] = %q, erwartet \"original\"", StartedEnv["S0LITE_ORIG_KEY"])
	}
	if _, leaked := cfg2.StartedEnv["S0LITE_MISSING_SETENV"]; leaked {
		t.Fatal("cfg2.StartedEnv darf keine ursprünglich fehlende SetEnv-Variable enthalten")
	}
	if _, leaked := StartedEnv["S0LITE_MISSING_SETENV"]; leaked {
		t.Fatal("globales StartedEnv darf keine ursprünglich fehlende SetEnv-Variable enthalten")
	}

	// Auch nach wiederholtem SetEnv muss der ursprüngliche Boot-Wert erhalten bleiben.
	if err := cfg2.SetEnv("S0LITE_ORIG_KEY", "noch-neuer"); err != nil {
		t.Fatalf("zweites SetEnv(S0LITE_ORIG_KEY) fehlgeschlagen: %v", err)
	}
	cfg3, err := NewConfig(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg3.StartedEnv["S0LITE_ORIG_KEY"] != "original" {
		t.Fatalf("cfg3.StartedEnv[S0LITE_ORIG_KEY] = %q, erwartet \"original\"", cfg3.StartedEnv["S0LITE_ORIG_KEY"])
	}
	if StartedEnv["S0LITE_ORIG_KEY"] != "original" {
		t.Fatalf("globales StartedEnv[S0LITE_ORIG_KEY] nach zweitem SetEnv = %q, erwartet \"original\"", StartedEnv["S0LITE_ORIG_KEY"])
	}
}

func TestPromptRejectsPathTraversal(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	untrustedDir := filepath.Join(base, "untrusted")
	localDir := filepath.Join(base, "work", "chat")
	for _, d := range []string{untrustedDir, filepath.Join(localDir, "prompts")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(untrustedDir, "AGENTS.md"), []byte("GEHEIM"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := NewConfig(base, localDir)
	if err != nil {
		t.Fatal(err)
	}

	invalidNames := []string{
		"",
		"   ",
		"..",
		".",
		"../secret",
		"../../../untrusted/AGENTS",
		"../../untrusted/AGENTS",
		"/etc/passwd",
		"sub/prompt",
		`sub\prompt`,
		"system ",
	}
	for _, name := range invalidNames {
		if got, err := cfg.Prompt(name); err == nil {
			t.Fatalf("Prompt(%q) hätte fehlschlagen müssen, lieferte aber %q", name, got)
		}
	}
}
