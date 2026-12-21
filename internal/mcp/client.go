package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultCallTimeout begrenzt einzelne MCP-Tool-Aufrufe.
	DefaultCallTimeout = 60 * time.Second
	maxLineBytes       = 10 << 20 // 10 MiB
	maxHTTPBodyBytes   = 10 << 20 // 10 MiB
	maxStderrBytes     = 4096
)

// TokenProvider liefert bei Bedarf ein gültiges Bearer-Token für ausgehende MCP-HTTP-Calls.
type TokenProvider func(ctx context.Context) (string, error)

// Transport abstrahiert den JSON-RPC-Transport (stdio oder Streamable HTTP).
type Transport interface {
	RoundTrip(ctx context.Context, req JSONRPCRequest) (JSONRPCResponse, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

// Client kapselt eine MCP-Session über einen Transport.
type Client struct {
	transport   Transport
	nextID      atomic.Int64
	callTimeout time.Duration

	initMu      sync.Mutex
	initialized bool
}

// SetCallTimeout überschreibt das Standard-Timeout für einzelne MCP-Aufrufe.
// Werte <= 0 nutzen DefaultCallTimeout.
func (c *Client) SetCallTimeout(d time.Duration) {
	c.callTimeout = d
}

// NewClient erstellt einen neuen MCP-Client mit dem gegebenen Transport.
func NewClient(transport Transport) (*Client, error) {
	if transport == nil {
		return nil, errors.New("mcp: Transport ist nil")
	}
	return &Client{transport: transport}, nil
}

// Initialize führt den MCP-Handshake (initialize + notifications/initialized) einmalig aus.
func (c *Client) Initialize(ctx context.Context) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	if c.initialized {
		return nil
	}
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "s0lite",
			"version": "1.0.0",
		},
	}
	if _, err := c.callLocked(ctx, "initialize", params); err != nil {
		return fmt.Errorf("mcp: initialize fehlgeschlagen: %w", err)
	}
	if err := c.transport.Notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("mcp: notifications/initialized fehlgeschlagen: %w", err)
	}
	c.initialized = true
	return nil
}

// ListTools fragt alle vom Server angebotenen Tools ab.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	if err := c.Initialize(ctx); err != nil {
		return nil, err
	}
	var all []Tool
	var cursor string
	for {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		} else {
			params = map[string]any{}
		}
		resp, err := c.callLocked(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("mcp: tools/list fehlgeschlagen: %w", err)
		}
		var page struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor,omitempty"`
		}
		if err := json.Unmarshal(resp.Result, &page); err != nil {
			return nil, fmt.Errorf("mcp: tools/list-Antwort ungültig: %w", err)
		}
		all = append(all, page.Tools...)
		if strings.TrimSpace(page.NextCursor) == "" {
			break
		}
		cursor = page.NextCursor
	}
	return all, nil
}

// CallTool ruft ein MCP-Tool mit den übergebenen Argumenten auf.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (CallResult, error) {
	if strings.TrimSpace(name) == "" {
		return CallResult{}, errors.New("mcp: Tool-Name fehlt")
	}
	if err := c.Initialize(ctx); err != nil {
		return CallResult{}, err
	}
	if args == nil {
		args = map[string]any{}
	}
	resp, err := c.callLocked(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return CallResult{}, fmt.Errorf("mcp: tools/call(%s) fehlgeschlagen: %w", name, err)
	}
	var res CallResult
	if len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			return CallResult{}, fmt.Errorf("mcp: tools/call(%s)-Antwort ungültig: %w", name, err)
		}
	}
	return res, nil
}

// Close schließt den zugrundeliegenden Transport.
func (c *Client) Close() error {
	if c == nil || c.transport == nil {
		return nil
	}
	return c.transport.Close()
}

func (c *Client) callLocked(ctx context.Context, method string, params any) (JSONRPCResponse, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := c.callTimeout
		if timeout <= 0 {
			timeout = DefaultCallTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	id := c.nextID.Add(1)
	req := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	}
	resp, err := c.transport.RoundTrip(ctx, req)
	if err != nil {
		return JSONRPCResponse{}, err
	}
	if resp.Error != nil {
		return resp, fmt.Errorf("JSON-RPC %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp, nil
}

// --- StdioTransport ---

type rpcResult struct {
	resp JSONRPCResponse
	err  error
}

// StdioTransport kommuniziert per newline-delimited JSON-RPC über Stdin/Stdout eines Subprozesses.
type StdioTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	writeM sync.Mutex

	pendMu  sync.Mutex
	pending map[int64]chan rpcResult
	closed  bool
	doneCh  chan struct{}

	stderrMu  sync.Mutex
	stderrBuf bytes.Buffer
}

// NewStdioTransport startet command mit args/env und öffnet eine JSON-RPC-Verbindung.
func NewStdioTransport(ctx context.Context, command string, args []string, extraEnv map[string]string) (*StdioTransport, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("mcp: stdio command fehlt")
	}
	cmd := exec.CommandContext(ctx, command, args...)
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp: Start von %q fehlgeschlagen: %w", command, err)
	}

	t := &StdioTransport{
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[int64]chan rpcResult),
		doneCh:  make(chan struct{}),
	}
	go t.readStderr(stderr)
	go t.readStdout(stdout)
	return t, nil
}

func (t *StdioTransport) readStderr(r io.Reader) {
	buf := make([]byte, 1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			t.stderrMu.Lock()
			if t.stderrBuf.Len() < maxStderrBytes {
				remain := maxStderrBytes - t.stderrBuf.Len()
				if n > remain {
					t.stderrBuf.Write(buf[:remain])
				} else {
					t.stderrBuf.Write(buf[:n])
				}
			}
			t.stderrMu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (t *StdioTransport) stderrSummary() string {
	t.stderrMu.Lock()
	defer t.stderrMu.Unlock()
	return strings.TrimSpace(t.stderrBuf.String())
}

func (t *StdioTransport) readStdout(r io.Reader) {
	defer close(t.doneCh)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxLineBytes)
	var readErr error
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var resp JSONRPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if resp.ID == nil {
			continue
		}
		t.pendMu.Lock()
		ch, ok := t.pending[*resp.ID]
		if ok {
			delete(t.pending, *resp.ID)
		}
		t.pendMu.Unlock()
		if ok {
			ch <- rpcResult{resp: resp}
		}
	}
	if err := scanner.Err(); err != nil {
		readErr = err
	} else {
		readErr = io.EOF
	}
	if stderr := t.stderrSummary(); stderr != "" {
		readErr = fmt.Errorf("%w (stderr: %s)", readErr, stderr)
	}
	t.failAllPending(fmt.Errorf("mcp: stdio-Prozess beendet: %w", readErr))
}

func (t *StdioTransport) failAllPending(err error) {
	t.pendMu.Lock()
	t.closed = true
	for id, ch := range t.pending {
		ch <- rpcResult{err: err}
		delete(t.pending, id)
	}
	t.pendMu.Unlock()
}

// RoundTrip sendet eine JSON-RPC-Anfrage und wartet auf die korrelierte Antwort.
func (t *StdioTransport) RoundTrip(ctx context.Context, req JSONRPCRequest) (JSONRPCResponse, error) {
	if req.ID == nil {
		return JSONRPCResponse{}, errors.New("mcp: RoundTrip erfordert eine Request-ID")
	}
	ch := make(chan rpcResult, 1)
	t.pendMu.Lock()
	if t.closed {
		t.pendMu.Unlock()
		return JSONRPCResponse{}, errors.New("mcp: stdio-Transport bereits geschlossen")
	}
	t.pending[*req.ID] = ch
	t.pendMu.Unlock()

	if err := t.writeJSON(req); err != nil {
		t.pendMu.Lock()
		delete(t.pending, *req.ID)
		t.pendMu.Unlock()
		return JSONRPCResponse{}, err
	}

	select {
	case <-ctx.Done():
		t.pendMu.Lock()
		delete(t.pending, *req.ID)
		t.pendMu.Unlock()
		return JSONRPCResponse{}, ctx.Err()
	case res := <-ch:
		return res.resp, res.err
	}
}

// Notify sendet eine JSON-RPC-Benachrichtigung ohne ID.
func (t *StdioTransport) Notify(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req := JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return t.writeJSON(req)
}

func (t *StdioTransport) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	t.writeM.Lock()
	defer t.writeM.Unlock()
	_, err = t.stdin.Write(data)
	return err
}

// Close beendet den Subprozess sauber.
func (t *StdioTransport) Close() error {
	t.pendMu.Lock()
	t.closed = true
	t.pendMu.Unlock()

	t.writeM.Lock()
	_ = t.stdin.Close()
	t.writeM.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- t.cmd.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		return <-done
	}
}

// --- HTTPTransport ---

// HTTPTransport spricht Streamable HTTP (application/json oder text/event-stream) über net/http.
type HTTPTransport struct {
	Endpoint      string
	Headers       map[string]string
	HTTPClient    *http.Client
	TokenProvider TokenProvider

	sessMu    sync.RWMutex
	sessionID string
}

// NewHTTPTransport erstellt einen HTTPTransport für den gegebenen MCP-Endpoint.
func NewHTTPTransport(endpoint string, headers map[string]string, client *http.Client, tp TokenProvider) (*HTTPTransport, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("mcp: HTTP-Endpoint fehlt")
	}
	if client == nil {
		client = &http.Client{Timeout: DefaultCallTimeout}
	}
	return &HTTPTransport{
		Endpoint:      endpoint,
		Headers:       headers,
		HTTPClient:    client,
		TokenProvider: tp,
	}, nil
}

// RoundTrip sendet eine JSON-RPC-Anfrage per HTTP POST und liest JSON oder SSE.
func (h *HTTPTransport) RoundTrip(ctx context.Context, req JSONRPCRequest) (JSONRPCResponse, error) {
	resp, err := h.doPost(ctx, req)
	if err != nil {
		return JSONRPCResponse{}, err
	}
	return resp, nil
}

// Notify sendet eine JSON-RPC-Benachrichtigung per HTTP POST.
func (h *HTTPTransport) Notify(ctx context.Context, method string, params any) error {
	req := JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	_, err := h.doPost(ctx, req)
	return err
}

// Close beendet den HTTPTransport (No-op, da zustandslose HTTP-Requests).
func (h *HTTPTransport) Close() error {
	return nil
}

func (h *HTTPTransport) doPost(ctx context.Context, rpcReq JSONRPCRequest) (JSONRPCResponse, error) {
	payload, err := json.Marshal(rpcReq)
	if err != nil {
		return JSONRPCResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, h.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return JSONRPCResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range h.Headers {
		httpReq.Header.Set(k, v)
	}
	h.sessMu.RLock()
	sid := h.sessionID
	h.sessMu.RUnlock()
	if sid != "" {
		httpReq.Header.Set("Mcp-Session-Id", sid)
	}
	if h.TokenProvider != nil {
		tok, tokErr := h.TokenProvider(ctx)
		if tokErr != nil {
			return JSONRPCResponse{}, fmt.Errorf("mcp: OAuth-Token-Abruf fehlgeschlagen: %w", tokErr)
		}
		if strings.TrimSpace(tok) != "" {
			httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
		}
	}

	httpResp, err := h.HTTPClient.Do(httpReq)
	if err != nil {
		return JSONRPCResponse{}, err
	}
	defer func() { _ = httpResp.Body.Close() }()

	if nextSID := strings.TrimSpace(httpResp.Header.Get("Mcp-Session-Id")); nextSID != "" {
		h.sessMu.Lock()
		h.sessionID = nextSID
		h.sessMu.Unlock()
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxHTTPBodyBytes))
		return JSONRPCResponse{}, fmt.Errorf("mcp: HTTP %d: %s", httpResp.StatusCode, strings.TrimSpace(string(body)))
	}
	if rpcReq.ID == nil {
		return JSONRPCResponse{}, nil
	}

	ct := strings.ToLower(httpResp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return readSSEResponse(io.LimitReader(httpResp.Body, maxHTTPBodyBytes), *rpcReq.ID)
	}

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, maxHTTPBodyBytes))
	if err != nil {
		return JSONRPCResponse{}, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return JSONRPCResponse{}, errors.New("mcp: leere JSON-RPC-Antwort auf Request mit ID")
	}
	var rpcResp JSONRPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return JSONRPCResponse{}, fmt.Errorf("mcp: ungültige JSON-RPC-Antwort: %w", err)
	}
	if rpcResp.ID == nil || *rpcResp.ID != *rpcReq.ID {
		return JSONRPCResponse{}, fmt.Errorf("mcp: JSON-RPC Antwort-ID stimmt nicht überein (erwartet %d)", *rpcReq.ID)
	}
	return rpcResp, nil
}

func readSSEResponse(r io.Reader, wantID int64) (JSONRPCResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 16*1024), maxHTTPBodyBytes)
	var dataLines []string

	flush := func() (*JSONRPCResponse, bool) {
		if len(dataLines) == 0 {
			return nil, false
		}
		joined := strings.Join(dataLines, "\n")
		dataLines = nil
		var resp JSONRPCResponse
		if err := json.Unmarshal([]byte(joined), &resp); err != nil {
			return nil, false
		}
		if resp.ID != nil && *resp.ID == wantID {
			return &resp, true
		}
		return nil, false
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if matched, ok := flush(); ok {
				return *matched, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if matched, ok := flush(); ok {
		return *matched, nil
	}
	if err := scanner.Err(); err != nil {
		return JSONRPCResponse{}, fmt.Errorf("mcp: SSE-Lesefehler: %w", err)
	}
	return JSONRPCResponse{}, fmt.Errorf("mcp: keine passende JSON-RPC-Antwort (ID %d) im SSE-Stream", wantID)
}
