package extensions

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/agent"
	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestTodaySectionFormatsYYYYMMDD(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "user"))
	t.Setenv("S0LITE_HOME", filepath.Join(base, "s0home"))

	hooks := core.NewHookRegistry()
	cmds := core.NewCommandRegistry()
	cfg, err := core.NewConfigWithHooks(base, "", hooks)
	if err != nil {
		t.Fatal(err)
	}
	store := chat.NewStore(cfg, hooks, cmds, nil)
	ag := agent.NewAgent(store, nil, nil, hooks, cmds, cfg)

	todayExt := NewTodayExtension(cfg, hooks)
	todayExt.Now = func() time.Time {
		return time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)
	}
	testutil.InitPlugin(todayExt.Plugin(), hooks, cmds)

	secs := ag.Sections(context.Background())
	if len(secs) != 1 || secs[0].Name != "date" {
		t.Fatalf("date Section unerwartet: %#v", secs)
	}
	if secs[0].Text != "Today is 2026-12-16." {
		t.Fatalf("date Section Text = %q, erwartet %q", secs[0].Text, "Today is 2026-12-16.")
	}
}
