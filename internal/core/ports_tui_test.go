package core

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type fakeReloadSession struct {
	id        string
	persisted bool
	persistFn func() error
	persistN  int
	endN      int
	reopenN   int
}

func (f *fakeReloadSession) ID() string      { return f.id }
func (f *fakeReloadSession) Persisted() bool { return f.persisted }
func (f *fakeReloadSession) Persist() error {
	f.persistN++
	if f.persistFn != nil {
		return f.persistFn()
	}
	f.persisted = true
	return nil
}
func (f *fakeReloadSession) End()    { f.endN++ }
func (f *fakeReloadSession) Reopen() { f.reopenN++ }

type fakeNoteWriter struct {
	calls []string
}

func (n *fakeNoteWriter) Note(_ context.Context, cmd, result string) error {
	n.calls = append(n.calls, cmd+":"+result)
	return nil
}

func TestAppendStatusItemAndRemoteSession(t *testing.T) {
	// Nil- und Typfehler-Schutz für AppendStatusItem.
	AppendStatusItem(nil, StatusItem{Title: "x", Text: "y"})
	AppendStatusItem(&Call{}, StatusItem{Title: "x", Text: "y"})
	AppendStatusItem(&Call{Args: []any{"not-slice"}}, StatusItem{Title: "x", Text: "y"})

	var items []StatusItem
	AppendStatusItem(&Call{Args: []any{&items}}, StatusItem{Title: "goal", Text: "◎ Test", Off: true})
	if len(items) != 1 || items[0].Title != "goal" || items[0].Text != "◎ Test" || !items[0].Off {
		t.Fatalf("AppendStatusItem() = %#v", items)
	}

	var nilCtx context.Context
	if IsRemoteSession(nilCtx) || IsRemoteSession(context.Background()) {
		t.Fatal("IsRemoteSession() sollte ohne Markierung false liefern")
	}
	if !IsRemoteSession(WithRemoteSession(nilCtx)) {
		t.Fatal("IsRemoteSession(WithRemoteSession(nil)) sollte true liefern")
	}
	if !IsRemoteSession(WithRemoteSession(context.Background())) {
		t.Fatal("IsRemoteSession(WithRemoteSession(ctx)) sollte true liefern")
	}
}

func TestCommandFieldArgsTokensAndArgvContext(t *testing.T) {
	got := CommandFieldArgs(context.Background(), `  set "hello world" 'a\b' escaped\ space  `)
	want := []string{"set", "hello world", `a\b`, "escaped space"}
	if !slices.Equal(got, want) {
		t.Fatalf("CommandFieldArgs(string) = %#v, erwartet %#v", got, want)
	}

	ctx := context.WithValue(context.Background(), commandArgsContextKey{}, []string{"a b", "c"})
	gotCtx := CommandFieldArgs(ctx, "ignored")
	if !slices.Equal(gotCtx, []string{"a b", "c"}) {
		t.Fatalf("CommandFieldArgs(ctx) = %#v, erwartet [a b, c]", gotCtx)
	}
}

func TestReloadProcessContractsAndRecovery(t *testing.T) {
	cfg := &Config{
		StartedEnv: map[string]string{
			"Z_KEY": "2",
			"A_KEY": "1",
		},
	}

	// 1. Leere, nicht persistierte Session ohne aktiven Turn -> kein resume.
	sessEmpty := &fakeReloadSession{id: "chat-empty"}
	var gotExe string
	var gotArgv []string
	var gotEnv []string
	err := ReloadProcess(
		context.Background(),
		cfg,
		nil,
		sessEmpty,
		false,
		nil,
		func() (string, error) { return "/bin/s0lite", nil },
		func(argv0 string, argv []string, envv []string) error {
			gotExe = argv0
			gotArgv = append([]string(nil), argv...)
			gotEnv = append([]string(nil), envv...)
			return nil
		},
		false,
	)
	if err != nil {
		t.Fatalf("ReloadProcess(empty) Fehler: %v", err)
	}
	if gotExe != "/bin/s0lite" || !slices.Equal(gotArgv, []string{"/bin/s0lite"}) {
		t.Fatalf("Exec = (%q, %v), erwartet (/bin/s0lite, [/bin/s0lite])", gotExe, gotArgv)
	}
	if !slices.Equal(gotEnv, []string{"A_KEY=1", "Z_KEY=2"}) {
		t.Fatalf("StartedEnv = %v", gotEnv)
	}
	if sessEmpty.persistN != 0 || sessEmpty.endN != 1 || sessEmpty.reopenN != 0 {
		t.Fatalf("Session-Aufrufe unerwartet: %+v", sessEmpty)
	}

	// 2. Aktiver Turn + hasMessages -> NoteWriter, Persist, End, resume <id> continue reloaded.
	sessActive := &fakeReloadSession{id: "chat-42"}
	notes := &fakeNoteWriter{}
	var nilCtx context.Context
	err = ReloadProcess(
		nilCtx,
		cfg,
		nil,
		sessActive,
		true,
		notes,
		func() (string, error) { return "/bin/s0lite", nil },
		func(_ string, argv []string, _ []string) error {
			gotArgv = append([]string(nil), argv...)
			return nil
		},
		true,
	)
	if err != nil {
		t.Fatalf("ReloadProcess(active) Fehler: %v", err)
	}
	if !slices.Equal(notes.calls, []string{"reload:reloading process"}) {
		t.Fatalf("NoteWriter calls = %v", notes.calls)
	}
	if !slices.Equal(gotArgv, []string{"/bin/s0lite", "resume", "chat-42", "continue", "reloaded"}) {
		t.Fatalf("Exec Argv (active) = %v", gotArgv)
	}
	if sessActive.persistN != 1 || sessActive.endN != 1 {
		t.Fatalf("Session-Aufrufe (active) = %+v", sessActive)
	}

	// 3. Exec-Fehler ruft Reopen() auf und typisiertes nil verursacht keine Panics.
	hooks := NewHookRegistry()
	var hookNote string
	hooks.After("agent.note", 0, func(c *Call) error {
		if len(c.Args) >= 2 {
			hookNote, _ = c.Args[0].(string)
		}
		return nil
	})
	var nilSess *fakeReloadSession
	var nilNotes *fakeNoteWriter
	if err := ReloadProcess(
		context.Background(),
		cfg,
		hooks,
		nilSess,
		false,
		nilNotes,
		func() (string, error) { return "/bin/s0lite", nil },
		func(_ string, _ []string, _ []string) error { return nil },
		true,
	); err != nil {
		t.Fatalf("ReloadProcess(typed-nil) Fehler: %v", err)
	}
	if hookNote != "reload" {
		t.Fatalf("Fallback agent.note Hook nicht aufgerufen: %q", hookNote)
	}

	sessFail := &fakeReloadSession{id: "chat-fail", persisted: true}
	err = ReloadProcess(
		context.Background(),
		cfg,
		nil,
		sessFail,
		false,
		nil,
		func() (string, error) { return "/bin/s0lite", nil },
		func(_ string, _ []string, _ []string) error { return errors.New("boom") },
		false,
	)
	if err == nil || !strings.Contains(err.Error(), "Sitzung wurde wiederhergestellt") {
		t.Fatalf("erwartete Wiederherstellungsfehler, bekam: %v", err)
	}
	if sessFail.reopenN != 1 {
		t.Fatalf("Reopen() wurde %d-mal aufgerufen, erwartet 1", sessFail.reopenN)
	}
}
