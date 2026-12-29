package chat

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
)

func (s *Store) Scrollback() []ScrollbackEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ScrollbackEvent, len(s.scrollback))
	copy(out, s.scrollback)
	return out
}

// AppendScrollback fügt ein Event (kind: "out"|"err"|"in") hinzu.
func (s *Store) AppendScrollback(kind, text string) error {
	switch kind {
	case "out", "err", "in":
	default:
		return fmt.Errorf("ungültiger scrollback kind %q (erwartet out|err|in)", kind)
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	ev := ScrollbackEvent{Kind: kind, Text: text}
	s.mu.Lock()
	id := s.id
	persisted := s.persisted
	dir := filepath.Join(chatsDir(), id)
	s.scrollback = append(s.scrollback, ev)
	s.mu.Unlock()

	if !persisted {
		return nil
	}
	if !s.hasActiveLock() {
		return fmt.Errorf("chat %q hat keine aktivsperre", id)
	}
	if s.shouldRedactSecrets() {
		ev.Text = redact.Text(ev.Text)
	}
	return appendJSONLLine(filepath.Join(dir, "scrollback.jsonl"), ev)
}

// Inputs gibt eine Kopie der letzten maximal 10 Nutzereingaben zurück.
func (s *Store) Inputs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.inputs...)
}

// AddInput fügt eine Nutzereingabe zu inputs.json hinzu (maximal die letzten 10).
func (s *Store) AddInput(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	s.inputs = append(s.inputs, text)
	if len(s.inputs) > MaxInputs {
		s.inputs = append([]string(nil), s.inputs[len(s.inputs)-MaxInputs:]...)
	}
	id := s.id
	persisted := s.persisted
	dir := filepath.Join(chatsDir(), id)
	inputsCopy := append([]string(nil), s.inputs...)
	s.mu.Unlock()

	if !persisted {
		return nil
	}
	if !s.hasActiveLock() {
		return fmt.Errorf("chat %q hat keine aktivsperre", id)
	}
	if s.shouldRedactSecrets() {
		inputsCopy = redactInputs(inputsCopy)
	}
	return writeInputsFile(filepath.Join(dir, "inputs.json"), inputsCopy)
}

func writeInputsFile(path string, inputs []string) error {
	if inputs == nil {
		inputs = []string{}
	}
	encoded, err := json.MarshalIndent(inputs, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return core.AtomicWriteFileFixedMode(path, encoded, 0o600)
}

// Start startet einen chat-lebenslangen Hintergrund-Task, der bei End() abgebrochen und abgewartet wird.
func (s *Store) Start(work func(ctx context.Context)) {
	if s == nil || work == nil {
		return
	}
	s.mu.Lock()
	if s.ended || s.chatCtx == nil {
		if s.persisted && !s.acquireActiveLockLocked(filepath.Join(chatsDir(), s.id)) {
			s.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.chatCtx = ctx
		s.chatCancel = cancel
		s.ended = false
		s.lifecycleGen++
	}
	ctx := s.chatCtx
	s.workWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.workWG.Done()
		work(ctx)
	}()
}

// End beendet alle laufenden chat-lebenslangen Hintergrund-Tasks und löst den Hook chat.end aus.
func (s *Store) End() {
	if s == nil {
		return
	}
	if s.stopWorkers(true) {
		s.emitEndHook()
	}
}

func (s *Store) stopWorkers(releaseLock bool) bool {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return false
	}
	s.ended = true
	gen := s.lifecycleGen
	cancel := s.chatCancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.workWG.Wait()
	if releaseLock {
		s.opMu.Lock()
		s.mu.Lock()
		if s.ended && s.lifecycleGen == gen {
			s.releaseActiveLockLocked()
		}
		s.mu.Unlock()
		s.opMu.Unlock()
	}
	return true
}

func (s *Store) emitEndHook() {
	if hooks := s.Hooks; hooks != nil {
		_, _ = hooks.Invoke(core.HookChatEnd, nil, s)
	}
}

func (s *Store) restoreChatLifecycle() bool {
	reopened := false
	s.mu.Lock()
	if s.ended || s.chatCtx == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.chatCtx = ctx
		s.chatCancel = cancel
		if s.persisted && !s.acquireActiveLockLocked(filepath.Join(chatsDir(), s.id)) {
			s.mu.Unlock()
			return false
		}
		s.ended = false
		s.lifecycleGen++
		reopened = true
	}
	s.mu.Unlock()
	return reopened
}

// Reopen stellt den Chat-Lebenszyklus nach einem vorzeitigen End() (z. B. nach fehlgeschlagenem /reload)
// wieder her und löst den Hook chat.start erneut aus.
func (s *Store) Reopen() {
	if s == nil {
		return
	}
	if s.restoreChatLifecycle() {
		if hooks := s.Hooks; hooks != nil {
			_, _ = hooks.Invoke(core.HookChatStart, nil, s)
		}
	}
}

// Farewell gibt bei einem persistierten Chat den passenden Resume-Befehl über core.CommandPath() aus
// und liefert diesen zurück; bei nicht persistierten Chats bleibt die Ausgabe leer.
func (s *Store) Farewell() string {
	if s == nil || !s.Persisted() {
		return ""
	}
	cmd := fmt.Sprintf("%s resume %s", quoteCommandPath(core.CommandPath()), s.ID())
	core.ResolveUI(s.UI).Write("Resume: "+cmd+"\n", core.WriteOptions{Color: "muted"})
	return cmd
}

// Clear beendet den aktuellen Chat und startet einen neuen leeren Chat (/clear, /new).
func (s *Store) Clear() error {
	return s.ClearContext(context.Background())
}

// ClearContext prüft über "chat.change" die Zulässigkeit des Chat-Wechsels,
// reserviert atomar über agent.ready / agent.acquire_idle, dass der Agent frei ist,
// beendet dann den aktuellen Chat und startet einen neuen leeren Chat (/clear, /new).
func (s *Store) ClearContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	clearBody := func(callCtx context.Context) error {
		// Zuerst Bereitschaft prüfen und laufende chat-lebenslange Hintergrund-Tasks vor
		// dem Reservieren von turnSem beenden, damit ein Hintergrund-Task bei Turn-Start
		// während stopWorkers() nicht mit acquireReady deadlockt.
		if err := s.checkReady(callCtx); err != nil {
			return err
		}
		shouldEmitEnd := s.stopWorkers(false)

		release, err := s.acquireReady(callCtx)
		if err != nil {
			if shouldEmitEnd {
				s.restoreChatLifecycle()
			}
			return err
		}
		defer release()

		if shouldEmitEnd {
			s.emitEndHook()
		}

		s.opMu.Lock()
		s.mu.Lock()
		s.releaseActiveLockLocked()
		wasIsolated := s.isolated
		s.resetLocked("", wasIsolated)
		s.mu.Unlock()

		err = s.finalizeClearPersistenceLocked(wasIsolated)
		s.opMu.Unlock()
		if err != nil {
			return err
		}

		if hooks := s.Hooks; hooks != nil {
			_, _ = hooks.Invoke(core.HookChatNew, nil, s)
			_, _ = hooks.Invoke(core.HookChatStart, nil, s)
		}
		core.ResolveUI(s.UI).Clear()
		return nil
	}

	if hooks := s.Hooks; hooks != nil {
		_, err := hooks.InvokeContext(ctx, core.HookChatChange, func(callCtx context.Context, _ *core.Call) (any, error) {
			return nil, clearBody(callCtx)
		}, "clear", "", s)
		return err
	}
	return clearBody(ctx)
}

func (s *Store) finalizeClearPersistenceLocked(wasIsolated bool) error {
	if wasIsolated {
		if err := s.ensureIsolatedFiles(); err != nil {
			return err
		}
		if err := s.persistLocked(); err != nil {
			return err
		}
		return s.reloadLocalConfigDir(s.Dir())
	}
	if s.Config != nil && s.Config.LocalDir != "" {
		return s.reloadLocalConfigDir("")
	}
	return nil
}

func (s *Store) reloadLocalConfigDir(localDir string) error {
	if s.Config == nil {
		return nil
	}
	s.Config.LocalDir = localDir
	if err := s.Config.Reload(); err != nil {
		return err
	}
	return s.Config.ApplyEnv()
}

// Redraw leert die Anzeige und gibt den gespeicherten Scrollback bereinigt erneut aus (/redraw).
func (s *Store) Redraw() {
	ui := core.ResolveUI(s.UI)
	ui.Clear()
	events := s.Scrollback()
	for _, ev := range events {
		switch ev.Kind {
		case "in":
			text := sanitizeDisplayText(strings.TrimRight(ev.Text, "\n"))
			ui.Write("> "+text+"\n", core.WriteOptions{Color: "highlight"})
		case "err":
			text := sanitizeDisplayText(strings.TrimRight(ev.Text, "\n"))
			if text != "" {
				ui.Fail(errors.New(text))
			}
		default:
			ui.Write(sanitizeDisplayText(ev.Text), core.WriteOptions{Mark: "md"})
		}
	}
}

func (s *Store) checkReady(ctx context.Context) error {
	hooks := s.Hooks
	if hooks == nil {
		return nil
	}
	res, err := hooks.InvokeContext(ctx, core.HookAgentReady, func(_ context.Context, _ *core.Call) (any, error) {
		return true, nil
	})
	if err != nil {
		return err
	}
	if ready, ok := res.(bool); ok && !ready {
		return errors.New("Agent ist aktuell beschäftigt")
	}
	return nil
}

func (s *Store) acquireReady(ctx context.Context) (func(), error) {
	if err := s.checkReady(ctx); err != nil {
		return nil, err
	}
	hooks := s.Hooks
	if hooks == nil {
		return func() {}, nil
	}

	lockRes, lockErr := hooks.InvokeContext(ctx, core.HookAgentAcquireIdle, func(_ context.Context, _ *core.Call) (any, error) {
		return nil, nil
	})
	if lockErr != nil {
		// Bereits gesetzte Reservierung auch im Fehlerfall freigeben,
		// damit turnSem nicht dauerhaft belegt bleibt.
		if release, ok := lockRes.(func()); ok && release != nil {
			release()
		}
		return nil, lockErr
	}
	switch v := lockRes.(type) {
	case func():
		if v != nil {
			return v, nil
		}
	case bool:
		if !v {
			return nil, errors.New("Agent ist aktuell beschäftigt")
		}
	}
	return func() {}, nil
}

// ListChats listet alle gespeicherten Chats absteigend nach Aktualität auf.
func (s *Store) ListChats() ([]ChatSummary, error) {
	base := chatsDir()
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	var list []ChatSummary
	for _, entry := range entries {
		if !entry.IsDir() || !isValidChatID(entry.Name()) {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		summary, ok := readChatSummary(entry.Name(), dir)
		if !ok {
			continue
		}
		list = append(list, summary)
	}

	slices.SortFunc(list, func(a, b ChatSummary) int {
		if c := cmp.Compare(b.Updated.UnixNano(), a.Updated.UnixNano()); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Created.UnixNano(), a.Created.UnixNano()); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return list, nil
}

func readChatSummary(id, dir string) (ChatSummary, bool) {
	metaPath := filepath.Join(dir, "meta.json")
	msgPath := filepath.Join(dir, "messages.jsonl")
	metaInfo, metaErr := os.Stat(metaPath)
	msgInfo, msgErr := os.Stat(msgPath)
	if metaErr != nil && msgErr != nil {
		return ChatSummary{}, false
	}

	sum := ChatSummary{ID: id}
	if metaErr == nil {
		sum.Updated = metaInfo.ModTime()
		applyChatMetaSummary(metaPath, &sum)
	}
	if msgErr == nil && msgInfo.ModTime().After(sum.Updated) {
		sum.Updated = msgInfo.ModTime()
	}
	for _, extra := range []string{"scrollback.jsonl", "inputs.json"} {
		if info, err := os.Stat(filepath.Join(dir, extra)); err == nil && info.ModTime().After(sum.Updated) {
			sum.Updated = info.ModTime()
		}
	}
	if sum.Updated.IsZero() {
		if dirInfo, err := os.Stat(dir); err == nil {
			sum.Updated = dirInfo.ModTime()
		}
	}
	if sum.Created.IsZero() {
		sum.Created = sum.Updated
	}

	if inputs, err := readInputsFile(filepath.Join(dir, "inputs.json")); err == nil && len(inputs) > 0 {
		sum.LastInput = inputs[len(inputs)-1]
	}

	if rawCfg, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil && len(bytes.TrimSpace(rawCfg)) > 0 {
		var cfgMap map[string]any
		if err := json.Unmarshal(rawCfg, &cfgMap); err == nil {
			if iso, ok := cfgMap["isolated"].(bool); ok {
				sum.Isolated = iso
			}
		}
	}

	return sum, true
}

func applyChatMetaSummary(metaPath string, sum *ChatSummary) {
	raw, err := os.ReadFile(metaPath)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return
	}
	if v, ok := m["cwd"].(string); ok {
		sum.Cwd = v
	}
	if v, ok := m["title"].(string); ok {
		sum.Title = v
	}
	if v, ok := m["created"].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			sum.Created = t
		}
	}
}

type loadedResumeData struct {
	meta       map[string]any
	messages   []llm.Message
	scrollback []ScrollbackEvent
	inputs     []string
	isolated   bool
}

func hasStoredChatData(targetDir string) bool {
	_, metaErr := os.Stat(filepath.Join(targetDir, "meta.json"))
	_, msgErr := os.Stat(filepath.Join(targetDir, "messages.jsonl"))
	return metaErr == nil || msgErr == nil
}

func activeLockIntact(targetLock *os.File, targetDir string) bool {
	lockStat, lockStatErr := targetLock.Stat()
	pathStat, pathStatErr := os.Stat(filepath.Join(targetDir, ".active.lock"))
	return lockStatErr == nil && pathStatErr == nil && os.SameFile(lockStat, pathStat)
}

func validateResumeTarget(id, targetDir string) error {
	if _, err := os.Stat(targetDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("Chat %q nicht gefunden", id)
		}
		return fmt.Errorf("Chat %q nicht lesbar: %w", id, err)
	}
	if !hasStoredChatData(targetDir) {
		return fmt.Errorf("Chat %q enthält keine gespeicherten Daten", id)
	}
	return nil
}

func readResumeMeta(id, metaPath string) (map[string]any, error) {
	meta := map[string]any{"id": id}
	if _, err := os.Stat(metaPath); err != nil {
		return meta, nil
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("meta.json von Chat %q ungültig: %w", id, err)
		}
		if parsed != nil {
			meta = parsed
		}
	}
	meta["id"] = id
	return meta, nil
}

func readResumeIsolated(targetDir string) bool {
	rawCfg, err := os.ReadFile(filepath.Join(targetDir, "config.json"))
	if err != nil || len(bytes.TrimSpace(rawCfg)) == 0 {
		return false
	}
	var cfgMap map[string]any
	if err := json.Unmarshal(rawCfg, &cfgMap); err != nil {
		return false
	}
	iso, ok := cfgMap["isolated"].(bool)
	return ok && iso
}

func loadResumeData(targetLock *os.File, id, targetDir string) (loadedResumeData, error) {
	if _, err := os.Stat(targetDir); err != nil {
		return loadedResumeData{}, fmt.Errorf("Chat %q nicht gefunden", id)
	}
	if !hasStoredChatData(targetDir) {
		return loadedResumeData{}, fmt.Errorf("Chat %q enthält keine gespeicherten Daten", id)
	}
	meta, err := readResumeMeta(id, filepath.Join(targetDir, "meta.json"))
	if err != nil {
		return loadedResumeData{}, err
	}
	msgs, err := readJSONLMessages(filepath.Join(targetDir, "messages.jsonl"))
	if err != nil {
		return loadedResumeData{}, err
	}
	sb, err := readJSONLScrollback(filepath.Join(targetDir, "scrollback.jsonl"))
	if err != nil {
		return loadedResumeData{}, err
	}
	inputs, err := readInputsFile(filepath.Join(targetDir, "inputs.json"))
	if err != nil {
		return loadedResumeData{}, err
	}
	if !activeLockIntact(targetLock, targetDir) {
		return loadedResumeData{}, fmt.Errorf("Chat %q wird gerade bereinigt", id)
	}
	if !hasStoredChatData(targetDir) {
		return loadedResumeData{}, fmt.Errorf("Chat %q wurde während des Ladens gelöscht", id)
	}
	return loadedResumeData{
		meta:       meta,
		messages:   msgs,
		scrollback: sb,
		inputs:     inputs,
		isolated:   readResumeIsolated(targetDir),
	}, nil
}

func (s *Store) commitResumedState(targetLock *os.File, id, targetDir string, data loadedResumeData, shouldEmitEnd bool) (adopted bool, err error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	if !activeLockIntact(targetLock, targetDir) || !hasStoredChatData(targetDir) {
		if shouldEmitEnd {
			s.restoreChatLifecycle()
		}
		return false, fmt.Errorf("Chat %q wurde während des Ladens gelöscht", id)
	}

	s.mu.Lock()
	chatCtx, chatCancel := context.WithCancel(context.Background())
	s.lockMu.Lock()
	prevLock := s.lockFile
	s.lockFile = targetLock
	s.lockMu.Unlock()
	if prevLock != nil {
		_ = syscall.Flock(int(prevLock.Fd()), syscall.LOCK_UN)
		_ = prevLock.Close()
	}
	s.id = id
	s.isolated = data.isolated
	s.persisted = true
	s.meta = data.meta
	s.messages = data.messages
	s.scrollback = data.scrollback
	s.inputs = data.inputs
	s.chatCtx = chatCtx
	s.chatCancel = chatCancel
	s.ended = false
	s.lifecycleGen++
	s.mu.Unlock()

	if s.Config != nil {
		if data.isolated {
			s.Config.LocalDir = targetDir
		} else {
			s.Config.LocalDir = ""
		}
		if err := s.Config.Reload(); err != nil {
			return true, err
		}
		if err := s.Config.ApplyEnv(); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (s *Store) loadAndSwitchResume(switchCtx context.Context, id, targetDir string) error {
	targetLock, ok := acquireActiveLockFile(targetDir)
	if !ok {
		return fmt.Errorf("chat %q ist gesperrt", id)
	}
	defer func() {
		if targetLock != nil {
			_ = syscall.Flock(int(targetLock.Fd()), syscall.LOCK_UN)
			_ = targetLock.Close()
		}
	}()

	data, err := loadResumeData(targetLock, id, targetDir)
	if err != nil {
		return err
	}

	shouldEmitEnd := s.stopWorkers(false)

	release, err := s.acquireReady(switchCtx)
	if err != nil {
		if shouldEmitEnd {
			s.restoreChatLifecycle()
		}
		return err
	}
	defer release()

	if shouldEmitEnd {
		s.emitEndHook()
	}

	adopted, err := s.commitResumedState(targetLock, id, targetDir, data, shouldEmitEnd)
	if adopted {
		targetLock = nil
	}
	if err != nil {
		return err
	}

	if hooks := s.Hooks; hooks != nil {
		_, _ = hooks.InvokeContext(switchCtx, core.HookChatStart, nil, s)
	}
	return nil
}

func (s *Store) resumeChatBody(callCtx context.Context, id string) error {
	if err := s.checkReady(callCtx); err != nil {
		return err
	}
	targetDir := filepath.Join(chatsDir(), id)
	if err := validateResumeTarget(id, targetDir); err != nil {
		return err
	}
	if hooks := s.Hooks; hooks != nil {
		_, err := hooks.InvokeContext(callCtx, core.HookChatResume, func(switchCtx context.Context, _ *core.Call) (any, error) {
			return nil, s.loadAndSwitchResume(switchCtx, id, targetDir)
		}, id, s)
		return err
	}
	return s.loadAndSwitchResume(callCtx, id, targetDir)
}

// Resume lädt einen gespeicherten Chat anhand seiner ID und ersetzt den aktuellen Zustand.
func (s *Store) Resume(ctx context.Context, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(id)
	if !isValidChatID(trimmed) {
		return fmt.Errorf("ungültige Chat-ID %q", id)
	}
	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	if hooks := s.Hooks; hooks != nil {
		_, err := hooks.InvokeContext(ctx, core.HookChatChange, func(callCtx context.Context, _ *core.Call) (any, error) {
			return nil, s.resumeChatBody(callCtx, trimmed)
		}, "resume", trimmed, s)
		return err
	}
	return s.resumeChatBody(ctx, trimmed)
}

// Old ermittelt alle gespeicherten inaktiven Chat-IDs älter als days Tage über den Hook "chat.old".
// After-Hooks auf "chat.old" können call.Result ([]string) filtern (z. B. aktive Sessions schützen).
func (s *Store) Old(days int) ([]string, error) {
	if days < 0 {
		days = 0
	} else if days > 36500 {
		days = 36500
	}
	collect := func() ([]string, error) {
		base := chatsDir()
		entries, err := os.ReadDir(base)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}

		activeID := s.ID()
		cutoff := core.Now(s.Now).AddDate(0, 0, -days)
		var oldIDs []string
		for _, entry := range entries {
			if !entry.IsDir() || entry.Name() == activeID || !isValidChatID(entry.Name()) {
				continue
			}
			dir := filepath.Join(base, entry.Name())
			if isChatLocked(dir) {
				continue
			}
			sum, ok := readChatSummary(entry.Name(), dir)
			var lastActive time.Time
			if ok && !sum.Updated.IsZero() {
				lastActive = sum.Updated
			} else if info, err := entry.Info(); err == nil {
				lastActive = info.ModTime()
			}
			if !lastActive.IsZero() && lastActive.Before(cutoff) {
				oldIDs = append(oldIDs, entry.Name())
			}
		}
		return oldIDs, nil
	}

	if hooks := s.Hooks; hooks != nil {
		res, err := hooks.Invoke(core.HookChatOld, func(_ *core.Call) (any, error) {
			return collect()
		}, days)
		if err != nil {
			return nil, err
		}
		ids, _ := res.([]string)
		return ids, nil
	}
	return collect()
}

// Cleanup löscht gespeicherte Chat-Ordner älter als days Tage (niemals den aktuell offenen Chat
// und unter Berücksichtigung des Hooks "chat.old").
