package chat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/llm"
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
