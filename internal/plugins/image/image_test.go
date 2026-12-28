package image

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

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
	"github.com/Sternrassler/s0lite/internal/tools"
)

func setupImageTest(t *testing.T) (*core.Config, *core.HookRegistry, *core.CommandRegistry, *chat.Store, *core.UI, *bytes.Buffer, string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))
	t.Setenv("NO_COLOR", "1")

	workDir := filepath.Join(base, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(workDir, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &out, &errOut, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)
	return cfg, hooks, cmds, store, ui, &out, workDir
}

func TestImageCommandFormatsRelativePathAttachAndSystemPromptSection(t *testing.T) {
	cfg, hooks, cmds, store, ui, out, workDir := setupImageTest(t)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	ext := NewExtension(cfg, hooks, store, ag, nil, ui)
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	// System-Prompt-Section "image" prüfen.
	sections := ag.Sections(context.Background())
	foundSection := false
	for _, sec := range sections {
		if sec.Name == "image" && strings.Contains(sec.Text, "image") {
			foundSection = true
		}
	}
	if !foundSection {
		t.Fatalf("System-Prompt-Section 'image' fehlt: %#v", sections)
	}

	// Unterstützte Formate testen (png, jpg, jpeg, gif, webp) inkl. relativer & absoluter Pfade.
	for _, tc := range []struct {
		file string
		mime string
	}{
		{"a.png", "image/png"},
		{"b.jpg", "image/jpeg"},
		{"c.jpeg", "image/jpeg"},
		{"d.gif", "image/gif"},
		{"e.webp", "image/webp"},
	} {
		full := filepath.Join(workDir, tc.file)
		if err := os.WriteFile(full, []byte("fakeimg-"+tc.file), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		arg := tc.file
		if tc.file == "e.webp" {
			arg = full // absoluter Pfad
		}
		if code, err := cmds.Run(context.Background(), "/image "+arg); err != nil || code != 0 {
			t.Fatalf("/image %s Fehler (%d, %v)", arg, code, err)
		}
		if !strings.Contains(out.String(), full) {
			t.Fatalf("Bestätigung fehlt Pfad %q: %q", full, out.String())
		}
		snap := ag.AttachmentsSnapshot()
		if len(snap) < 2 {
			t.Fatalf("Attachments für %s fehlen: %#v", tc.file, snap)
		}
		lastImg := snap[len(snap)-1]
		if lastImg.Type != "image_url" || lastImg.ImageURL == nil || !strings.HasPrefix(lastImg.ImageURL.URL, "data:"+tc.mime+";base64,") {
			t.Fatalf("Data-URL für %s unerwartet: %#v", tc.file, lastImg)
		}
	}

	// Nicht unterstützte Endung und fehlende Datei schlagen fehl.
	txtPath := filepath.Join(workDir, "notes.txt")
	_ = os.WriteFile(txtPath, []byte("text"), 0o600)
	if code, err := cmds.Run(context.Background(), "/image notes.txt"); err == nil || code == 0 {
		t.Fatal("/image notes.txt hätte fehlschlagen müssen")
	}
	if code, err := cmds.Run(context.Background(), "/image missing.png"); err == nil || code == 0 {
		t.Fatal("/image missing.png hätte fehlschlagen müssen")
	}
}

func TestImageAttachedDuringActiveToolTurnDrainedIntoLoop(t *testing.T) {
	cfg, hooks, cmds, store, ui, _, workDir := setupImageTest(t)

	imgPath := filepath.Join(workDir, "shot.png")
	if err := os.WriteFile(imgPath, []byte("pngbytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	var round atomic.Int32
	var secondSawImage atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.Unmarshal(raw, &payload)

		n := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"t1\",\"type\":\"function\",\"function\":{\"name\":\"view_img\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		for _, m := range payload.Messages {
			if messageHasImage(m) {
				secondSawImage.Store(true)
			}
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Bild gesehen.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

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
	toolsReg := tools.NewRegistry(hooks)
	ag := agent.NewAgent(store, client, toolsReg, hooks, cmds, cfg)
	ag.Register(hooks, cmds)

	ext := NewExtension(cfg, hooks, store, ag, client, ui)
	testutil.InitPlugin(ext.Plugin(), hooks, cmds)

	toolsReg.Register(tools.Tool{
		Name: "view_img",
		Run: func(ctx context.Context, _ map[string]any) (tools.Result, error) {
			if code, err := cmds.Run(ctx, "/image shot.png"); err != nil || code != 0 {
				return tools.Result{}, err
			}
			return tools.Result{Text: "attached", OK: new(true)}, nil
		},
	})

	if err := ag.Turn(context.Background(), "schau dir das bild an"); err != nil {
		t.Fatalf("Turn Fehler: %v", err)
	}
	if !secondSawImage.Load() {
		t.Fatal("Während Tool-Turn angehängtes Bild wurde nicht in derselben Runde an das Modell gesendet")
	}
}

func TestRefusedImageRecoveryStagesUnavailableRollbackAndPrefixMatch(t *testing.T) {
	// 1. Stufe 1: nur Bilder ab letzter Assistant-Nachricht entfernen (ältere Bilder bleiben erhalten).
	t.Run("stage1-preserves-older-images", func(t *testing.T) {
		cfg, hooks, cmds, store, ui, out, _ := setupImageTest(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Messages []llm.Message `json:"messages"`
			}
			_ = json.Unmarshal(raw, &payload)

			n := calls.Add(1)
			if n == 1 {
				http.Error(w, "images not supported", http.StatusBadRequest)
				return
			}
			// In Stufe 1 muss Nachricht 0 das alte Bild behalten und Nachricht 2 ersetzt worden sein.
			if !messageHasImage(payload.Messages[0]) {
				t.Errorf("Stufe 1 darf älteres Bild vor letzter Assistant-Nachricht nicht entfernen")
			}
			if messageHasImage(payload.Messages[2]) || !strings.Contains(payload.Messages[2].Text(), strings.TrimSpace(refusedPlaceholder)) {
				t.Errorf("Stufe 1 hat neues Bild nicht ersetzt: %#v", payload.Messages[2])
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok nach stufe 1\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		client := llm.NewClient(cfg, hooks, srv.Client())
		ag := agent.NewAgent(store, client, nil, hooks, cmds, cfg)
		ext := NewExtension(cfg, hooks, store, ag, client, ui)
		testutil.InitPlugin(ext.Plugin(), hooks, cmds)

		initial := []llm.Message{
			{Role: "user", Content: []llm.ContentPart{{Type: "text", Text: "alt"}, {Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,QQ=="}}}},
			{Role: "assistant", Content: "verstanden"},
			{Role: "user", Content: []llm.ContentPart{{Type: "text", Text: "neu"}, {Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,Qg=="}}}},
		}
		if err := store.AppendMessage(initial...); err != nil {
			t.Fatal(err)
		}

		var restartCount atomic.Int32
		hooks.After("agent.restart", 0, func(_ *core.Call) error {
			restartCount.Add(1)
			return nil
		})

		resp, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: store.Messages(),
		})
		if err != nil {
			t.Fatalf("Complete nach Stufe 1 fehlgeschlagen: %v", err)
		}
		if resp.Message.Text() != "ok nach stufe 1" {
			t.Fatalf("Antwort = %q", resp.Message.Text())
		}
		if restartCount.Load() != 1 {
			t.Fatalf("agent.restart Aufrufe = %d, erwartet 1", restartCount.Load())
		}
		if !strings.Contains(out.String(), "1 Nachricht") {
			t.Fatalf("Warnung mit Anzahl entfernter Nachrichten fehlt: %q", out.String())
		}
		msgs := store.Messages()
		if !messageHasImage(msgs[0]) || messageHasImage(msgs[2]) {
			t.Fatalf("Store-Zustand nach Stufe 1 unerwartet: %#v", msgs)
		}
	})

	// 2. Stufe 2: wenn Stufe 1 erneut abgelehnt wird, auch ältere Bilder entfernen.
	t.Run("stage2-removes-all-images", func(t *testing.T) {
		cfg, hooks, cmds, store, ui, out, _ := setupImageTest(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct {
				Messages []llm.Message `json:"messages"`
			}
			_ = json.Unmarshal(raw, &payload)

			n := calls.Add(1)
			if n <= 2 {
				http.Error(w, "vision refused", http.StatusBadRequest)
				return
			}
			for _, m := range payload.Messages {
				if messageHasImage(m) {
					t.Errorf("Stufe 2 hätte alle Bilder entfernen müssen: %#v", m)
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok nach stufe 2\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		client := llm.NewClient(cfg, hooks, srv.Client())
		ag := agent.NewAgent(store, client, nil, hooks, cmds, cfg)
		ext := NewExtension(cfg, hooks, store, ag, client, ui)
		testutil.InitPlugin(ext.Plugin(), hooks, cmds)

		initial := []llm.Message{
			{Role: "user", Content: []llm.ContentPart{{Type: "text", Text: "alt"}, {Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,QQ=="}}}},
			{Role: "assistant", Content: "verstanden"},
			{Role: "user", Content: []llm.ContentPart{{Type: "text", Text: "neu"}, {Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,Qg=="}}}},
		}
		if err := store.AppendMessage(initial...); err != nil {
			t.Fatal(err)
		}

		resp, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: store.Messages(),
		})
		if err != nil {
			t.Fatalf("Complete nach Stufe 2 fehlgeschlagen: %v", err)
		}
		if resp.Message.Text() != "ok nach stufe 2" {
			t.Fatalf("Antwort = %q", resp.Message.Text())
		}
		if !strings.Contains(out.String(), "2 Nachricht") {
			t.Fatalf("Warnung mit Anzahl entfernter Nachrichten (2) fehlt: %q", out.String())
		}
	})

	// 3. ErrUnavailable wird ignoriert (kein Entfernen von Bildern).
	t.Run("skips-unavailable-errors", func(t *testing.T) {
		cfg, hooks, cmds, store, ui, _, _ := setupImageTest(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(w, "service overloaded", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		client := llm.NewClient(cfg, hooks, srv.Client())
		client.Sleep = func(_ context.Context, _ time.Duration) error { return nil }
		// Patient retries 503 indefinitely unless llm.pace stops it.
		hooks.Before("llm.pace", 0, func(c *core.Call) error {
			c.SetResult(false)
			return nil
		})
		ag := agent.NewAgent(store, client, nil, hooks, cmds, cfg)
		ext := NewExtension(cfg, hooks, store, ag, client, ui)
		testutil.InitPlugin(ext.Plugin(), hooks, cmds)

		_, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: []llm.Message{{Role: "user", Content: []llm.ContentPart{{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,QQ=="}}}}},
		})
		if !llm.IsUnavailable(err) || calls.Load() != 1 {
			t.Fatalf("Bei ErrUnavailable darf refused nicht eingreifen: err=%v calls=%d", err, calls.Load())
		}
	})

	// 4. Scheitert Request auch ohne Bilder, bleibt Store unverändert und Originalfehler wird zurückgegeben.
	t.Run("rollback-when-imageless-also-fails", func(t *testing.T) {
		cfg, hooks, cmds, store, ui, _, _ := setupImageTest(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				http.Error(w, "ORIGINAL_REFUSAL_ERR", http.StatusBadRequest)
				return
			}
			http.Error(w, "IMAGELESS_ERR", http.StatusBadRequest)
		}))
		defer srv.Close()

		client := llm.NewClient(cfg, hooks, srv.Client())
		ag := agent.NewAgent(store, client, nil, hooks, cmds, cfg)
		ext := NewExtension(cfg, hooks, store, ag, client, ui)
		testutil.InitPlugin(ext.Plugin(), hooks, cmds)

		orig := []llm.Message{
			{Role: "user", Content: []llm.ContentPart{{Type: "text", Text: "bild"}, {Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,QQ=="}}}},
		}
		if err := store.AppendMessage(orig...); err != nil {
			t.Fatal(err)
		}

		_, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: store.Messages(),
		})
		if err == nil || !strings.Contains(err.Error(), "ORIGINAL_REFUSAL_ERR") {
			t.Fatalf("Originalfehler erwartet, bekam %v", err)
		}
		if !messageHasImage(store.Messages()[0]) {
			t.Fatal("Bei Rollback müssen Originalbilder im Store erhalten bleiben")
		}
	})

	// 5. Abweichende Anfrage (z. B. Compaction) verändert den Chat-Store nicht.
	t.Run("non-store-request-does-not-mutate-store", func(t *testing.T) {
		cfg, hooks, cmds, store, ui, out, _ := setupImageTest(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				http.Error(w, "refused", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"compaction ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer srv.Close()

		client := llm.NewClient(cfg, hooks, srv.Client())
		ag := agent.NewAgent(store, client, nil, hooks, cmds, cfg)
		ext := NewExtension(cfg, hooks, store, ag, client, ui)
		testutil.InitPlugin(ext.Plugin(), hooks, cmds)

		// Haupt-Store enthält ein eigenes Bild, das nicht Teil der Compaction-Anfrage ist.
		if err := store.AppendMessage(llm.Message{
			Role:    "user",
			Content: []llm.ContentPart{{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,U1RPUkU="}}},
		}); err != nil {
			t.Fatal(err)
		}

		reqMsgs := []llm.Message{
			{Role: "user", Content: []llm.ContentPart{{Type: "text", Text: "andere anfrage"}, {Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,T1RIRVI="}}}},
		}
		resp, err := client.Complete(context.Background(), llm.Request{
			Provider: llm.Provider{Name: "mock", URL: srv.URL, Key: "", HasKey: true},
			Model:    "m",
			Messages: reqMsgs,
		})
		if err != nil || resp.Message.Text() != "compaction ok" {
			t.Fatalf("Unerwartetes Ergebnis: resp=%#v err=%v", resp, err)
		}
		if !messageHasImage(store.Messages()[0]) {
			t.Fatal("Haupt-Store darf bei abweichender Anfrage seine Bilder nicht verlieren")
		}
		if !strings.Contains(out.String(), "1 Nachricht") {
			t.Fatalf("Warnung fehlt: %q", out.String())
		}
	})
}
