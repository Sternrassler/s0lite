package chat

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/redact"
)

const (
	// IDLength ist die feste Länge generierter Chat-IDs.
	IDLength = 10
	// MaxInputs begrenzt die in inputs.json gespeicherten letzten Nutzereingaben.
	MaxInputs = 10

	idAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
)

// ScrollbackEvent beschreibt einen Eintrag in scrollback.jsonl.
type ScrollbackEvent struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// ChatSummary beschreibt Metadaten eines gespeicherten Chats für /resume.
type ChatSummary struct {
	ID        string
	Created   time.Time
	Updated   time.Time
	Cwd       string
	Title     string
	LastInput string
	Isolated  bool
}

// Store verwaltet den Lebenszyklus und die Persistenz eines Chats unter <HOME>/chats/<id>/.
type Store struct {
	Config   *core.Config
	Hooks    *core.HookRegistry
	Commands *core.CommandRegistry
	UI       *core.UI
	Now      func() time.Time

	// ChooseChatFunc ermöglicht eine interaktive Chat-Auswahl (#7), falls kein Hook gesetzt ist.
	ChooseChatFunc func(ctx context.Context, chats []ChatSummary) (string, error)

	// DisableSecretRedaction deaktiviert die automatische Secret-Redaktion vor der Chat-Persistenz (NFR-B5).
	DisableSecretRedaction bool

	switchMu sync.Mutex
	opMu     sync.Mutex
	mu       sync.RWMutex

	id         string
	isolated   bool
	lockMu     sync.Mutex
	lockFile   *os.File
	persisted  bool
	meta       map[string]any
	messages   []llm.Message
	scrollback []ScrollbackEvent
	inputs     []string

	chatCtx      context.Context
	chatCancel   context.CancelFunc
	workWG       sync.WaitGroup
	ended        bool
	lifecycleGen uint64
}

// NewStore erzeugt einen neuen Chat-Store mit verzögerter Persistierung bis zur ersten validen Nachricht.
func NewStore(cfg *core.Config, hooks *core.HookRegistry, cmds *core.CommandRegistry, ui *core.UI) *Store {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	s := &Store{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		UI:       ui,
		Now:      time.Now,
	}
	s.resetLocked("", false)
	return s
}

// NewIsolatedStore erzeugt einen sofort persistierten, isolierten Chat-Store inklusive lokaler config.json und .env.
func NewIsolatedStore(cfg *core.Config, hooks *core.HookRegistry, cmds *core.CommandRegistry, ui *core.UI) (*Store, error) {
	s := NewStore(cfg, hooks, cmds, ui)
	if err := s.SetIsolated(true); err != nil {
		return nil, err
	}
	return s, nil
}

// GenerateID erzeugt eine zufällige 10-stellige ID aus [a-z0-9] ohne Modulo-Verzerrung (Rejection-Sampling).
func GenerateID() (string, error) {
	const limit = (256 / len(idAlphabet)) * len(idAlphabet)
	out := make([]byte, IDLength)
	buf := make([]byte, IDLength*2)
	pos := 0
	for pos < IDLength {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("Chat-ID erzeugen: %w", err)
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out[pos] = idAlphabet[int(b)%len(idAlphabet)]
			pos++
			if pos == IDLength {
				break
			}
		}
	}
	return string(out), nil
}

func mustGenerateID() string {
	id, err := GenerateID()
	if err == nil {
		return id
	}
	return fmt.Sprintf("%010x", time.Now().UnixNano())[:IDLength]
}

// Age formatiert eine Zeitdauer in den 2 größten Einheiten
// (y mo, mo w, w d, d h, h m, m s oder s).
func Age(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int64(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}

	type unit struct {
		name string
		secs int64
	}
	units := []unit{
		{name: "y", secs: 365 * 86400},
		{name: "mo", secs: 30 * 86400},
		{name: "w", secs: 7 * 86400},
		{name: "d", secs: 86400},
		{name: "h", secs: 3600},
		{name: "m", secs: 60},
		{name: "s", secs: 1},
	}

	for i := 0; i < len(units)-1; i++ {
		if secs >= units[i].secs {
			major := secs / units[i].secs
			minor := (secs % units[i].secs) / units[i+1].secs
			if units[i].name == "y" && minor >= 12 {
				minor = 11
			}
			if units[i].name == "mo" && major >= 12 {
				major = 11
				minor = (secs - 11*units[i].secs) / units[i+1].secs
			}
			return fmt.Sprintf("%d%s %d%s", major, units[i].name, minor, units[i+1].name)
		}
	}
	return fmt.Sprintf("%ds", secs)
}

func isValidChatID(id string) bool {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return false
	}
	if strings.ContainsAny(trimmed, `/\:`+"\x00") || filepath.Base(trimmed) != trimmed {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *Store) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) hooks() *core.HookRegistry {
	if s != nil && s.Hooks != nil {
		return s.Hooks
	}
	return core.Hooks
}

func (s *Store) commands() *core.CommandRegistry {
	if s != nil && s.Commands != nil {
		return s.Commands
	}
	return core.Commands
}

func (s *Store) ui() *core.UI {
	if s != nil && s.UI != nil {
		return s.UI
	}
	return core.DefaultUI
}

func (s *Store) currentCwdLocked() string {
	if s.Config != nil && strings.TrimSpace(s.Config.Cwd) != "" {
		return s.Config.Cwd
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}

func (s *Store) resetLocked(id string, isolated bool) {
	s.releaseActiveLockLocked()
	if id == "" {
		id = mustGenerateID()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.id = id
	s.isolated = isolated
	s.persisted = false
	s.messages = nil
	s.scrollback = nil
	s.inputs = nil
	s.chatCtx = ctx
	s.chatCancel = cancel
	s.ended = false
	s.lifecycleGen++
	s.meta = map[string]any{
		"id":      id,
		"created": s.now().UTC().Format(time.RFC3339Nano),
		"cwd":     s.currentCwdLocked(),
	}
}

// ChatsDir liefert das Basisverzeichnis <HOME>/chats.
func ChatsDir() string {
	return filepath.Join(core.Home(), "chats")
}

// Dir liefert das Verzeichnis des aktuell aktiven Chats (<HOME>/chats/<id>).
func (s *Store) Dir() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return filepath.Join(ChatsDir(), s.id)
}

// ID liefert die aktuelle Chat-ID.
func (s *Store) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.id
}

// Persisted meldet, ob der aktuelle Chat bereits auf Disk gespeichert wurde.
func (s *Store) Persisted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.persisted
}

// Isolated meldet, ob der Chat im isolierten Modus läuft.
func (s *Store) Isolated() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isolated
}

// SetIsolated aktiviert bzw. deaktiviert den isolierten Modus; bei true wird
// der Chat-Ordner samt lokaler config.json (inkl. Marker) und .env sofort angelegt.
func (s *Store) SetIsolated(isolated bool) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	s.isolated = isolated
	s.mu.Unlock()

	if !isolated {
		return nil
	}
	if err := s.ensureIsolatedFiles(); err != nil {
		return err
	}
	if err := s.persistLocked(); err != nil {
		return err
	}
	if s.Config != nil {
		s.Config.LocalDir = s.Dir()
		if err := s.Config.Reload(); err != nil {
			return err
		}
		if err := s.Config.ApplyEnv(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureIsolatedFiles() error {
	dir := s.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !s.acquireActiveLockLocked(dir) {
		return fmt.Errorf("chat-verzeichnis %q ist gesperrt", dir)
	}

	cfgPath := filepath.Join(dir, "config.json")
	cfgData := map[string]any{}
	if raw, err := os.ReadFile(cfgPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &cfgData); err != nil {
			return fmt.Errorf("isolierte config.json ungültig: %w", err)
		}
		if cfgData == nil {
			cfgData = map[string]any{}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfgData["isolated"] = true
	encoded, err := json.MarshalIndent(cfgData, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := atomicWriteFile(cfgPath, encoded, 0o600); err != nil {
		return err
	}

	envPath := filepath.Join(dir, ".env")
	if info, err := os.Stat(envPath); errors.Is(err, os.ErrNotExist) {
		if err := atomicWriteFile(envPath, nil, 0o600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if info.Mode().Perm()&^0o600 != 0 {
		if err := os.Chmod(envPath, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func cloneAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = cloneAny(item)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(val))
		for k, item := range val {
			out[k] = item
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = cloneAny(item)
		}
		return out
	case []string:
		return append([]string(nil), val...)
	default:
		return val
	}
}

// Meta gibt eine tiefe Kopie der aktuellen Chat-Metadaten zurück.
func (s *Store) Meta() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out, _ := cloneAny(s.meta).(map[string]any)
	if out == nil {
		return map[string]any{}
	}
	return out
}

// Title liefert den gesetzten Chat-Titel.
func (s *Store) Title() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, _ := s.meta["title"].(string)
	return v
}

// Cwd liefert das gespeicherte Arbeitsverzeichnis des Chats.
func (s *Store) Cwd() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, _ := s.meta["cwd"].(string)
	return v
}

// Sections liefert eine Kopie der gespeicherten System-Prompt-Section-Checksums.
func (s *Store) Sections() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return extractSectionsMap(s.meta["sections"])
}

func extractSectionsMap(raw any) map[string]string {
	out := make(map[string]string)
	switch v := raw.(type) {
	case map[string]string:
		for k, val := range v {
			out[k] = val
		}
	case map[string]any:
		for k, val := range v {
			if str, ok := val.(string); ok {
				out[k] = str
			}
		}
	}
	return out
}

// Update setzt ein Metadatenfeld oder entfernt es bei val == nil.
// Ist der Chat bereits persistiert, wird meta.json atomar aktualisiert.
func (s *Store) Update(key string, val any) error {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return errors.New("Meta-Schlüssel darf nicht leer sein")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	if s.meta == nil {
		s.meta = make(map[string]any)
	}
	if val == nil {
		delete(s.meta, trimmed)
	} else {
		s.meta[trimmed] = cloneAny(val)
	}
	id := s.id
	persisted := s.persisted
	dir := filepath.Join(ChatsDir(), id)
	metaCopy, _ := cloneAny(s.meta).(map[string]any)
	s.mu.Unlock()

	if !persisted {
		return nil
	}
	if !s.hasActiveLock() {
		return fmt.Errorf("chat %q hat keine aktivsperre", id)
	}
	if s.shouldRedactSecrets() {
		metaCopy = redactMeta(metaCopy)
	}
	return writeMetaFile(filepath.Join(dir, "meta.json"), metaCopy)
}

func writeMetaFile(path string, meta map[string]any) error {
	encoded, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return atomicWriteFile(path, encoded, 0o600)
}

func isValidMessage(msg llm.Message) bool {
	if strings.TrimSpace(msg.Role) == "" {
		return false
	}
	if msg.Role == "tool" || len(msg.ToolCalls) > 0 || msg.ToolCallID != "" {
		return true
	}
	if strings.TrimSpace(msg.Text()) != "" {
		return true
	}
	for _, p := range msg.Parts() {
		if p.ImageURL != nil && strings.TrimSpace(p.ImageURL.URL) != "" {
			return true
		}
	}
	return false
}

// Messages liefert eine tiefe Kopie aller Nachrichten des Chats.
func (s *Store) Messages() []llm.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return llm.CloneMessages(s.messages)
}

// Persist erzwingt die sofortige Persistierung aller im Speicher gehaltenen Chat-Daten.
func (s *Store) Persist() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.persistLocked()
}

func (s *Store) persistLocked() error {
	s.mu.RLock()
	already := s.persisted
	dir := filepath.Join(ChatsDir(), s.id)
	metaCopy, _ := cloneAny(s.meta).(map[string]any)
	msgs := llm.CloneMessages(s.messages)
	sb := append([]ScrollbackEvent(nil), s.scrollback...)
	inputs := append([]string(nil), s.inputs...)
	s.mu.RUnlock()

	if already {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if !s.acquireActiveLockLocked(dir) {
		return fmt.Errorf("chat-verzeichnis %q ist gesperrt", dir)
	}
	if s.shouldRedactSecrets() {
		metaCopy = redactMeta(metaCopy)
		msgs = redactMessages(msgs)
		sb = redactScrollback(sb)
		inputs = redactInputs(inputs)
	}
	if err := writeMetaFile(filepath.Join(dir, "meta.json"), metaCopy); err != nil {
		return err
	}
	if err := writeJSONLMessages(filepath.Join(dir, "messages.jsonl"), msgs); err != nil {
		return err
	}
	if err := writeJSONLScrollback(filepath.Join(dir, "scrollback.jsonl"), sb); err != nil {
		return err
	}
	if err := writeInputsFile(filepath.Join(dir, "inputs.json"), inputs); err != nil {
		return err
	}

	s.mu.Lock()
	s.persisted = true
	s.mu.Unlock()
	return nil
}

// AppendMessage hängt Nachrichten an den Chat an und persistiert bei der ersten validen Nachricht.
func (s *Store) AppendMessage(msgs ...llm.Message) error {
	if len(msgs) == 0 {
		return nil
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	cloned := llm.CloneMessages(msgs)

	s.mu.RLock()
	wasPersisted := s.persisted
	s.mu.RUnlock()

	if !wasPersisted {
		hasValid := false
		for _, m := range cloned {
			if isValidMessage(m) {
				hasValid = true
				break
			}
		}
		s.mu.Lock()
		s.messages = append(s.messages, cloned...)
		s.mu.Unlock()
		if hasValid {
			return s.persistLocked()
		}
		return nil
	}

	s.mu.RLock()
	id := s.id
	persisted := s.persisted
	dir := filepath.Join(ChatsDir(), id)
	s.mu.RUnlock()
	if persisted && !s.hasActiveLock() {
		return fmt.Errorf("chat %q hat keine aktivsperre", id)
	}

	toPersist := cloned
	if s.shouldRedactSecrets() {
		toPersist = redactMessages(cloned)
	}
	if err := appendJSONLMessages(filepath.Join(dir, "messages.jsonl"), toPersist); err != nil {
		return err
	}
	s.mu.Lock()
	s.messages = append(s.messages, cloned...)
	s.mu.Unlock()
	return nil
}

// Restart archiviert eine vorhandene messages.jsonl als messages.<n>.jsonl
// und ersetzt messages.jsonl atomar durch msgs.
func (s *Store) Restart(msgs []llm.Message) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.RLock()
	id := s.id
	wasPersisted := s.persisted
	dir := filepath.Join(ChatsDir(), id)
	s.mu.RUnlock()

	if !wasPersisted {
		if err := s.persistLocked(); err != nil {
			return err
		}
	} else if !s.hasActiveLock() {
		return fmt.Errorf("chat %q hat keine aktivsperre", id)
	}

	toPersist := msgs
	if s.shouldRedactSecrets() {
		toPersist = redactMessages(msgs)
	}
	encoded, err := encodeJSONLMessages(toPersist)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	msgPath := filepath.Join(dir, "messages.jsonl")
	tmp, err := os.CreateTemp(dir, ".tmp-messages-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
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

	var archivePath string
	if _, statErr := os.Stat(msgPath); statErr == nil {
		for n := 1; ; n++ {
			cand := filepath.Join(dir, fmt.Sprintf("messages.%d.jsonl", n))
			linkErr := linkFileFunc(msgPath, cand)
			if linkErr == nil {
				archivePath = cand
				break
			}
			if errors.Is(linkErr, os.ErrExist) {
				continue
			}
			// Fallback falls das Dateisystem keine Hardlinks unterstützt:
			// exklusive Kopie nach cand, damit messages.jsonl zu keinem Zeitpunkt fehlt.
			copyErr := copyFileExclusive(msgPath, cand, 0o600)
			if copyErr == nil {
				archivePath = cand
				break
			}
			if errors.Is(copyErr, os.ErrExist) {
				continue
			}
			return fmt.Errorf("messages.jsonl archivieren: %w", copyErr)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}

	if err := os.Rename(tmpPath, msgPath); err != nil {
		if archivePath != "" {
			_ = os.Remove(archivePath)
		}
		return err
	}
	cleanupTmp = false

	s.mu.Lock()
	s.messages = llm.CloneMessages(msgs)
	s.mu.Unlock()
	return nil
}

// Scrollback gibt eine Kopie aller aufgezeichneten Scrollback-Events zurück.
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
	dir := filepath.Join(ChatsDir(), id)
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
	dir := filepath.Join(ChatsDir(), id)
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
	return atomicWriteFile(path, encoded, 0o600)
}

// Start startet einen chat-lebenslangen Hintergrund-Task, der bei End() abgebrochen und abgewartet wird.
func (s *Store) Start(work func(ctx context.Context)) {
	if s == nil || work == nil {
		return
	}
	s.mu.Lock()
	if s.ended || s.chatCtx == nil {
		if s.persisted && !s.acquireActiveLockLocked(filepath.Join(ChatsDir(), s.id)) {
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
	if hooks := s.hooks(); hooks != nil {
		_, _ = hooks.Invoke("chat.end", nil, s)
	}
}

func (s *Store) restoreChatLifecycle() bool {
	reopened := false
	s.mu.Lock()
	if s.ended || s.chatCtx == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.chatCtx = ctx
		s.chatCancel = cancel
		if s.persisted && !s.acquireActiveLockLocked(filepath.Join(ChatsDir(), s.id)) {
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
		if hooks := s.hooks(); hooks != nil {
			_, _ = hooks.Invoke("chat.start", nil, s)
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
	s.ui().Write("Resume: "+cmd+"\n", core.WriteOptions{Color: "muted"})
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

		if wasIsolated {
			if err := s.ensureIsolatedFiles(); err != nil {
				s.opMu.Unlock()
				return err
			}
			if err := s.persistLocked(); err != nil {
				s.opMu.Unlock()
				return err
			}
			if s.Config != nil {
				s.Config.LocalDir = s.Dir()
				if err := s.Config.Reload(); err != nil {
					s.opMu.Unlock()
					return err
				}
				if err := s.Config.ApplyEnv(); err != nil {
					s.opMu.Unlock()
					return err
				}
			}
		} else if s.Config != nil && s.Config.LocalDir != "" {
			s.Config.LocalDir = ""
			_ = s.Config.Reload()
			_ = s.Config.ApplyEnv()
		}
		s.opMu.Unlock()

		if hooks := s.hooks(); hooks != nil {
			_, _ = hooks.Invoke("chat.new", nil, s)
			_, _ = hooks.Invoke("chat.start", nil, s)
		}
		s.ui().Clear()
		return nil
	}

	if hooks := s.hooks(); hooks != nil {
		_, err := hooks.InvokeContext(ctx, "chat.change", func(callCtx context.Context, _ *core.Call) (any, error) {
			return nil, clearBody(callCtx)
		}, "clear", "", s)
		return err
	}
	return clearBody(ctx)
}

// Redraw leert die Anzeige und gibt den gespeicherten Scrollback bereinigt erneut aus (/redraw).
func (s *Store) Redraw() {
	ui := s.ui()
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
	hooks := s.hooks()
	if hooks == nil {
		return nil
	}
	res, err := hooks.InvokeContext(ctx, "agent.ready", func(_ context.Context, _ *core.Call) (any, error) {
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
	hooks := s.hooks()
	if hooks == nil {
		return func() {}, nil
	}

	lockRes, lockErr := hooks.InvokeContext(ctx, "agent.acquire_idle", func(_ context.Context, _ *core.Call) (any, error) {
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
	base := ChatsDir()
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
		if raw, err := os.ReadFile(metaPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err == nil && m != nil {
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
		}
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

	resumeBody := func(callCtx context.Context) error {
		if err := s.checkReady(callCtx); err != nil {
			return err
		}

		targetDir := filepath.Join(ChatsDir(), trimmed)
		metaPath := filepath.Join(targetDir, "meta.json")
		msgPath := filepath.Join(targetDir, "messages.jsonl")
		if _, err := os.Stat(targetDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("Chat %q nicht gefunden", trimmed)
			}
			return fmt.Errorf("Chat %q nicht lesbar: %w", trimmed, err)
		}
		_, metaErr := os.Stat(metaPath)
		_, msgErr := os.Stat(msgPath)
		if metaErr != nil && msgErr != nil {
			return fmt.Errorf("Chat %q enthält keine gespeicherten Daten", trimmed)
		}

		loadAndSwitch := func(switchCtx context.Context) error {
			targetLock, ok := acquireActiveLockFile(targetDir)
			if !ok {
				return fmt.Errorf("chat %q ist gesperrt", trimmed)
			}
			defer func() {
				if targetLock != nil {
					_ = syscall.Flock(int(targetLock.Fd()), syscall.LOCK_UN)
					_ = targetLock.Close()
				}
			}()

			if _, err := os.Stat(targetDir); err != nil {
				return fmt.Errorf("Chat %q nicht gefunden", trimmed)
			}
			_, metaErr = os.Stat(metaPath)
			_, msgErr = os.Stat(msgPath)
			if metaErr != nil && msgErr != nil {
				return fmt.Errorf("Chat %q enthält keine gespeicherten Daten", trimmed)
			}

			meta := map[string]any{
				"id": trimmed,
			}
			if metaErr == nil {
				raw, err := os.ReadFile(metaPath)
				if err != nil {
					return err
				}
				if len(bytes.TrimSpace(raw)) > 0 {
					var parsed map[string]any
					if err := json.Unmarshal(raw, &parsed); err != nil {
						return fmt.Errorf("meta.json von Chat %q ungültig: %w", trimmed, err)
					}
					if parsed != nil {
						meta = parsed
					}
				}
			}
			meta["id"] = trimmed

			msgs, err := readJSONLMessages(msgPath)
			if err != nil {
				return err
			}
			sb, err := readJSONLScrollback(filepath.Join(targetDir, "scrollback.jsonl"))
			if err != nil {
				return err
			}
			inputs, err := readInputsFile(filepath.Join(targetDir, "inputs.json"))
			if err != nil {
				return err
			}
			lockStat, lockStatErr := targetLock.Stat()
			pathStat, pathStatErr := os.Stat(filepath.Join(targetDir, ".active.lock"))
			if lockStatErr != nil || pathStatErr != nil || !os.SameFile(lockStat, pathStat) {
				return fmt.Errorf("Chat %q wird gerade bereinigt", trimmed)
			}
			_, metaAfterErr := os.Stat(metaPath)
			_, msgAfterErr := os.Stat(msgPath)
			if metaAfterErr != nil && msgAfterErr != nil {
				return fmt.Errorf("Chat %q wurde während des Ladens gelöscht", trimmed)
			}

			isolated := false
			if rawCfg, err := os.ReadFile(filepath.Join(targetDir, "config.json")); err == nil && len(bytes.TrimSpace(rawCfg)) > 0 {
				var cfgMap map[string]any
				if err := json.Unmarshal(rawCfg, &cfgMap); err == nil {
					if iso, ok := cfgMap["isolated"].(bool); ok && iso {
						isolated = true
					}
				}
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

			s.opMu.Lock()
			lockStatAfter, lockStatAfterErr := targetLock.Stat()
			pathStatAfter, pathStatAfterErr := os.Stat(filepath.Join(targetDir, ".active.lock"))
			_, metaPostErr := os.Stat(metaPath)
			_, msgPostErr := os.Stat(msgPath)
			if lockStatAfterErr != nil || pathStatAfterErr != nil || !os.SameFile(lockStatAfter, pathStatAfter) || (metaPostErr != nil && msgPostErr != nil) {
				s.opMu.Unlock()
				if shouldEmitEnd {
					s.restoreChatLifecycle()
				}
				return fmt.Errorf("Chat %q wurde während des Ladens gelöscht", trimmed)
			}
			s.mu.Lock()
			chatCtx, chatCancel := context.WithCancel(context.Background())
			s.lockMu.Lock()
			prevLock := s.lockFile
			s.lockFile = targetLock
			targetLock = nil
			s.lockMu.Unlock()
			if prevLock != nil {
				_ = syscall.Flock(int(prevLock.Fd()), syscall.LOCK_UN)
				_ = prevLock.Close()
			}
			s.id = trimmed
			s.isolated = isolated
			s.persisted = true
			s.meta = meta
			s.messages = msgs
			s.scrollback = sb
			s.inputs = inputs
			s.chatCtx = chatCtx
			s.chatCancel = chatCancel
			s.ended = false
			s.lifecycleGen++
			s.mu.Unlock()

			if s.Config != nil {
				if isolated {
					s.Config.LocalDir = targetDir
				} else {
					s.Config.LocalDir = ""
				}
				if err := s.Config.Reload(); err != nil {
					s.opMu.Unlock()
					return err
				}
				if err := s.Config.ApplyEnv(); err != nil {
					s.opMu.Unlock()
					return err
				}
			}
			s.opMu.Unlock()

			if hooks := s.hooks(); hooks != nil {
				_, _ = hooks.InvokeContext(switchCtx, "chat.start", nil, s)
			}
			return nil
		}

		if hooks := s.hooks(); hooks != nil {
			_, err := hooks.InvokeContext(callCtx, "chat.resume", func(switchCtx context.Context, _ *core.Call) (any, error) {
				return nil, loadAndSwitch(switchCtx)
			}, trimmed, s)
			return err
		}
		return loadAndSwitch(callCtx)
	}

	if hooks := s.hooks(); hooks != nil {
		_, err := hooks.InvokeContext(ctx, "chat.change", func(callCtx context.Context, _ *core.Call) (any, error) {
			return nil, resumeBody(callCtx)
		}, "resume", trimmed, s)
		return err
	}
	return resumeBody(ctx)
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
		base := ChatsDir()
		entries, err := os.ReadDir(base)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}

		activeID := s.ID()
		cutoff := s.now().AddDate(0, 0, -days)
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

	if hooks := s.hooks(); hooks != nil {
		res, err := hooks.Invoke("chat.old", func(_ *core.Call) (any, error) {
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
