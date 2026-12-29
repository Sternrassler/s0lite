package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func writeJSONLineResponse(conn net.Conn, resp sessionResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		data = []byte(`{"ok":false,"error":"Antwort konnte nicht serialisiert werden","code":1}`)
	}
	data = append(data, '\n')
	_, _ = conn.Write(data)
}

func (s *SessionExtension) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetReadDeadline(time.Now().Add(sessionIPCReadTimeout))
	line, err := readLimitedLine(conn)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return
		}
		writeJSONLineResponse(conn, sessionResponse{
			OK:    false,
			Error: err.Error(),
			Code:  1,
		})
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}

	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil || raw == nil {
		writeJSONLineResponse(conn, sessionResponse{
			OK:    false,
			Error: "ungültige JSON-Line-Nachricht",
			Code:  1,
		})
		return
	}

	reqCtx := core.WithAskingSuppressed(core.WithRemoteSession(context.Background()))
	res, hookErr := s.Hooks.InvokeContext(reqCtx, core.HookSessionReceive, func(callCtx context.Context, _ *core.Call) (any, error) {
		return s.handleReceiveDefault(callCtx, raw), nil
	}, raw, conn)

	var resp sessionResponse
	if hookErr != nil {
		resp = sessionResponse{
			OK:    false,
			Error: hookErr.Error(),
			Code:  1,
		}
	} else if r, ok := res.(sessionResponse); ok {
		resp = r
	} else if rp, ok := res.(*sessionResponse); ok && rp != nil {
		resp = *rp
	} else {
		resp = sessionResponse{
			OK:   true,
			Code: 0,
		}
	}
	writeJSONLineResponse(conn, resp)
}

func extractArgvFromMap(raw map[string]any) ([]string, string) {
	if raw == nil {
		return nil, ""
	}
	if v, ok := raw["argv"]; ok {
		switch list := v.(type) {
		case []string:
			if len(list) > 0 {
				return append([]string(nil), list...), ""
			}
		case []any:
			if len(list) > 0 {
				out := make([]string, 0, len(list))
				for _, item := range list {
					if str, ok := item.(string); ok {
						out = append(out, str)
					} else {
						out = append(out, fmt.Sprint(item))
					}
				}
				return out, ""
			}
		}
	}
	if text, ok := raw["text"].(string); ok {
		return nil, text
	}
	return nil, ""
}

func (s *SessionExtension) handleReceiveDefault(ctx context.Context, raw map[string]any) sessionResponse {
	msgType, _ := raw["type"].(string)
	if msgType != "command" {
		return sessionResponse{
			OK:    false,
			Error: fmt.Sprintf("unbekannter Nachrichtentyp %q", msgType),
			Code:  1,
		}
	}

	argv, text := extractArgvFromMap(raw)
	if len(argv) == 0 && strings.TrimSpace(text) == "" {
		return sessionResponse{
			OK:    false,
			Error: "kein Befehl angegeben",
			Code:  1,
		}
	}

	s.execMu.Lock()
	defer s.execMu.Unlock()

	s.remoteDepth.Add(1)
	defer s.remoteDepth.Add(-1)

	var restoreAsking func()
	if s.Input != nil {
		restoreAsking = s.Input.SuppressAsking()
		defer restoreAsking()
	}

	cmdCtx := core.WithAskingSuppressed(core.WithRemoteSession(ctx))

	var outBuf, errBuf bytes.Buffer
	u := core.ResolveUI(s.UI)
	if u != nil {
		prevOut, prevErr := u.SwapWriters(&outBuf, &errBuf)
		defer u.SwapWriters(prevOut, prevErr)
	}

	cmds := core.ResolveCommands(s.Commands, s.Kernel)
	var code int
	var runErr error
	if len(argv) > 0 {
		code, runErr = cmds.RunArgv(cmdCtx, argv)
	} else {
		code, runErr = cmds.Run(cmdCtx, text)
	}

	outStr := outBuf.String()
	errStr := strings.TrimSpace(errBuf.String())
	if runErr != nil {
		if code == 0 {
			code = 1
		}
		if errStr == "" {
			errStr = runErr.Error()
		}
	}
	return sessionResponse{
		OK:     runErr == nil && code == 0,
		Output: outStr,
		Error:  errStr,
		Code:   code,
	}
}

// ForwardSessionCommand sendet einen Befehl per JSON-Line-IPC an eine laufende Session
// nach strikter Sicherheitsprüfung von Socket-Ordner und Socket-Datei.
func ForwardSessionCommand(ctx context.Context, sessionID string, argv []string, ui *core.UI) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(sessionID)
	if !core.IsValidSessionChatID(trimmed) {
		return 1, fmt.Errorf("ungültige Session-ID %q", sessionID)
	}
	if len(argv) == 0 {
		return 1, errors.New("--session=<id> erfordert einen Befehl")
	}

	dir := core.SessionSocketDir()
	if err := verifySafeSocketDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 1, fmt.Errorf("Session %q nicht gefunden", trimmed)
		}
		return 1, err
	}
	sockPath := filepath.Join(dir, trimmed+".sock")
	if err := verifySafeSocketFile(sockPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 1, fmt.Errorf("Session %q nicht gefunden", trimmed)
		}
		return 1, err
	}

	dialer := net.Dialer{Timeout: sessionDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return 1, fmt.Errorf("Session %q nicht erreichbar: %w", trimmed, err)
	}
	defer func() { _ = conn.Close() }()

	doneWatch := make(chan struct{})
	defer close(doneWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-doneWatch:
		}
	}()

	reqBytes, err := json.Marshal(sessionMessage{
		Type: "command",
		Argv: argv,
	})
	if err != nil {
		return 1, err
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := conn.Write(reqBytes); err != nil {
		return 1, fmt.Errorf("Befehl an Session %q senden fehlgeschlagen: %w", trimmed, err)
	}

	respLine, err := readLimitedLine(conn)
	if err != nil {
		if ctx.Err() != nil {
			return 130, ctx.Err()
		}
		return 1, fmt.Errorf("Antwort von Session %q lesen fehlgeschlagen: %w", trimmed, err)
	}

	var resp sessionResponse
	if err := json.Unmarshal(bytes.TrimSpace(respLine), &resp); err != nil {
		return 1, fmt.Errorf("ungültige Antwort von Session %q: %w", trimmed, err)
	}
	if resp.Output != "" && ui != nil {
		ui.Write(resp.Output, core.WriteOptions{})
	}
	if resp.Error != "" {
		code := resp.Code
		if code == 0 {
			code = 1
		}
		return code, errors.New(resp.Error)
	}
	return resp.Code, nil
}

// Forward leitet argv per JSON-Line-IPC an sessionID weiter und schreibt Output über UI.
func (s *SessionExtension) Forward(ctx context.Context, sessionID string, argv []string) (int, error) {
	return ForwardSessionCommand(ctx, sessionID, argv, core.ResolveUI(s.UI))
}

// ActiveSessions liefert alle aktuell erreichbaren laufenden Session-IDs sortiert zurück
// und bereinigt sicher verwaiste Sockets.
func (s *SessionExtension) ActiveSessions() ([]string, error) {
	dir := core.SessionSocketDir()
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if err := verifySafeSocketDir(dir); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	lockPath := filepath.Join(dir, ".lock")
	var active []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".sock") {
			continue
		}
		id := strings.TrimSuffix(name, ".sock")
		if !core.IsValidSessionChatID(id) {
			continue
		}
		sockPath := filepath.Join(dir, name)
		if err := verifySafeSocketFile(sockPath); err != nil {
			continue
		}
		if s != nil && s.isOwnSocket(id, sockPath) {
			active = append(active, id)
			continue
		}
		if conn, dialErr := (&net.Dialer{Timeout: sessionProbeTimeout}).DialContext(context.Background(), "unix", sockPath); dialErr == nil {
			_ = conn.Close()
			active = append(active, id)
			continue
		}
		// Verwaister Socket: unter core.Locked() re-verifizieren und sicher entfernen.
		_ = core.Locked(lockPath, func() error {
			if err := verifySafeSocketDir(dir); err != nil {
				return err
			}
			if err := verifySafeSocketFile(sockPath); err != nil {
				return nil
			}
			if conn, dialErr := (&net.Dialer{Timeout: sessionProbeTimeout}).DialContext(context.Background(), "unix", sockPath); dialErr == nil {
				_ = conn.Close()
				active = append(active, id)
				return nil
			}
			return safeRemoveSocket(dir, sockPath)
		})
	}

	slices.Sort(active)
	return active, nil
}

func (s *SessionExtension) onBeforeKernelRun(call *core.Call) error {
	if s == nil || s.DisableForward || call == nil || len(call.Args) == 0 {
		return nil
	}
	argv, ok := call.Args[0].([]string)
	if !ok {
		return nil
	}

	var (
		isolated    bool
		sessionSet  bool
		sessionID   string
		maxStepsSet bool
		i           int
	)
	for i < len(argv) {
		arg := argv[i]
		switch {
		case arg == "--isolated" || arg == "-isolated":
			isolated = true
			i++
		case strings.HasPrefix(arg, "--session="):
			sessionSet = true
			sessionID = strings.TrimSpace(strings.TrimPrefix(arg, "--session="))
			i++
		case strings.HasPrefix(arg, "-session="):
			sessionSet = true
			sessionID = strings.TrimSpace(strings.TrimPrefix(arg, "-session="))
			i++
		case arg == "--session" || arg == "-session":
			call.SetResult(1)
			return fmt.Errorf("Startoption %q erwartet die Form --session=<id>", arg)
		case strings.HasPrefix(arg, "--max-steps="):
			if err := validateMaxStepsOption(arg, strings.TrimPrefix(arg, "--max-steps=")); err != nil {
				call.SetResult(1)
				return err
			}
			maxStepsSet = true
			i++
		case strings.HasPrefix(arg, "-max-steps="):
			if err := validateMaxStepsOption(arg, strings.TrimPrefix(arg, "-max-steps=")); err != nil {
				call.SetResult(1)
				return err
			}
			maxStepsSet = true
			i++
		case arg == "--max-steps" || arg == "-max-steps":
			call.SetResult(1)
			return fmt.Errorf("Startoption %q erwartet die Form --max-steps=<n>", arg)
		default:
			goto done
		}
	}
done:
	rest := argv[i:]
	for _, arg := range rest {
		if arg == "--" {
			break
		}
		if arg == "--isolated" || arg == "-isolated" ||
			arg == "--session" || arg == "-session" ||
			strings.HasPrefix(arg, "--session=") || strings.HasPrefix(arg, "-session=") ||
			arg == "--max-steps" || arg == "-max-steps" ||
			strings.HasPrefix(arg, "--max-steps=") || strings.HasPrefix(arg, "-max-steps=") {
			call.SetResult(1)
			return fmt.Errorf("Startoption %q muss vor Befehlen angegeben werden", arg)
		}
	}
	if isolated && sessionSet && sessionID != "" {
		call.SetResult(1)
		return errors.New("Startoptionen --isolated und --session=<id> können nicht kombiniert werden")
	}
	if maxStepsSet && sessionSet && sessionID != "" {
		call.SetResult(1)
		return errors.New("Startoptionen --max-steps=<n> und --session=<id> können nicht kombiniert werden")
	}

	target := ""
	if !isolated {
		if sessionSet {
			target = sessionID
		} else if len(rest) > 0 {
			target = strings.TrimSpace(os.Getenv("S0LITE_SESSION"))
		}
	}
	if target != "" {
		code, err := s.Forward(call.Context, target, rest)
		call.SetResult(code)
		return err
	}
	if i > 0 {
		call.Args[0] = rest
	}
	return nil
}

func validateMaxStepsOption(arg, raw string) error {
	val := strings.TrimSpace(raw)
	if val == "" {
		return fmt.Errorf("Startoption %q erwartet eine ganze Zahl (--max-steps=<n>)", arg)
	}
	if _, err := strconv.Atoi(val); err != nil {
		return fmt.Errorf("Startoption %q erwartet eine ganze Zahl (--max-steps=<n>)", arg)
	}
	return nil
}

func (s *SessionExtension) onKernelStart(_ *core.Call) error {
	if s == nil || s.Store == nil {
		return nil
	}
	return s.Claim(s.Store.ID())
}

func (s *SessionExtension) onBeforeChatResume(call *core.Call) error {
	if s == nil || call == nil || len(call.Args) == 0 {
		return nil
	}
	targetID, ok := call.Args[0].(string)
	if !ok || strings.TrimSpace(targetID) == "" {
		return nil
	}
	return s.claimPending(targetID)
}

func (s *SessionExtension) onAfterChatResume(call *core.Call) error {
	if s == nil || call == nil {
		return nil
	}
	if call.Err != nil {
		s.rollbackPending()
	}
	return nil
}

func (s *SessionExtension) onChatStart(_ *core.Call) error {
	if s == nil || s.Store == nil {
		return nil
	}
	return s.Claim(s.Store.ID())
}

func (s *SessionExtension) onChatEnd(_ *core.Call) error {
	if s == nil {
		return nil
	}
	s.closeActiveListener()
	return nil
}

func (s *SessionExtension) onChatOld(call *core.Call) error {
	if call == nil || call.Err != nil {
		return nil
	}
	ids, ok := call.Result.([]string)
	if !ok || len(ids) == 0 {
		return nil
	}
	active, err := s.ActiveSessions()
	if err != nil {
		return err
	}
	if len(active) == 0 {
		return nil
	}
	activeSet := make(map[string]struct{}, len(active))
	for _, id := range active {
		activeSet[id] = struct{}{}
	}
	filtered := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, running := activeSet[id]; running {
			continue
		}
		filtered = append(filtered, id)
	}
	call.SetResult(filtered)
	return nil
}

func (s *SessionExtension) onInputAsking(call *core.Call) error {
	if call == nil {
		return nil
	}
	if !s.Local() || core.IsRemoteSession(call.Context) {
		call.Result = false
	}
	return nil
}

func (s *SessionExtension) wrapKernelSession(_ *core.Call, next func() error) error {
	defer s.Close()
	return next()
}

func (s *SessionExtension) runSessionsCommand(_ context.Context, _ string) (int, error) {
	ids, err := s.ActiveSessions()
	if err != nil {
		return 1, err
	}
	u := core.ResolveUI(s.UI)
	if len(ids) == 0 {
		u.Write("Keine laufenden Sessions\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}
	for _, id := range ids {
		u.Write(id+"\n", core.WriteOptions{})
	}
	return 0, nil
}

func (s *SessionExtension) sessionsCommand() core.Command {
	return core.Command{
		Name:        "sessions",
		Description: "Listet alle aktuell erreichbaren laufenden Session-IDs auf",
		Run:         s.runSessionsCommand,
	}
}

// RegisterHooks registriert alle Lifecycle-, IPC-, Resume-, Cleanup- und Asking-Hooks der SessionExtension.
func (s *SessionExtension) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.Before(core.HookKernelRun, -50, s.onBeforeKernelRun)
	hooks.After(core.HookKernelStart, 0, s.onKernelStart)
	hooks.Before(core.HookChatResume, -50, s.onBeforeChatResume)
	hooks.After(core.HookChatResume, 50, s.onAfterChatResume)
	hooks.After(core.HookChatStart, 0, s.onChatStart)
	hooks.After(core.HookChatEnd, 0, s.onChatEnd)
	hooks.After(core.HookChatOld, 0, s.onChatOld)
	hooks.After(core.HookInputAsking, 100, s.onInputAsking)
	hooks.Wrap(core.HookKernelSession, 0, s.wrapKernelSession)
}

// RegisterCommands registriert /sessions in cmds.
func (s *SessionExtension) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(s.sessionsCommand())
}

// Register registriert Hooks und Commands der SessionExtension.
func (s *SessionExtension) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	s.RegisterHooks(hooks)
	s.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte session-Plugin für die PluginRegistry.
func (s *SessionExtension) Plugin() core.Plugin {
	return core.Plugin{
		Name: "session",
		Meta: core.PluginMeta{
			Description: "Unix-Domain-Socket-Sessions, IPC-Weiterleitung (--session), Claim-Lock und /sessions",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.Before(core.HookKernelRun, -50, s.onBeforeKernelRun)
			reg.After(core.HookKernelStart, 0, s.onKernelStart)
			reg.Before(core.HookChatResume, -50, s.onBeforeChatResume)
			reg.After(core.HookChatResume, 50, s.onAfterChatResume)
			reg.After(core.HookChatStart, 0, s.onChatStart)
			reg.After(core.HookChatEnd, 0, s.onChatEnd)
			reg.After(core.HookChatOld, 0, s.onChatOld)
			reg.After(core.HookInputAsking, 100, s.onInputAsking)
			reg.Wrap(core.HookKernelSession, 0, s.wrapKernelSession)
			reg.RegisterCommand(s.sessionsCommand())
		},
	}
}
