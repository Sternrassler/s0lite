package memory

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	mcpclient "github.com/Sternrassler/s0lite/internal/mcp"
)

type fakeTransport struct {
	listToolsFn func(ctx context.Context) (json.RawMessage, error)
	callToolFn  func(ctx context.Context, params json.RawMessage) (json.RawMessage, error)
	closed      bool
}

func (f *fakeTransport) RoundTrip(ctx context.Context, req mcpclient.JSONRPCRequest) (mcpclient.JSONRPCResponse, error) {
	var raw json.RawMessage
	var err error
	switch req.Method {
	case "initialize":
		raw = json.RawMessage(`{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`)
	case "tools/list":
		raw, err = f.listToolsFn(ctx)
	case "tools/call":
		p, _ := json.Marshal(req.Params)
		raw, err = f.callToolFn(ctx, p)
	default:
		raw = json.RawMessage(`{}`)
	}
	if err != nil {
		return mcpclient.JSONRPCResponse{}, err
	}
	return mcpclient.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw}, nil
}

func (f *fakeTransport) Notify(ctx context.Context, method string, params any) error { return nil }
func (f *fakeTransport) Close() error                                                { f.closed = true; return nil }

func TestClientConnectMissingToolClosesTransport(t *testing.T) {
	tr := &fakeTransport{
		listToolsFn: func(ctx context.Context) (json.RawMessage, error) {
			return json.RawMessage(`{"tools":[{"name":"recall"},{"name":"remember"}]}`), nil
		},
	}
	mcpCli, err := mcpclient.NewClient(tr)
	if err != nil {
		t.Fatal(err)
	}
	cli := newClient(2 * time.Second)
	err = cli.Connect(context.Background(), mcpCli)
	var merr *memoryError
	if !errors.As(err, &merr) || merr.Code != ErrUnavailable {
		t.Fatalf("expected unavailable for missing required tools, got %v", err)
	}
	if !tr.closed {
		t.Fatal("expected transport to be closed after failed capability check")
	}
}

func TestClientConnectTimeoutReturnsTimeoutAndCloses(t *testing.T) {
	tr := &fakeTransport{
		listToolsFn: func(ctx context.Context) (json.RawMessage, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	mcpCli, err := mcpclient.NewClient(tr)
	if err != nil {
		t.Fatal(err)
	}
	cli := newClient(50 * time.Millisecond)
	err = cli.Connect(context.Background(), mcpCli)
	var merr *memoryError
	if !errors.As(err, &merr) || merr.Code != ErrTimeout {
		t.Fatalf("expected timeout on slow tools/list, got %v", err)
	}
	if !tr.closed {
		t.Fatal("expected transport to be closed after tools/list timeout")
	}
}

func TestClientConnectAndCallSuccessAndClose(t *testing.T) {
	tr := &fakeTransport{
		listToolsFn: func(ctx context.Context) (json.RawMessage, error) {
			return json.RawMessage(`{"tools":[{"name":"recall"},{"name":"remember"},{"name":"forget"},{"name":"list"},{"name":"get"},{"name":"health"}]}`), nil
		},
		callToolFn: func(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"content":[{"type":"text","text":"{\"items\":[{\"id\":\"1\",\"content\":\"hi\",\"scope\":\"project\",\"project_id\":\"p1\",\"tags\":[],\"created_at\":\"2026-12-23T00:00:00Z\",\"score\":0.9}]}"}]}`), nil
		},
	}
	mcpCli, err := mcpclient.NewClient(tr)
	if err != nil {
		t.Fatal(err)
	}
	cli := newClient(2 * time.Second)
	if err := cli.Connect(context.Background(), mcpCli); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !cli.HasTool("health") || cli.HasTool("consolidate") {
		t.Fatal("unexpected HasTool results")
	}
	raw, err := cli.CallTool(context.Background(), "recall", map[string]any{"query": "hi"})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	res, err := unmarshalResult[recallResult](raw)
	if err != nil || len(res.Items) != 1 || res.Items[0].ID != "1" {
		t.Fatalf("unexpected recall result: %+v err=%v", res, err)
	}
	if err := cli.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !tr.closed {
		t.Fatal("expected transport closed on Close()")
	}
}
