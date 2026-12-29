package testutil

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForPollsUntilConditionMet(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	go func() {
		time.Sleep(10 * time.Millisecond)
		n.Store(1)
	}()
	WaitFor(t, time.Second, "atomic store", func() bool {
		return n.Load() == 1
	})
}

func TestMockLLMServerSequentialStepsAndRecording(t *testing.T) {
	t.Parallel()
	srv := NewMockLLMServer(t,
		JSONErrorResponse(http.StatusTooManyRequests, `{"error":"rate limit"}`),
		SSEResponseText("hello"),
	)

	resp1, err := srv.Client().Post(srv.URL+"/chat/completions", "application/json", strings.NewReader(`{"model":"m1"}`))
	if err != nil {
		t.Fatalf("post 1: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status 1 = %d, want 429", resp1.StatusCode)
	}

	resp2, err := srv.Client().Post(srv.URL+"/chat/completions", "application/json", strings.NewReader(`{"model":"m2"}`))
	if err != nil {
		t.Fatalf("post 2: %v", err)
	}
	body2, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err != nil {
		t.Fatalf("read 2: %v", err)
	}
	if !strings.Contains(string(body2), `"content":"hello"`) || !strings.Contains(string(body2), "[DONE]") {
		t.Fatalf("unexpected SSE body: %s", string(body2))
	}
	if srv.Hits() != 2 || len(srv.Requests()) != 2 || srv.Requests()[1].Payload["model"] != "m2" {
		t.Fatalf("unexpected recorded requests: %+v", srv.Requests())
	}
}
