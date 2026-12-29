package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
)

const (
	DefaultCloseGrace = 2 * time.Second
)

var requiredTools = []string{"recall", "remember", "forget", "list", "get"}

// Client kapselt den exklusiven Zugriff auf genau einen Memory-MCP-Adapter.
type Client struct {
	Timeout time.Duration
	Grace   time.Duration

	mu     sync.Mutex
	mcpCli *mcpclient.Client
	tools  map[string]bool
	closed bool
}

// newClient erzeugt einen neuen Memory-Client mit begrenztem Timeout.
func newClient(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeoutSeconds * time.Second
	}
	return &Client{
		Timeout: timeout,
		Grace:   DefaultCloseGrace,
		tools:   make(map[string]bool),
	}
}

// Connect bindet einen MCP-Client, führt tools/list unter Timeout aus und prüft
// die 5 Pflicht-Tools. Bei jedem Fehler wird der übergebene Client geschlossen.
func (c *Client) Connect(parent context.Context, cli *mcpclient.Client) error {
	if c == nil || cli == nil {
		return &memoryError{Code: ErrUnavailable, Message: "memory client or mcp client is nil"}
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, c.Timeout)
	defer cancel()

	tools, err := cli.ListTools(ctx)
	if err != nil {
		_ = cli.Close()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &memoryError{Code: ErrTimeout, Message: "tools/list timed out"}
		}
		return &memoryError{Code: ErrUnavailable, Message: fmt.Sprintf("tools/list failed: %v", err)}
	}

	seen := make(map[string]bool, len(tools))
	for _, t := range tools {
		seen[strings.TrimSpace(t.Name)] = true
	}
	for _, req := range requiredTools {
		if !seen[req] {
			_ = cli.Close()
			return &memoryError{Code: ErrUnavailable, Message: fmt.Sprintf("missing required memory tool %q", req)}
		}
	}

	c.mu.Lock()
	c.mcpCli = cli
	c.tools = seen
	c.closed = false
	c.mu.Unlock()
	return nil
}

// HasTool meldet, ob der Adapter das genannte (optionale) Tool anbietet.
func (c *Client) HasTool(name string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tools[strings.TrimSpace(name)]
}

// CallTool ruft ein Adapter-Tool unter timeout_seconds auf und validiert die
// verbindliche JSON-Text-Hülle.
func (c *Client) CallTool(parent context.Context, name string, args map[string]any) ([]byte, error) {
	c.mu.Lock()
	cli := c.mcpCli
	closed := c.closed
	c.mu.Unlock()
	if closed || cli == nil {
		return nil, &memoryError{Code: ErrUnavailable, Message: "memory adapter not connected"}
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, c.Timeout)
	defer cancel()

	res, err := cli.CallTool(ctx, name, args)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &memoryError{Code: ErrTimeout, Message: fmt.Sprintf("memory tool %q timed out", name)}
		}
		return nil, &memoryError{Code: ErrUnavailable, Message: fmt.Sprintf("memory tool %q failed: %v", name, err)}
	}

	wire := mcpToolResult{
		IsError: res.IsError,
		Content: make([]mcpContentBlock, 0, len(res.Content)),
	}
	for _, b := range res.Content {
		wire.Content = append(wire.Content, mcpContentBlock{
			Type: b.Type,
			Text: b.Text,
		})
	}
	return decodeMCPTextPayload(wire)
}

// Close beendet den gebundenen Adapter-Client deterministisch.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	cli := c.mcpCli
	c.mcpCli = nil
	c.tools = nil
	c.mu.Unlock()

	if cli == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- cli.Close()
	}()
	grace := c.Grace
	if grace <= 0 {
		grace = DefaultCloseGrace
	}
	select {
	case err := <-done:
		return err
	case <-time.After(grace):
		return &memoryError{Code: ErrTimeout, Message: "memory adapter close exceeded grace period"}
	}
}

// unmarshalResult ist ein kleiner Helper für strikte JSON-Dekodierung.
func unmarshalResult[T any](raw []byte) (T, error) {
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, &memoryError{Code: ErrInvalidResponse, Message: fmt.Sprintf("decode payload: %v", err)}
	}
	return out, nil
}
