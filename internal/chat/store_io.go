package chat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
)

func (s *Store) Cleanup(days int) (int, error) {
	if days < 0 {
		days = 0
	}
	if days > 36500 {
		days = 36500
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()

	var errs []error
	if entries, readErr := os.ReadDir(ChatsDir()); readErr == nil {
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), ".deleting-") {
				if err := os.RemoveAll(filepath.Join(ChatsDir(), entry.Name())); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}

	oldIDs, err := s.Old(days)
	if err != nil {
		errs = append(errs, err)
		return 0, errors.Join(errs...)
	}

	base := ChatsDir()
	activeID := s.ID()
	deleted := 0

	for _, id := range oldIDs {
		if id == activeID || !isValidChatID(id) {
			continue
		}
		dir := filepath.Join(base, id)
		var preLockModTime time.Time
		if info, statErr := os.Stat(dir); statErr == nil {
			preLockModTime = info.ModTime()
		}
		lockF, ok, lockErr := tryAcquireExclusiveLock(dir)
		if lockErr != nil {
			if !preLockModTime.IsZero() {
				if chtErr := os.Chtimes(dir, preLockModTime, preLockModTime); chtErr != nil {
					errs = append(errs, chtErr)
				}
			}
			errs = append(errs, lockErr)
			continue
		}
		if !ok {
			if !preLockModTime.IsZero() {
				if chtErr := os.Chtimes(dir, preLockModTime, preLockModTime); chtErr != nil {
					errs = append(errs, chtErr)
				}
			}
			continue
		}
		if !isChatStillOld(id, dir, s.now().AddDate(0, 0, -days), preLockModTime) {
			if lockF != nil {
				_ = syscall.Flock(int(lockF.Fd()), syscall.LOCK_UN)
				_ = lockF.Close()
			}
			continue
		}
		trashDir := filepath.Join(base, fmt.Sprintf(".deleting-%x", time.Now().UnixNano()))
		err := os.Rename(dir, trashDir)
		if err == nil {
			err = os.RemoveAll(trashDir)
		} else if errors.Is(err, os.ErrNotExist) {
			err = nil
		} else if !preLockModTime.IsZero() {
			if chtErr := os.Chtimes(dir, preLockModTime, preLockModTime); chtErr != nil {
				errs = append(errs, chtErr)
			}
		}
		if lockF != nil {
			_ = syscall.Flock(int(lockF.Fd()), syscall.LOCK_UN)
			_ = lockF.Close()
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}

	return deleted, errors.Join(errs...)
}

func (s *Store) chooseChat(ctx context.Context, chats []ChatSummary) (string, bool, error) {
	hooks := s.hooks()
	if hooks != nil {
		var aborted bool
		res, err := hooks.InvokeContext(ctx, "chat.choose", func(callCtx context.Context, _ *core.Call) (any, error) {
			if s.ChooseChatFunc != nil {
				return s.ChooseChatFunc(callCtx, chats)
			}
			return "", nil
		}, chats, &aborted)
		if err != nil {
			return "", aborted, err
		}
		if id, ok := res.(string); ok {
			return strings.TrimSpace(id), aborted, nil
		}
		return "", aborted, nil
	} else if s.ChooseChatFunc != nil {
		id, err := s.ChooseChatFunc(ctx, chats)
		return id, false, err
	}
	return "", false, nil
}

func (s *Store) runClearCommand(ctx context.Context, _ string) (int, error) {
	if err := s.ClearContext(ctx); err != nil {
		return 1, err
	}
	return 0, nil
}

func (s *Store) runRedrawCommand(_ context.Context, _ string) (int, error) {
	s.Redraw()
	return 0, nil
}

func (s *Store) runResumeCommand(ctx context.Context, args string) (int, error) {
	ui := s.ui()
	var fields []string
	var fromArgv bool
	if raw, ok := core.CommandArgsFromContext(ctx); ok {
		fields = raw
		fromArgv = true
	} else {
		fields = strings.Fields(args)
	}

	if len(fields) == 0 {
		chats, err := s.ListChats()
		if err != nil {
			return 1, err
		}
		if len(chats) == 0 {
			ui.Write("No saved chats\n", core.WriteOptions{})
			return 0, nil
		}

		chosen, aborted, err := s.chooseChat(ctx, chats)
		if err != nil {
			return 1, err
		}
		if aborted {
			return 0, nil
		}
		if chosen != "" {
			if err := s.Resume(ctx, chosen); err != nil {
				return 1, err
			}
			s.Redraw()
			return 0, nil
		}

		now := s.now()
		maxLabelWidth := ui.Columns() - 26
		if maxLabelWidth < 20 {
			maxLabelWidth = 20
		}
		ui.Write(fmt.Sprintf("%-12s %-12s %s\n", "ID", "Alter", "Titel"), core.WriteOptions{Color: "muted"})
		for _, c := range chats {
			ageStr := Age(now.Sub(c.Updated))
			label := strings.TrimSpace(c.Title)
			if label == "" {
				label = strings.TrimSpace(c.LastInput)
			}
			if label == "" {
				label = c.Cwd
			}
			label = sanitizeSingleLine(label)
			label = ui.Cut(label, maxLabelWidth)
			ui.Write(fmt.Sprintf("%-12s %-12s %s\n", c.ID, ageStr, label), core.WriteOptions{})
		}
		ui.Write("Fortsetzen mit: /resume <id>\n", core.WriteOptions{Color: "muted"})
		return 0, nil
	}

	id := strings.TrimSpace(fields[0])
	if err := s.Resume(ctx, id); err != nil {
		return 1, err
	}
	if len(fields) == 1 {
		if len(s.Scrollback()) > 0 {
			s.Redraw()
		} else {
			ui.Write(fmt.Sprintf("Chat %s fortgesetzt\n", id), core.WriteOptions{})
		}
		return 0, nil
	}

	cmds := s.commands()
	if fromArgv {
		return cmds.RunArgv(ctx, fields[1:])
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(args), fields[0]))
	return cmds.Run(ctx, rest)
}

func (s *Store) onCleanupHook(call *core.Call) error {
	days := 7
	if call != nil && len(call.Args) > 0 {
		switch v := call.Args[0].(type) {
		case int:
			days = v
		case float64:
			days = int(v)
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				days = n
			}
		}
	}
	deleted, err := s.Cleanup(days)
	if err != nil {
		return err
	}
	s.ui().Write(fmt.Sprintf("Chats deleted: %d\n", deleted), core.WriteOptions{})
	if call != nil && call.Extras != nil {
		call.Extras["chats_deleted"] = deleted
	}
	return nil
}

func (s *Store) clearCommand() core.Command {
	return core.Command{
		Name:        "clear",
		Description: "Startet einen neuen leeren Chat",
		Aliases:     []string{"new"},
		Run:         s.runClearCommand,
	}
}

func (s *Store) redrawCommand() core.Command {
	return core.Command{
		Name:        "redraw",
		Description: "Zeichnet den gespeicherten Chat-Verlauf neu",
		Run:         s.runRedrawCommand,
	}
}

func (s *Store) resumeCommand() core.Command {
	return core.Command{
		Name:        "resume",
		Description: "Listet gespeicherte Chats auf oder setzt einen Chat fort (<id> [command])",
		Run:         s.runResumeCommand,
	}
}

// RegisterHooks registriert den Cleanup-Hook auf commands.cleanup.
func (s *Store) RegisterHooks(hooks *core.HookRegistry) {
	if hooks == nil {
		return
	}
	hooks.After("commands.cleanup", 0, s.onCleanupHook)
	hooks.After("kernel.start", 0, s.onKernelStartRetention)
}

// RegisterCommands registriert /clear (/new), /redraw und /resume.
func (s *Store) RegisterCommands(cmds *core.CommandRegistry) {
	if cmds == nil {
		return
	}
	cmds.Register(s.clearCommand())
	cmds.Register(s.redrawCommand())
	cmds.Register(s.resumeCommand())
}

// Register registriert Hooks und Commands des Chat-Stores.
func (s *Store) Register(hooks *core.HookRegistry, cmds *core.CommandRegistry) {
	s.RegisterHooks(hooks)
	s.RegisterCommands(cmds)
}

// Plugin liefert das gebündelte chat-Plugin für die PluginRegistry.
func (s *Store) Plugin() core.Plugin {
	return core.Plugin{
		Name: "chat",
		Meta: core.PluginMeta{
			Description: "Chat-Persistenz, /clear, /redraw, /resume und Cleanup",
		},
		InitWith: func(reg *core.PluginRegistrar) {
			reg.After("commands.cleanup", 0, s.onCleanupHook)
			reg.After("kernel.start", 0, s.onKernelStartRetention)
			reg.RegisterCommand(s.clearCommand())
			reg.RegisterCommand(s.redrawCommand())
			reg.RegisterCommand(s.resumeCommand())
		},
	}
}

func encodeJSONLMessages(msgs []llm.Message) ([]byte, error) {
	var buf bytes.Buffer
	for _, msg := range msgs {
		line, err := json.Marshal(msg)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func writeJSONLMessages(path string, msgs []llm.Message) error {
	data, err := encodeJSONLMessages(msgs)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, data, 0o600)
}

func writeJSONLScrollback(path string, events []ScrollbackEvent) error {
	var buf bytes.Buffer
	for _, ev := range events {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return atomicWriteFile(path, buf.Bytes(), 0o600)
}

func appendJSONLMessages(path string, msgs []llm.Message) error {
	data, err := encodeJSONLMessages(msgs)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

func appendJSONLLine(path string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

func readJSONLMessages(path string) ([]llm.Message, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var msgs []llm.Message
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var msg llm.Message
			if err := json.Unmarshal(trimmed, &msg); err != nil {
				return nil, fmt.Errorf("messages.jsonl parsen: %w", err)
			}
			msgs = append(msgs, msg)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}
	return msgs, nil
}

func readJSONLScrollback(path string) ([]ScrollbackEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var events []ScrollbackEvent
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev ScrollbackEvent
			if err := json.Unmarshal(trimmed, &ev); err != nil {
				return nil, fmt.Errorf("scrollback.jsonl parsen: %w", err)
			}
			events = append(events, ev)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}
	return events, nil
}

func readInputsFile(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var inputs []string
	if err := json.Unmarshal(raw, &inputs); err != nil {
		return nil, err
	}
	if len(inputs) > MaxInputs {
		inputs = inputs[len(inputs)-MaxInputs:]
	}
	return inputs, nil
}

func stripEscapeSequences(s string) string {
	if !strings.ContainsAny(s, "\x1b\xc2") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if i+1 >= len(s) {
				break
			}
			switch s[i+1] {
			case '[':
				j := i + 2
				for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
					j++
				}
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					j++
				}
				i = j
				continue
			case ']', '_', 'P', 'X', '^':
				allowBEL := s[i+1] == ']'
				j := i + 2
				for j < len(s) {
					if allowBEL && s[j] == 0x07 {
						j++
						break
					}
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						j += 2
						break
					}
					if s[j] == 0xc2 && j+1 < len(s) && s[j+1] == 0x9c {
						j += 2
						break
					}
					j++
				}
				i = j
				continue
			default:
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					i = j + 1
				} else {
					i += 2
				}
				continue
			}
		}
		if s[i] == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			i += 2
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func sanitizeDisplayText(s string) string {
	cleaned := stripEscapeSequences(s)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeSingleLine(s string) string {
	cleaned := stripEscapeSequences(s)
	var b strings.Builder
	b.Grow(len(cleaned))
	for _, r := range cleaned {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func quoteCommandPath(path string) string {
	cleaned := sanitizeSingleLine(path)
	if cleaned == "" {
		return "s0lite"
	}
	needsQuote := false
	for _, r := range cleaned {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '-' || r == '_' || r == '+' || r == ':' || r == '@') {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return cleaned
	}
	return "'" + strings.ReplaceAll(cleaned, "'", `'\''`) + "'"
}

var linkFileFunc = os.Link

func copyFileExclusive(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dst)
		}
	}()

	if err := out.Chmod(perm); err != nil {
		_ = out.Close()
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o600
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (s *Store) shouldRedactSecrets() bool {
	if s == nil {
		return true
	}
	if s.DisableSecretRedaction {
		return false
	}
	if s.Config != nil {
		if raw, ok := s.Config.Get("chat", "redact_secrets"); ok {
			switch v := raw.(type) {
			case bool:
				return v
			case string:
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "false", "0", "off", "no":
					return false
				case "true", "1", "on", "yes":
					return true
				}
			}
		}
	}
	return true
}
