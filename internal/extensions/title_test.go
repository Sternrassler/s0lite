package extensions

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestTitleCommandSetsAndReadsMetaTitle(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	ui := core.NewUI(strings.NewReader(""), &stdout, &stderr, func() bool { return false })
	store := chat.NewStore(cfg, hooks, cmds, ui)

	titleExt := NewTitleExtension(store, ui)
	testutil.InitPlugin(titleExt.Plugin(), hooks, cmds)

	// Ohne Titel zeigt /title "No title".
	if code, err := cmds.Run(context.Background(), "/title"); err != nil || code != 0 {
		t.Fatalf("/title leer Fehler (%d, %v)", code, err)
	}
	if !strings.Contains(stdout.String(), "No title") {
		t.Fatalf("/title ohne gesetzten Titel = %q", stdout.String())
	}

	// Titel setzen speichert in meta["title"].
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/title Bugfix im Parser"); err != nil || code != 0 {
		t.Fatalf("/title setzen Fehler (%d, %v)", code, err)
	}
	if store.Title() != "Bugfix im Parser" {
		t.Fatalf("store.Title() = %q, erwartet %q", store.Title(), "Bugfix im Parser")
	}

	// Persistierung behält Titel bei.
	if err := store.AppendMessage(llm.Message{Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if metaTitle, _ := store.Meta()["title"].(string); metaTitle != "Bugfix im Parser" {
		t.Fatalf("meta[title] = %q, erwartet %q", metaTitle, "Bugfix im Parser")
	}

	// /title ohne Args gibt gesetzten Titel aus.
	stdout.Reset()
	if code, err := cmds.Run(context.Background(), "/title"); err != nil || code != 0 {
		t.Fatalf("/title lesen Fehler (%d, %v)", code, err)
	}
	if strings.TrimSpace(stdout.String()) != "Bugfix im Parser" {
		t.Fatalf("/title Ausgabe = %q, erwartet %q", stdout.String(), "Bugfix im Parser")
	}
}
