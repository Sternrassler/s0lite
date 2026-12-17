package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
)

const (
	defaultWorkerStartTimeout = 15 * time.Second
	defaultSocketDialTimeout  = 5 * time.Second
)

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	if s == nil || s.w == nil {
		return len(p), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type workerProc struct {
	chatID  string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	done    chan struct{}
	waitErr error

	closeOnce sync.Once
}

func (w *workerProc) closeStdin() {
	if w == nil {
		return
	}
	w.closeOnce.Do(func() {
		if w.stdin != nil {
			_ = w.stdin.Close()
		}
	})
}

// Router vermittelt ACP JSON-RPC-2.0-Nachrichten zwischen Client und isolierten
// Session-Worker-Prozessen über deren Session-Sockets.
type Router struct {
	Config         *core.Config
	UI             *core.UI
	ExecutableFunc func() (string, error)
	StartupTimeout time.Duration

	workersMu sync.Mutex
	workers   map[string]*workerProc
	allProcs  []*workerProc
	errMu     sync.Mutex
}

// NewRouter erzeugt einen konfigurierten ACP-Router.
func NewRouter(cfg *core.Config, ui *core.UI) *Router {
	if ui == nil {
		ui = core.DefaultUI
	}
	return &Router{
		Config:         cfg,
		UI:             ui,
		StartupTimeout: defaultWorkerStartTimeout,
		workers:        make(map[string]*workerProc),
	}
}

func (r *Router) ui() *core.UI {
	if r != nil && r.UI != nil {
		return r.UI
	}
	return core.DefaultUI
}

func (r *Router) startupTimeout() time.Duration {
	if r != nil && r.StartupTimeout > 0 {
		return r.StartupTimeout
	}
	return defaultWorkerStartTimeout
}

func (r *Router) executable() (string, error) {
	if r != nil && r.ExecutableFunc != nil {
		return r.ExecutableFunc()
	}
	return os.Executable()
}

func (r *Router) stderrSyncWriter() io.Writer {
	_, errOut := r.ui().Writers()
	if errOut == nil {
		errOut = os.Stderr
	}
	return &syncWriter{mu: &r.errMu, w: errOut}
}

// BuildWorkerEnv erstellt die Prozessumgebung für Worker aus StartedEnv ohne S0LITE_SESSION.
func BuildWorkerEnv(cfg *core.Config) []string {
	var src map[string]string
	if cfg != nil && len(cfg.StartedEnv) > 0 {
		src = cfg.StartedEnv
	} else {
		src = core.StartedEnv
	}
	keys := make([]string, 0, len(src))
	for k := range src {
		if k == "S0LITE_SESSION" {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+src[k])
	}
	return env
}

func isValidSessionID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 64 {
		return false
	}
	if strings.TrimSpace(id) != id || strings.ContainsAny(id, `/\:`+"\x00") || filepath.Base(id) != id {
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

func (r *Router) resolveWorkerCwd(requested string) (string, error) {
	cwd := strings.TrimSpace(requested)
	if cwd == "" && r.Config != nil && strings.TrimSpace(r.Config.Cwd) != "" {
		cwd = strings.TrimSpace(r.Config.Cwd)
	}
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		cwd = wd
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("cwd nicht erreichbar: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q ist kein Verzeichnis", abs)
	}
	return filepath.Clean(abs), nil
}

func (r *Router) hasWorker(sessionID string) bool {
	r.workersMu.Lock()
	defer r.workersMu.Unlock()
	_, ok := r.workers[sessionID]
	return ok
}

func (r *Router) getWorker(sessionID string) (*workerProc, bool) {
	r.workersMu.Lock()
	defer r.workersMu.Unlock()
	w, ok := r.workers[sessionID]
	return w, ok
}

func (r *Router) removeWorker(sessionID string, w *workerProc) {
	r.workersMu.Lock()
	if cur, ok := r.workers[sessionID]; ok && cur == w {
		delete(r.workers, sessionID)
	}
	r.workersMu.Unlock()
}

func (r *Router) spawnWorker(ctx context.Context, cwd, resumeID string) (*workerProc, error) {
	workDir, err := r.resolveWorkerCwd(cwd)
	if err != nil {
		return nil, err
	}
	exe, err := r.executable()
	if err != nil {
		return nil, fmt.Errorf("Executable ermitteln fehlgeschlagen: %w", err)
	}

	args := []string{"--isolated"}
	if resumeID != "" {
		args = append(args, "resume", resumeID)
	}
	args = append(args, "acp", "worker")

	cmd := exec.Command(exe, args...)
	cmd.Dir = workDir
	cmd.Env = BuildWorkerEnv(r.Config)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}
	errSink := r.stderrSyncWriter()
	cmd.Stderr = errSink

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("Worker-Start fehlgeschlagen: %w", err)
	}

	wp := &workerProc{
		cmd:   cmd,
		stdin: stdinPipe,
		done:  make(chan struct{}),
	}

	type lineRes struct {
		line string
		err  error
	}
	firstLineCh := make(chan lineRes, 1)
	stdoutReader := bufio.NewReader(stdoutPipe)
	go func() {
		defer close(wp.done)
		line, readErr := stdoutReader.ReadString('\n')
		firstLineCh <- lineRes{line: line, err: readErr}
		if readErr == nil {
			_, _ = io.Copy(errSink, stdoutReader)
		}
		wp.waitErr = cmd.Wait()
	}()

	timer := time.NewTimer(r.startupTimeout())
	defer timer.Stop()

	var res lineRes
	select {
	case res = <-firstLineCh:
	case <-ctx.Done():
		wp.closeStdin()
		<-wp.done
		return nil, ctx.Err()
	case <-timer.C:
		wp.closeStdin()
		<-wp.done
		return nil, errors.New("Timeout beim Warten auf Worker-Chat-ID")
	}

	chatID := strings.TrimSpace(res.line)
	if res.err != nil && chatID == "" {
		wp.closeStdin()
		<-wp.done
		if wp.waitErr != nil {
			return nil, fmt.Errorf("Worker beendet ohne Chat-ID: %w", wp.waitErr)
		}
		return nil, fmt.Errorf("Worker lieferte keine Chat-ID: %w", res.err)
	}
	if !isValidSessionID(chatID) {
		wp.closeStdin()
		<-wp.done
		return nil, fmt.Errorf("ungültige Worker-Chat-ID %q", chatID)
	}

	wp.chatID = chatID
	r.workersMu.Lock()
	r.workers[chatID] = wp
	r.allProcs = append(r.allProcs, wp)
	r.workersMu.Unlock()
	return wp, nil
}

func (r *Router) closeAllWorkers() {
	r.workersMu.Lock()
	procs := append([]*workerProc(nil), r.allProcs...)
	r.workers = make(map[string]*workerProc)
	r.allProcs = nil
	r.workersMu.Unlock()

	for _, w := range procs {
		w.closeStdin()
	}
	for _, w := range procs {
		if w != nil && w.done != nil {
			<-w.done
		}
	}
}

func sendRPCError(lw *lineWriter, id json.RawMessage, code int, message string) {
	idCopy := id
	if len(bytes.TrimSpace(idCopy)) == 0 {
		idCopy = json.RawMessage("null")
	}
	_ = lw.writeJSON(rpcResponse{
		JSONRPC: "2.0",
		ID:      idCopy,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	})
}

func handleInitialize(msg rpcMessage, lw *lineWriter) {
	if !msg.hasID() {
		return
	}
	_ = lw.writeJSON(rpcResponse{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result: map[string]any{
			"protocolVersion":   ProtocolVersion,
			"agentCapabilities": map[string]any{
				"loadSession": true,
				"promptCapabilities": map[string]any{
					"image":           false,
					"audio":           false,
					"embeddedContext": true,
				},
			},
			"agentInfo":         map[string]any{
				"name":    "s0lite",
				"title":   "s0lite",
				"version": core.Version,
			},
		},
	})
}

func extractSessionIDFromParams(rawParams json.RawMessage) string {
	if len(bytes.TrimSpace(rawParams)) == 0 {
		return ""
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return ""
	}
	return strings.TrimSpace(p.SessionID)
}

func forwardOverSocket(ctx context.Context, sessionID string, rawLine []byte, msg rpcMessage, lw *lineWriter) error {
	sockPath, err := extensions.SessionSocketPath(sessionID)
	if err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: defaultSocketDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return fmt.Errorf("Worker-Socket %q nicht erreichbar: %w", sessionID, err)
	}
	defer conn.Close()

	doneWatch := make(chan struct{})
	defer close(doneWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-doneWatch:
		}
	}()

	payload := struct {
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message"`
	}{
		Type:    "acp",
		Message: json.RawMessage(bytes.TrimSpace(rawLine)),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if _, err := conn.Write(encoded); err != nil {
		return err
	}

	reader := bufio.NewReader(conn)
	var sawIDResponse bool
	var ipcErr string

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(lineBytes)
		if len(trimmed) > 0 {
			var probe struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Error   *RPCError       `json:"error"`
			}
			if jErr := json.Unmarshal(trimmed, &probe); jErr == nil && probe.JSONRPC != "" {
				_ = lw.writeRawLine(trimmed)
				if len(bytes.TrimSpace(probe.ID)) > 0 && !bytes.Equal(bytes.TrimSpace(probe.ID), []byte("null")) {
					sawIDResponse = true
				}
			} else {
				var sResp extensions.SessionResponse
				if jErr := json.Unmarshal(trimmed, &sResp); jErr == nil && !sResp.OK && sResp.Error != "" {
					ipcErr = sResp.Error
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			if !sawIDResponse && msg.hasID() {
				sendRPCError(lw, msg.ID, -32603, readErr.Error())
				return nil
			}
			return readErr
		}
	}

	if msg.hasID() && !sawIDResponse {
		errText := ipcErr
		if errText == "" {
			errText = "keine JSON-RPC-Antwort vom Worker erhalten"
		}
		sendRPCError(lw, msg.ID, -32603, errText)
	}
	return nil
}

func (r *Router) handleSessionOpen(ctx context.Context, rawLine []byte, msg rpcMessage, lw *lineWriter) {
	var params struct {
		Cwd       string `json:"cwd"`
		SessionID string `json:"sessionId"`
	}
	if len(bytes.TrimSpace(msg.Params)) > 0 {
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			if msg.hasID() {
				sendRPCError(lw, msg.ID, -32602, fmt.Sprintf("ungültige Parameter: %v", err))
			}
			return
		}
	}

	resumeID := ""
	if msg.Method == "session/resume" {
		resumeID = strings.TrimSpace(params.SessionID)
		if !isValidSessionID(resumeID) {
			if msg.hasID() {
				sendRPCError(lw, msg.ID, -32602, fmt.Sprintf("ungültige sessionId %q", params.SessionID))
			}
			return
		}
		if r.hasWorker(resumeID) {
			if msg.hasID() {
				sendRPCError(lw, msg.ID, -32000, fmt.Sprintf("Session %q ist bereits aktiv", resumeID))
			}
			return
		}
	}

	wp, err := r.spawnWorker(ctx, params.Cwd, resumeID)
	if err != nil {
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32000, err.Error())
		}
		return
	}

	if fwdErr := forwardOverSocket(ctx, wp.chatID, rawLine, msg, lw); fwdErr != nil {
		r.removeWorker(wp.chatID, wp)
		wp.closeStdin()
		<-wp.done
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32603, fwdErr.Error())
		}
	}
}

func (r *Router) handleSessionMessage(ctx context.Context, rawLine []byte, msg rpcMessage, lw *lineWriter) {
	sessionID := extractSessionIDFromParams(msg.Params)
	if !isValidSessionID(sessionID) {
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32602, "sessionId erforderlich")
		}
		return
	}
	if _, ok := r.getWorker(sessionID); !ok {
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32001, fmt.Sprintf("Session %q nicht gefunden", sessionID))
		}
		return
	}
	if err := forwardOverSocket(ctx, sessionID, rawLine, msg, lw); err != nil {
		if msg.hasID() {
			sendRPCError(lw, msg.ID, -32603, err.Error())
		}
	}
}

// Run liest JSON-RPC-2.0-Zeilen vom Client-stdin bis EOF, routet an Worker und
// schließt bei Client-EOF laufende Starts/Requests ab, bevor Worker-stdin geschlossen
// und auf alle Worker-Prozesse gewartet wird.
func (r *Router) Run(ctx context.Context, protoOut io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	lw := &lineWriter{w: protoOut}
	u := r.ui()

	var reqWG sync.WaitGroup
	defer func() {
		r.closeAllWorkers()
	}()

	for {
		line, err := u.ReadLine(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				reqWG.Wait()
				r.closeAllWorkers()
				return nil
			}
			reqWG.Wait()
			r.closeAllWorkers()
			return err
		}

		trimmed := bytes.TrimSpace([]byte(line))
		if len(trimmed) == 0 {
			continue
		}

		var msg rpcMessage
		if uErr := json.Unmarshal(trimmed, &msg); uErr != nil {
			sendRPCError(lw, nil, -32700, fmt.Sprintf("Parse error: %v", uErr))
			continue
		}
		if strings.TrimSpace(msg.Method) == "" {
			if msg.hasID() {
				sendRPCError(lw, msg.ID, -32600, "Invalid Request: method fehlt")
			}
			continue
		}

		switch msg.Method {
		case "initialize":
			handleInitialize(msg, lw)

		case "session/new", "session/resume":
			rawCopy := append([]byte(nil), trimmed...)
			reqWG.Add(1)
			go func(raw []byte, m rpcMessage) {
				defer reqWG.Done()
				r.handleSessionOpen(ctx, raw, m, lw)
			}(rawCopy, msg)

		default:
			rawCopy := append([]byte(nil), trimmed...)
			reqWG.Add(1)
			go func(raw []byte, m rpcMessage) {
				defer reqWG.Done()
				r.handleSessionMessage(ctx, raw, m, lw)
			}(rawCopy, msg)
		}
	}
}

func (e *Extension) runRouter(ctx context.Context) (int, error) {
	u := e.ui()
	protoOut, restoreFD := isolateProtocolStdout(u)
	defer restoreFD()

	router := NewRouter(e.config(), u)
	router.ExecutableFunc = e.ExecutableFunc
	if err := router.Run(ctx, protoOut); err != nil && !errors.Is(err, context.Canceled) {
		return 1, err
	}
	return 0, nil
}
