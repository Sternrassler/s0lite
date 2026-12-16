package terminal

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestHighlightColorsAndPlainMode(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	var out bytes.Buffer
	plainUI := core.NewUI(strings.NewReader(""), &out, &out, func() bool { return false })
	sample := `cd /tmp && git status --short | grep "ok" ; (echo 'hi' -n)`
	if got := Highlight(plainUI, sample); got != sample {
		t.Fatalf("Highlight ohne TTY = %q, erwartet unverändert %q", got, sample)
	}

	ttyUI := core.NewUI(strings.NewReader(""), &out, &out, func() bool { return true })
	got := Highlight(ttyUI, sample)

	wantParts := []string{
		ttyUI.Paint("cd", "blue", false),
		ttyUI.Paint("/tmp", "muted", false),
		ttyUI.Paint("&&", "muted", false),
		ttyUI.Paint("git", "blue", false),
		ttyUI.Paint("status", "muted", false),
		ttyUI.Paint("--short", "purple", false),
		ttyUI.Paint("|", "muted", false),
		ttyUI.Paint("grep", "blue", false),
		ttyUI.Paint(`"ok"`, "green", false),
		ttyUI.Paint(";", "muted", false),
		ttyUI.Paint("(", "muted", false),
		ttyUI.Paint("echo", "blue", false),
		ttyUI.Paint("'hi'", "green", false),
		ttyUI.Paint("-n", "purple", false),
		ttyUI.Paint(")", "muted", false),
	}
	for _, part := range wantParts {
		if !strings.Contains(got, part) {
			t.Fatalf("Highlight-Ausgabe %q fehlt Teil %q", got, part)
		}
	}

	envGot := Highlight(ttyUI, `FOO="bar" go test -v ./...`)
	if !strings.Contains(envGot, ttyUI.Paint("go", "blue", false)) {
		t.Fatalf("Kommando nach Env-Zuweisung nicht blau gefärbt: %q", envGot)
	}
	if !strings.Contains(envGot, ttyUI.Paint(`"bar"`, "green", false)) {
		t.Fatalf("Env-Wert-String nicht grün gefärbt: %q", envGot)
	}
	if !strings.Contains(envGot, ttyUI.Paint("-v", "purple", false)) {
		t.Fatalf("Option -v nicht purple gefärbt: %q", envGot)
	}
}
