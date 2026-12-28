package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"syscall"
)

// StatusItem beschreibt ein Element der Statusleiste für den Hook "statusline.items".
type StatusItem struct {
	Text  string
	Title string
	Off   bool
}

// AppendStatusItem hängt ein Statusline-Item an einen "statusline.items"-Hook-Call an.
func AppendStatusItem(call *Call, item StatusItem) {
	if call == nil || len(call.Args) == 0 {
		return
	}
	dst, ok := call.Args[0].(*[]StatusItem)
	if !ok || dst == nil {
		return
	}
	*dst = append(*dst, item)
}

// KeyEvent beschreibt eine geparste Tastatur- oder Paste-Eingabe.
type KeyEvent struct {
	Name   string
	Rune   rune
	Text   string
	Raw    string
	Repeat bool
}

// KeyHandler verarbeitet ein KeyEvent ohne Abhängigkeit auf UI-Box-Typen
// und meldet per Rückgabewert, ob das Ereignis konsumiert wurde.
type KeyHandler func(ctx context.Context, key KeyEvent) bool

// ErrPaused kennzeichnet einen pausierten Turn für den Ausgang "‖ Paused".
var ErrPaused = errors.New("Turn pausiert")

// InputPort definiert den schmalen Kernvertrag für Eingabebox-Interaktionen.
type InputPort interface {
	Refresh()
	Prefill(text string)
	OnKey(keyName string, handler KeyHandler)
	Asking() bool
	RunDialog(ctx context.Context, box *DialogBox) (string, error)
}

// InputBoxPort definiert den schmalen Kernvertrag für eine laufende Eingabebox.
type InputBoxPort interface {
	IsSession() bool
	IsKeysOnly() bool
	CurrentText() string
	SetText(text string)
}

// WaitPort definiert den schmalen Kernvertrag für aktive Wait-Timer.
type WaitPort interface {
	Active() bool
}

// SteerPort definiert den schmalen Kernvertrag für Turn-Steering- und Pause-Zustände.
type SteerPort interface {
	Waiting() []string
	Queued() []string
	Paused() bool
}

// ReloadSession beschreibt den schmalen Session-/Store-Vertrag für ReloadProcess.
type ReloadSession interface {
	ID() string
	Persisted() bool
	Persist() error
	End()
	Reopen()
}

// NoteWriter beschreibt den schmalen Notiz-Vertrag für ReloadProcess.
type NoteWriter interface {
	Note(ctx context.Context, cmd, result string) error
}

type remoteSessionContextKey struct{}

// WithRemoteSession markiert ctx als Aufruf aus einer externen Socket-IPC-Verbindung.
func WithRemoteSession(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, remoteSessionContextKey{}, true)
}

// IsRemoteSession meldet, ob ctx aus einer externen Socket-IPC-Verbindung stammt.
func IsRemoteSession(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(remoteSessionContextKey{}).(bool)
	return v
}

// CommandFieldArgs zerlegt Befehlsargumente unter Erhalt der CLI-Argv-Grenzen aus ctx.
func CommandFieldArgs(ctx context.Context, args string) []string {
	if raw, ok := CommandArgsFromContext(ctx); ok {
		return raw
	}
	return SplitCommandTokens(args)
}

func SplitCommandTokens(input string) []string {
	var tokens []string
	var cur strings.Builder
	var quote rune
	escaped := false
	inToken := false

	for _, r := range input {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			inToken = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inToken = true
			continue
		}
		if r == '"' || r == '\'' {
			quote = r
			inToken = true
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteRune(r)
		inToken = true
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func envMapToSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// StartedEnvSlice liefert die beim Start erfasste Prozess-Umgebung als sortiertes KEY=VALUE-Slice.
func StartedEnvSlice(cfg *Config) []string {
	var envMap map[string]string
	if cfg != nil && len(cfg.StartedEnv) > 0 {
		envMap = cfg.StartedEnv
	} else {
		startedEnvMu.Lock()
		envMap = cloneStringMap(StartedEnv)
		startedEnvMu.Unlock()
	}
	return envMapToSlice(envMap)
}

// ResolveExecutableForExec ermittelt und prüft den Pfad des ausführbaren Binaries für Exec.
func ResolveExecutableForExec(executableFunc func() (string, error), hasCustomExec bool) (string, error) {
	exeFn := os.Executable
	if executableFunc != nil {
		exeFn = executableFunc
	}
	exe, err := exeFn()
	if err != nil {
		return "", fmt.Errorf("Executable ermitteln fehlgeschlagen: %w", err)
	}
	if !hasCustomExec {
		info, statErr := os.Stat(exe)
		if statErr != nil {
			return "", fmt.Errorf("Executable %q nicht erreichbar: %w", exe, statErr)
		}
		if info.IsDir() {
			return "", fmt.Errorf("Executable %q ist ein Verzeichnis", exe)
		}
	}
	return exe, nil
}

func isNilInterfaceValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

// ReloadProcess startet das aktuelle Binary neu und setzt bei aktiver Sitzung den Chat fort.
func ReloadProcess(
	ctx context.Context,
	cfg *Config,
	hooks *HookRegistry,
	session ReloadSession,
	hasMessages bool,
	notes NoteWriter,
	executableFunc func() (string, error),
	execFunc func(argv0 string, argv []string, envv []string) error,
	turnActive bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	exe, err := ResolveExecutableForExec(executableFunc, execFunc != nil)
	if err != nil {
		return err
	}

	if turnActive {
		if !isNilInterfaceValue(notes) {
			_ = notes.Note(ctx, "reload", "reloading process")
		} else if hooks != nil {
			_, _ = hooks.InvokeContext(ctx, HookAgentNote, nil, "reload", "reloading process")
		}
	}

	argv, err := prepareReloadArgv(exe, session, turnActive, hasMessages)
	if err != nil {
		return err
	}

	envv := StartedEnvSlice(cfg)
	execFn := syscall.Exec
	if execFunc != nil {
		execFn = execFunc
	}
	if err := execFn(exe, argv, envv); err != nil {
		if !isNilInterfaceValue(session) {
			session.Reopen()
		}
		return fmt.Errorf("Reload fehlgeschlagen; Sitzung wurde wiederhergestellt (beendete Hintergrund-Tasks wie Terminal-Sessions müssen bei Bedarf neu gestartet werden): %w", err)
	}
	return nil
}

func prepareReloadArgv(exe string, session ReloadSession, turnActive, hasMessages bool) ([]string, error) {
	argv := []string{exe}
	if isNilInterfaceValue(session) {
		return argv, nil
	}
	if !hasMessages {
		if hm, ok := session.(interface{ HasMessages() bool }); ok {
			hasMessages = hm.HasMessages()
		}
	}
	if turnActive || hasMessages || session.Persisted() {
		if err := session.Persist(); err != nil {
			return nil, err
		}
		argv = append(argv, "resume", session.ID())
		if turnActive {
			argv = append(argv, "continue", "reloaded")
		}
	}
	session.End()
	return argv, nil
}
