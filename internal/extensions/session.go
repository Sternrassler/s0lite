package extensions

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// MaxIPCMessageBytes begrenzt die maximale Zeilengröße einer JSON-Line-IPC-Nachricht.
	MaxIPCMessageBytes = 1 << 20

	sessionProbeTimeout   = 300 * time.Millisecond
	sessionDialTimeout    = 2 * time.Second
	sessionIPCReadTimeout = 5 * time.Second
)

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

// SessionMessage beschreibt eine eingehende JSON-Line-IPC-Nachricht.
type SessionMessage struct {
	Type string   `json:"type"`
	Argv []string `json:"argv,omitempty"`
	Text string   `json:"text,omitempty"`
}

// SessionResponse beschreibt die JSON-Line-IPC-Antwort des Socket-Servers.
type SessionResponse struct {
	OK     bool   `json:"ok"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
	Code   int    `json:"code"`
}

func resolveHomePath(home string) string {
	clean := filepath.Clean(home)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

// isValidSessionChatID prüft strikt auf sichere Chat-IDs ohne Pfadbestandteile.
func isValidSessionChatID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 64 {
		return false
	}
	if strings.TrimSpace(id) != id {
		return false
	}
	if strings.ContainsAny(id, `/\:`+"\x00") || filepath.Base(id) != id {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// SessionSocketDir liefert /tmp/s0lite-<euid>-<sha256(resolvedHome)[:12]>.
func SessionSocketDir() string {
	resolved := resolveHomePath(core.Home())
	sum := sha256.Sum256([]byte(resolved))
	hash := hex.EncodeToString(sum[:])[:12]
	return filepath.Join("/tmp", fmt.Sprintf("s0lite-%d-%s", os.Geteuid(), hash))
}

// SessionSocketPath validiert chatID strikt und liefert den vollständigen Socket-Pfad.
func SessionSocketPath(chatID string) (string, error) {
	if !isValidSessionChatID(chatID) {
		return "", fmt.Errorf("ungültige Chat-ID %q", chatID)
	}
	return filepath.Join(SessionSocketDir(), chatID+".sock"), nil
}

func verifyOwnerAndPerms(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("unsicherer Symlink %q abgelehnt", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fmt.Errorf("Dateisystem-Metadaten für %q nicht verfügbar", path)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("unsicherer Eigentümer für %q (UID %d != %d)", path, st.Uid, os.Geteuid())
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("unsichere Berechtigungen %04o für %q", info.Mode().Perm(), path)
	}
	return nil
}

func verifySafeSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if err := verifyOwnerAndPerms(dir, info); err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("Socket-Pfad %q ist kein Verzeichnis", dir)
	}
	return nil
}

func ensureSafeSocketDir(dir string) error {
	if _, err := os.Lstat(dir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return mkErr
		}
		// Nach Neuanlage explizit auf 0700 setzen (unabhängig von umask),
		// jedoch nur nach Symlink-/Eigentümerprüfung via verifySafeSocketDir.
		if info, statErr := os.Lstat(dir); statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil && st.Uid == uint32(os.Geteuid()) {
				_ = os.Chmod(dir, 0o700)
			}
		}
	}
	return verifySafeSocketDir(dir)
}

func verifySafeSocketFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := verifyOwnerAndPerms(path, info); err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("Pfad %q ist kein Unix-Socket", path)
	}
	return nil
}

func safeRemoveSocket(dir, path string) error {
	if err := verifySafeSocketDir(dir); err != nil {
		return err
	}
	if err := verifySafeSocketFile(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func readLimitedLine(r io.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxIPCMessageBytes
	}
	lr := io.LimitReader(r, int64(maxBytes)+1)
	br := bufio.NewReaderSize(lr, min(maxBytes, 64*1024))
	var line []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 {
			line = append(line, frag...)
			if len(line) > maxBytes {
				return nil, fmt.Errorf("IPC-Nachricht überschreitet Limit von %d Bytes", maxBytes)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return line, nil
			}
			return nil, err
		}
		if !isPrefix {
			return line, nil
		}
	}
}

// SessionExtension verwaltet lokale Unix-Domain-Socket-Sessions, exklusives Claim/Resume-Locking,
// S0LITE/S0LITE_SESSION-Environment, JSON-Line-IPC über "session.receive", /sessions und
// Cleanup-Schutz laufender Sessions über "chat.old".
type SessionExtension struct {
	Config         *core.Config
	Hooks          *core.HookRegistry
	Commands       *core.CommandRegistry
	Kernel         *core.Kernel
	Store          *chat.Store
	Input          *InputExtension
	UI             *core.UI
	DisableForward bool

	mu          sync.Mutex
	execMu      sync.Mutex
	chatID      string
	sockPath    string
	listener    net.Listener
	acceptWG    sync.WaitGroup
	connWG      sync.WaitGroup
	pendingID   string
	pendingPath string
	pendingLn   net.Listener

	envSaved       bool
	hadOrigSession bool
	origSession    string
	hadOrigBin     bool
	origBin        string

	remoteDepth atomic.Int32
}

// NewSessionExtension erzeugt eine konfigurierte SessionExtension.
func NewSessionExtension(
	cfg *core.Config,
	hooks *core.HookRegistry,
	cmds *core.CommandRegistry,
	kernel *core.Kernel,
	store *chat.Store,
	inp *InputExtension,
	ui *core.UI,
) *SessionExtension {
	if hooks == nil {
		hooks = core.Hooks
	}
	if cmds == nil {
		cmds = core.Commands
	}
	if ui == nil {
		ui = core.DefaultUI
	}
	return &SessionExtension{
		Config:   cfg,
		Hooks:    hooks,
		Commands: cmds,
		Kernel:   kernel,
		Store:    store,
		Input:    inp,
		UI:       ui,
	}
}

func (s *SessionExtension) hooks() *core.HookRegistry {
	if s != nil && s.Hooks != nil {
		return s.Hooks
	}
	return core.Hooks
}

func (s *SessionExtension) commands() *core.CommandRegistry {
	if s != nil && s.Commands != nil {
		return s.Commands
	}
	if s != nil && s.Kernel != nil && s.Kernel.Commands != nil {
		return s.Kernel.Commands
	}
	return core.Commands
}

func (s *SessionExtension) ui() *core.UI {
	if s != nil && s.UI != nil {
		return s.UI
	}
	return core.DefaultUI
}

// Local meldet true, solange kein externer IPC-Befehl über den Session-Socket ausgeführt wird.
func (s *SessionExtension) Local() bool {
	if s == nil {
		return true
	}
	return s.remoteDepth.Load() == 0
}

// ChatID liefert die aktuell an den Session-Socket gebundene Chat-ID.
func (s *SessionExtension) ChatID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chatID
}

// SocketPath liefert den Pfad des aktuell gebundenen Session-Sockets.
func (s *SessionExtension) SocketPath() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sockPath
}

func (s *SessionExtension) isOwnSocket(chatID, sockPath string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil && s.chatID == chatID && s.sockPath == sockPath {
		return true
	}
	if s.pendingLn != nil && s.pendingID == chatID && s.pendingPath == sockPath {
		return true
	}
	return false
}

func (s *SessionExtension) setSessionEnv(chatID string) {
	if s == nil || !isValidSessionChatID(chatID) {
		return
	}
	s.mu.Lock()
	if !s.envSaved {
		s.origSession, s.hadOrigSession = os.LookupEnv("S0LITE_SESSION")
		s.origBin, s.hadOrigBin = os.LookupEnv("S0LITE")
		s.envSaved = true
	}
	s.mu.Unlock()

	_ = os.Setenv("S0LITE_SESSION", chatID)
	_ = os.Setenv("S0LITE", core.CommandPath())
}

func (s *SessionExtension) restoreSessionEnv() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.envSaved {
		s.mu.Unlock()
		return
	}
	hadSession := s.hadOrigSession
	origSession := s.origSession
	hadBin := s.hadOrigBin
	origBin := s.origBin
	s.envSaved = false
	s.mu.Unlock()

	if hadSession {
		_ = os.Setenv("S0LITE_SESSION", origSession)
	} else {
		_ = os.Unsetenv("S0LITE_SESSION")
	}
	if hadBin {
		_ = os.Setenv("S0LITE", origBin)
	} else {
		_ = os.Unsetenv("S0LITE")
	}
}

func (s *SessionExtension) bindSocket(chatID string) (net.Listener, string, error) {
	if !isValidSessionChatID(chatID) {
		return nil, "", fmt.Errorf("ungültige Chat-ID %q", chatID)
	}
	dir := SessionSocketDir()
	if err := ensureSafeSocketDir(dir); err != nil {
		return nil, "", err
	}
	sockPath := filepath.Join(dir, chatID+".sock")
	lockPath := filepath.Join(dir, ".lock")

	var ln net.Listener
	err := core.Locked(lockPath, func() error {
		if err := verifySafeSocketDir(dir); err != nil {
			return err
		}
		if _, statErr := os.Lstat(sockPath); statErr == nil {
			if err := verifySafeSocketFile(sockPath); err != nil {
				return err
			}
			if conn, dialErr := net.DialTimeout("unix", sockPath, sessionProbeTimeout); dialErr == nil {
				_ = conn.Close()
				return fmt.Errorf("Chat %q ist bereits in einer anderen Session aktiv", chatID)
			}
			if err := safeRemoveSocket(dir, sockPath); err != nil {
				return err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}

		created, listenErr := net.Listen("unix", sockPath)
		if listenErr != nil {
			return listenErr
		}
		if ul, ok := created.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		if chmodErr := os.Chmod(sockPath, 0o600); chmodErr != nil {
			_ = created.Close()
			_ = os.Remove(sockPath)
			return chmodErr
		}
		if verifyErr := verifySafeSocketFile(sockPath); verifyErr != nil {
			_ = created.Close()
			_ = os.Remove(sockPath)
			return verifyErr
		}
		ln = created
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return ln, sockPath, nil
}

func (s *SessionExtension) startAcceptLoop(ln net.Listener) {
	s.acceptWG.Add(1)
	go func() {
		defer s.acceptWG.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.connWG.Add(1)
			go func(c net.Conn) {
				defer s.connWG.Done()
				s.handleConn(c)
			}(conn)
		}
	}()
}

// Claim bindet den Session-Socket exklusiv für chatID unter core.Locked(),
// weist in anderen Sessions aktive Chats ab und bereinigt verwaiste Sockets sicher.
func (s *SessionExtension) Claim(chatID string) error {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(chatID)
	if !isValidSessionChatID(trimmed) {
		return fmt.Errorf("ungültige Chat-ID %q", chatID)
	}

	s.mu.Lock()
	if s.listener != nil && s.chatID == trimmed {
		s.mu.Unlock()
		s.setSessionEnv(trimmed)
		return nil
	}
	if s.pendingLn != nil && s.pendingID == trimmed {
		oldLn := s.listener
		oldPath := s.sockPath
		ln := s.pendingLn
		sockPath := s.pendingPath
		s.listener = ln
		s.sockPath = sockPath
		s.chatID = trimmed
		s.pendingLn = nil
		s.pendingPath = ""
		s.pendingID = ""
		s.mu.Unlock()

		if oldLn != nil {
			_ = oldLn.Close()
			if oldPath != "" {
				_ = safeRemoveSocket(filepath.Dir(oldPath), oldPath)
			}
		}
		s.startAcceptLoop(ln)
		s.setSessionEnv(trimmed)
		return nil
	}
	s.mu.Unlock()

	ln, sockPath, err := s.bindSocket(trimmed)
	if err != nil {
		return err
	}

	s.mu.Lock()
	oldLn := s.listener
	oldPath := s.sockPath
	s.listener = ln
	s.sockPath = sockPath
	s.chatID = trimmed
	s.mu.Unlock()

	if oldLn != nil {
		_ = oldLn.Close()
		if oldPath != "" {
			_ = safeRemoveSocket(filepath.Dir(oldPath), oldPath)
		}
	}
	s.startAcceptLoop(ln)
	s.setSessionEnv(trimmed)
	return nil
}

func (s *SessionExtension) claimPending(chatID string) error {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(chatID)
	if !isValidSessionChatID(trimmed) {
		return fmt.Errorf("ungültige Chat-ID %q", chatID)
	}

	s.mu.Lock()
	if s.listener != nil && s.chatID == trimmed {
		s.mu.Unlock()
		return nil
	}
	prevPendingLn := s.pendingLn
	prevPendingPath := s.pendingPath
	s.pendingLn = nil
	s.pendingPath = ""
	s.pendingID = ""
	s.mu.Unlock()

	if prevPendingLn != nil {
		_ = prevPendingLn.Close()
		if prevPendingPath != "" {
			_ = safeRemoveSocket(filepath.Dir(prevPendingPath), prevPendingPath)
		}
	}

	ln, sockPath, err := s.bindSocket(trimmed)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.pendingLn = ln
	s.pendingPath = sockPath
	s.pendingID = trimmed
	s.mu.Unlock()
	return nil
}

func (s *SessionExtension) rollbackPending() {
	if s == nil {
		return
	}
	s.mu.Lock()
	ln := s.pendingLn
	path := s.pendingPath
	s.pendingLn = nil
	s.pendingPath = ""
	s.pendingID = ""
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
		if path != "" {
			_ = safeRemoveSocket(filepath.Dir(path), path)
		}
	}
}

func (s *SessionExtension) closeActiveListener() {
	if s == nil {
		return
	}
	s.mu.Lock()
	ln := s.listener
	path := s.sockPath
	s.listener = nil
	s.sockPath = ""
	s.chatID = ""
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
		if path != "" {
			_ = safeRemoveSocket(filepath.Dir(path), path)
		}
	}
}

// Close schließt den Session-Socket, wartet auf laufende IPC-Verbindungen,
// entfernt den eigenen Socket sicher und stellt die Prozess-Umgebung wieder her.
func (s *SessionExtension) Close() {
	if s == nil {
		return
	}
	s.rollbackPending()
	s.closeActiveListener()
	s.acceptWG.Wait()
	s.connWG.Wait()
	s.restoreSessionEnv()
}
