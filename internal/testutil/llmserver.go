package testutil

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// SSEToolCall beschreibt einen OpenAI-kompatiblen Funktionsaufruf für Mock-SSE-Antworten.
type SSEToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// RecordedLLMRequest speichert eine aufgezeichnete HTTP-Anfrage an MockLLMServer.
type RecordedLLMRequest struct {
	Method  string
	Path    string
	Header  http.Header
	RawBody []byte
	Payload map[string]any
}

// MockLLMServer kapselt einen httptest.Server mit Request-Aufzeichnung und Handler-Sequenz.
type MockLLMServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []RecordedLLMRequest
}

// NewMockLLMServer startet einen lokalen OpenAI-kompatiblen Mock-HTTP-Server.
// Werden mehrere steps übergeben, werden sie der Reihe nach abgearbeitet; der letzte
// Handler bedient auch alle nachfolgenden Anfragen.
func NewMockLLMServer(tb testing.TB, steps ...http.HandlerFunc) *MockLLMServer {
	tb.Helper()
	m := &MockLLMServer{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))

		rec := RecordedLLMRequest{
			Method:  r.Method,
			Path:    r.URL.Path,
			Header:  r.Header.Clone(),
			RawBody: raw,
		}
		_ = json.Unmarshal(raw, &rec.Payload)

		m.mu.Lock()
		idx := len(m.requests)
		m.requests = append(m.requests, rec)
		m.mu.Unlock()

		if len(steps) == 0 {
			WriteSSEText(w, "ok")
			return
		}
		if idx >= len(steps) {
			idx = len(steps) - 1
		}
		steps[idx](w, r)
	}))
	tb.Cleanup(m.Close)
	return m
}

// Hits liefert die Anzahl bisher eingegangener HTTP-Anfragen.
func (m *MockLLMServer) Hits() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

// Requests liefert eine flache Kopie aller bisher aufgezeichneten HTTP-Anfragen.
func (m *MockLLMServer) Requests() []RecordedLLMRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RecordedLLMRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

// SSEResponseText erzeugt einen Handler, der content als OpenAI-SSE-Textantwort sendet.
func SSEResponseText(content string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		WriteSSEText(w, content)
	}
}

// JSONErrorResponse erzeugt einen Handler, der status und body als HTTP-Fehler sendet.
func JSONErrorResponse(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

type sseWireFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type sseWireToolCall struct {
	Index    int             `json:"index"`
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Function sseWireFunction `json:"function"`
}

type sseWireDelta struct {
	Role      string            `json:"role,omitempty"`
	Content   string            `json:"content,omitempty"`
	ToolCalls []sseWireToolCall `json:"tool_calls,omitempty"`
}

type sseWireChoice struct {
	Delta        sseWireDelta `json:"delta"`
	FinishReason string       `json:"finish_reason"`
}

type sseWireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type sseWireChunk struct {
	Choices []sseWireChoice `json:"choices"`
	Usage   *sseWireUsage   `json:"usage,omitempty"`
}

// WriteSSEText schreibt eine abgeschlossene OpenAI-kompatible SSE-Textantwort.
func WriteSSEText(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := sseWireChunk{
		Choices: []sseWireChoice{
			{
				Delta:        sseWireDelta{Role: "assistant", Content: content},
				FinishReason: "stop",
			},
		},
		Usage: &sseWireUsage{
			PromptTokens:     16,
			CompletionTokens: 8,
			TotalTokens:      24,
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
}

// WriteSSEToolCalls schreibt eine abgeschlossene OpenAI-kompatible SSE-ToolCall-Antwort.
func WriteSSEToolCalls(w http.ResponseWriter, calls ...SSEToolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	wireCalls := make([]sseWireToolCall, len(calls))
	for i, c := range calls {
		wireCalls[i] = sseWireToolCall{
			Index: i,
			ID:    c.ID,
			Type:  "function",
			Function: sseWireFunction{
				Name:      c.Name,
				Arguments: c.Arguments,
			},
		}
	}
	chunk := sseWireChunk{
		Choices: []sseWireChoice{
			{
				Delta:        sseWireDelta{Role: "assistant", ToolCalls: wireCalls},
				FinishReason: "tool_calls",
			},
		},
	}
	raw, _ := json.Marshal(chunk)
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\ndata: [DONE]\n\n")
}

// RoundTripFunc erlaubt kompakte http.RoundTripper-Stubs in Provider- und Netzwerktests.
type RoundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip erfüllt http.RoundTripper.
func (f RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
