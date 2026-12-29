package llm

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sternrassler/s0lite/internal/termtext"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/core"
)

func (c *Client) defaultCheckAuthReady(prov Provider) AuthReadiness {
	var cfg *core.Config
	if c != nil {
		cfg = c.Config
	}
	if hdrName, hdrVal, ok := ResolveProviderAuthHeader(cfg, prov.Headers, "authorization", "x-api-key", "x-goog-api-key", "api-key"); ok {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeAPIKey,
			Reason:          "expliziter Auth-Header konfiguriert",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeAPIKey, "header:"+hdrName, hdrVal),
		}
	}
	if prov.HasKey && prov.Key == "" {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeNone,
			Reason:          "kein API-Key erforderlich",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeNone, AuthModeNone, ""),
		}
	}
	return EvaluateAPIKeyReadiness(cfg, prov, "authorization", "x-api-key", "x-goog-api-key", "api-key")
}

// CheckAuthReady prüft nicht-interaktiv und ohne Netzwerkaufrufe über den Hook
// "llm.auth_ready" (mit Default-Fallback), ob provider einsatzbereit ist.
func (c *Client) CheckAuthReady(ctx context.Context, provider Provider) AuthReadiness {
	if c == nil {
		c = DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prov := provider.Clone()
	prov.Normalize()

	handled := false
	var out AuthReadiness
	res, err := c.hooks().InvokeContext(ctx, core.HookLLMAuthReady, func(_ context.Context, _ *core.Call) (any, error) {
		if handled {
			return out, nil
		}
		return c.defaultCheckAuthReady(prov), nil
	}, prov, &handled, &out, c)
	if err != nil {
		return AuthReadiness{
			Status:          AuthStatusExcluded,
			Mode:            AuthModeNone,
			Reason:          termtext.SanitizeTerminalText(err.Error()),
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeNone, "error", ""),
		}
	}
	if ar, ok := res.(AuthReadiness); ok && ar.Status != "" {
		return ar
	}
	if arp, ok := res.(*AuthReadiness); ok && arp != nil && arp.Status != "" {
		return *arp
	}
	if handled {
		return out
	}
	return c.defaultCheckAuthReady(prov)
}

type isolatedContextKey struct{}

// WithIsolatedContext markiert ctx für einen isolierten LLM-Aufruf, sodass
// nachgelagerte Adapter-Aufrufe wie (*Client).Calling den Hook llm.calling überspringen.
func WithIsolatedContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsIsolatedContext(ctx) {
		return ctx
	}
	return context.WithValue(ctx, isolatedContextKey{}, true)
}

// IsIsolatedContext meldet, ob ctx als isolierter LLM-Aufruf markiert ist.
func IsIsolatedContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(isolatedContextKey{}).(bool)
	return v
}

// Calling meldet eingehende Tool-Call-Deltas während des Streamings über den Hook llm.calling.
// Bei isolierten Aufrufen (IsIsolatedContext) wird der Hook vollständig übersprungen.
func (c *Client) Calling(ctx context.Context, args ...any) {
	if IsIsolatedContext(ctx) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, _ = c.hooks().InvokeContext(ctx, core.HookLLMCalling, nil, args...)
}

// ReadHTTPError liest den begrenzten Fehler-Body und Retry-After-Header einer HTTP-Fehlerantwort.
func ReadHTTPError(resp *http.Response) error {
	return readHTTPError(resp)
}

// checkBufferLimit prüft, ob bufferedBytes das zulässige Antwortpufferlimit überschreitet.
func checkBufferLimit(bufferedBytes int) error {
	if maxResponseBufferBytes > 0 && bufferedBytes > maxResponseBufferBytes {
		return fmt.Errorf("%w: Antwortpuffer überschreitet %d Bytes", ErrResponseTooLarge, maxResponseBufferBytes)
	}
	return nil
}

// GenerateToolCallID erzeugt eine eindeutige Tool-Call-ID ("call_<n>").
func GenerateToolCallID() string {
	return generateToolCallID()
}

// ParseBase64DataURI parst eine Base64-Data-URI (data:<mime>;base64,<data>).
func ParseBase64DataURI(uri string) (mediaType, data string, ok bool) {
	trimmed := strings.TrimSpace(uri)
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "data:") {
		return "", "", false
	}
	rest := trimmed[5:]
	meta, after, found := strings.Cut(rest, ",")
	if !found {
		return "", "", false
	}
	payload := strings.TrimSpace(after)
	if payload == "" {
		return "", "", false
	}
	mimeRaw, encRaw, found := strings.Cut(meta, ";")
	if !found {
		return "", "", false
	}
	mime := strings.TrimSpace(mimeRaw)
	encoding := strings.TrimSpace(encRaw)
	if mime == "" || !strings.EqualFold(encoding, "base64") {
		return "", "", false
	}
	return mime, payload, true
}

func readHTTPError(resp *http.Response) error {
	limited := io.LimitReader(resp.Body, 64*1024)
	raw, _ := io.ReadAll(limited)
	retryAfter, rawRetryAfter := parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now())
	return &HTTPError{
		StatusCode:    resp.StatusCode,
		Code:          SanitizedHTTPErrorCode(resp.StatusCode),
		Body:          string(raw),
		RetryAfter:    retryAfter,
		RawRetryAfter: rawRetryAfter,
	}
}

func parseRetryAfterHeader(header string, now time.Time) (capped, raw time.Duration) {
	ra := strings.TrimSpace(header)
	if ra == "" {
		return 0, 0
	}
	var secs int64
	if parsed, err := strconv.ParseInt(ra, 10, 64); err == nil {
		if parsed <= 0 {
			return 0, 0
		}
		secs = parsed
	} else if t, err := http.ParseTime(ra); err == nil {
		delta := t.Sub(now)
		if delta <= 0 {
			return 0, 0
		}
		secs = int64(math.Ceil(delta.Seconds()))
		if secs <= 0 {
			return 0, 0
		}
	} else {
		return 0, 0
	}

	overflowCap := int64(math.MaxInt64 / time.Second)
	rawSecs := min(secs, overflowCap)
	raw = time.Duration(rawSecs) * time.Second

	maxSecs := overflowCap
	if maxWait := maxWaitDuration(); maxWait > 0 {
		if capSecs := int64(maxWait / time.Second); capSecs > 0 && capSecs < maxSecs {
			maxSecs = capSecs
		}
	}
	cappedSecs := min(rawSecs, maxSecs)
	capped = time.Duration(cappedSecs) * time.Second
	return capped, raw
}

// Models ruft über den Hook llm.models (Standard: GET <url>/models) sortierte Modell-IDs ab.
func (c *Client) Models(ctx context.Context, provider Provider) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := c.hooks().InvokeContext(ctx, core.HookLLMModels, func(callCtx context.Context, _ *core.Call) (any, error) {
		return c.defaultModels(callCtx, provider)
	}, provider, c)
	if err != nil {
		return nil, err
	}
	if ids, ok := res.([]string); ok {
		return ids, nil
	}
	return nil, nil
}

func (c *Client) defaultModels(ctx context.Context, provider Provider) ([]string, error) {
	resp, err := c.Fetch(ctx, provider, http.MethodGet, "models", nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return nil, readHTTPError(resp)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Modellantwort parsen: %w", err)
	}

	seen := make(map[string]struct{})
	var ids []string
	collect := func(items []struct {
		ID string `json:"id"`
	}) {
		for _, item := range items {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	collect(parsed.Data)
	if len(ids) == 0 {
		collect(parsed.Models)
	}
	slices.SortFunc(ids, cmp.Compare)
	return ids, nil
}

// Patient umschließt einen LLM-Aufruf mit der gestuften Retry-Schleife WAITS
// bei ErrUnavailable, abbrechbar über ctx sowie die Hooks llm.pace und llm.waiting.
func buildChatPayload(req Request) map[string]any {
	payload := make(map[string]any)
	for k, v := range req.Body {
		payload[k] = cloneAnyValue(v)
	}
	if req.Model != "" {
		payload["model"] = req.Model
	}
	payload["messages"] = llmPlain(req.Messages)
	if len(req.Tools) > 0 {
		payload["tools"] = req.Tools
	} else {
		delete(payload, "tools")
	}
	payload["stream"] = true

	streamOpts := map[string]any{"include_usage": true}
	if existing, ok := payload["stream_options"].(map[string]any); ok {
		merged := maps.Clone(existing)
		merged["include_usage"] = true
		streamOpts = merged
	}
	payload["stream_options"] = streamOpts
	return payload
}

// SSEErrorPayload beschreibt ein strukturiertes Fehlerobjekt innerhalb eines SSE-Streams.
type SSEErrorPayload struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
	Status  int    `json:"status"`
}

// ErrStopSSE signalisiert StreamSSE, das Lesen des Streams regulär ohne Fehler zu beenden.
var ErrStopSSE = errors.New("SSE-Stream regulär beendet")

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

func classifySSEMeta(s string) int {
	meta := strings.ToLower(strings.TrimSpace(s))
	if meta == "" {
		return 0
	}
	switch {
	case containsAny(meta, "rate_limit", "too_many_requests"):
		return http.StatusTooManyRequests
	case containsAny(meta, "timeout", "timed_out"):
		return http.StatusRequestTimeout
	case containsAny(meta, "overloaded", "service_unavailable", "server_error", "internal_error", "bad_gateway", "upstream"):
		return http.StatusServiceUnavailable
	case containsAny(meta, "authentication", "invalid_api_key", "unauthorized"):
		return http.StatusUnauthorized
	case containsAny(meta, "permission", "forbidden"):
		return http.StatusForbidden
	case containsAny(meta, "not_found", "model_not_found"):
		return http.StatusNotFound
	case containsAny(meta, "invalid", "context_length", "bad_request", "unsupported", "quota", "billing", "content_filter"):
		return http.StatusBadRequest
	default:
		return 0
	}
}

// SSEErrorToHTTPError bildet einen SSE-Fehler auf ein klassifiziertes HTTPError ab.
func SSEErrorToHTTPError(e *SSEErrorPayload) *HTTPError {
	return sseErrorToHTTPError(e)
}

func sseErrorToHTTPError(e *SSEErrorPayload) *HTTPError {
	body := strings.TrimSpace(e.Message)
	var codeStr string
	status := 0

	switch v := e.Code.(type) {
	case float64:
		if v == math.Trunc(v) && v >= 400 && v <= 599 {
			status = int(v)
		}
	case string:
		codeStr = strings.TrimSpace(v)
		if parsed, err := strconv.Atoi(codeStr); err == nil && parsed >= 400 && parsed <= 599 {
			status = parsed
		}
	}
	if status == 0 && e.Status >= 400 && e.Status <= 599 {
		status = e.Status
	}

	// Spezifischer Fehlercode hat Vorrang vor dem allgemeineren Typ (z. B. type="server_error", code="invalid_...").
	if status == 0 {
		status = classifySSEMeta(codeStr)
	}
	if status == 0 {
		status = classifySSEMeta(e.Type)
	}

	if status == 0 {
		lowerBody := strings.ToLower(body)
		switch {
		case containsAny(lowerBody, "rate limit", "too many requests"):
			status = http.StatusTooManyRequests
		case containsAny(lowerBody, "timeout", "timed out"):
			status = http.StatusRequestTimeout
		case containsAny(lowerBody, "overloaded", "temporarily unavailable", "service unavailable", "internal server error", "bad gateway", "upstream", "connection reset", "disconnected", "try again"):
			status = http.StatusServiceUnavailable
		case containsAny(lowerBody, "unauthorized", "invalid api key", "authentication"):
			status = http.StatusUnauthorized
		case containsAny(lowerBody, "forbidden", "permission denied"):
			status = http.StatusForbidden
		case containsAny(lowerBody, "not found", "unknown model", "does not exist"):
			status = http.StatusNotFound
		case containsAny(lowerBody, "invalid", "bad request", "context length", "context_length", "maximum context", "unsupported", "not supported", "does not support", "quota", "billing", "content filter", "content_filter"):
			status = http.StatusBadRequest
		default:
			// Unbekannte SSE-Fehler ohne eindeutiges dauerhaftes Muster als vorübergehend behandeln.
			status = http.StatusServiceUnavailable
		}
	}

	if body == "" {
		parts := make([]string, 0, 2)
		if e.Type != "" {
			parts = append(parts, e.Type)
		}
		if codeStr != "" {
			parts = append(parts, codeStr)
		} else if e.Code != nil {
			parts = append(parts, fmt.Sprint(e.Code))
		}
		body = strings.Join(parts, ": ")
	}

	return &HTTPError{
		StatusCode: status,
		Code:       SanitizedHTTPErrorCode(status),
		Body:       body,
	}
}

type limitedStreamReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitedStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: SSE-Stream überschreitet Limit", ErrResponseTooLarge)
		}
		if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if maxBytes > 0 && len(buf)+len(frag) > maxBytes {
			return "", fmt.Errorf("%w: SSE-Zeile größer als %d Bytes", ErrResponseTooLarge, maxBytes)
		}
		if err == nil {
			if len(buf) == 0 {
				return string(frag), nil
			}
			buf = append(buf, frag...)
			return string(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			continue
		}
		if errors.Is(err, ErrResponseTooLarge) {
			return "", err
		}
		if len(buf) == 0 {
			return string(frag), err
		}
		buf = append(buf, frag...)
		return string(buf), err
	}
}

type sseToolCallDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type sseDelta struct {
	Role             string             `json:"role"`
	Content          string             `json:"content"`
	ReasoningContent string             `json:"reasoning_content"`
	Reasoning        string             `json:"reasoning"`
	ToolCalls        []sseToolCallDelta `json:"tool_calls"`
}

type sseChoice struct {
	Index        int       `json:"index"`
	Delta        sseDelta  `json:"delta"`
	Message      *sseDelta `json:"message"`
	FinishReason *string   `json:"finish_reason"`
}

type sseUsage struct {
	PromptTokens             int      `json:"prompt_tokens"`
	CompletionTokens         int      `json:"completion_tokens"`
	TotalTokens              int      `json:"total_tokens"`
	PromptCacheHitTokens     int      `json:"prompt_cache_hit_tokens"`
	CacheCreationInputTokens int      `json:"cache_creation_input_tokens"`
	Cost                     *float64 `json:"cost"`
	PromptTokensDetails      *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
}

type sseChunk struct {
	ID      string           `json:"id"`
	Model   string           `json:"model"`
	Choices []sseChoice      `json:"choices"`
	Usage   *sseUsage        `json:"usage"`
	Error   *SSEErrorPayload `json:"error"`
}

func hasNonSpaceRune(s string) bool {
	for _, r := range s {
		if !unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// StreamSSE liest einen Server-Sent-Events-Stream mit dem auf dem Client konfigurierten
// SSE-Idle-Timeout (Client.SSEIdleTimeout bzw. Config "llm.sse_idle_timeout_seconds").
func (c *Client) StreamSSE(ctx context.Context, body io.Reader, onEvent func(event, data string) error) error {
	return streamSSEWithIdleTimeout(ctx, body, c.sseIdleTimeout(), onEvent)
}

type sseIdleWatchdog struct {
	timeout  time.Duration
	closer   io.Closer
	timedOut atomic.Bool
	mu       sync.Mutex
	armed    bool
	gen      uint64
	timer    *time.Timer
}

func newSSEIdleWatchdog(body io.Reader, idleTimeout time.Duration) *sseIdleWatchdog {
	if idleTimeout <= 0 {
		return nil
	}
	closer, ok := body.(io.Closer)
	if !ok {
		return nil
	}
	return &sseIdleWatchdog{timeout: idleTimeout, closer: closer}
}

func (w *sseIdleWatchdog) arm() bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timedOut.Load() {
		return false
	}
	w.gen++
	myGen := w.gen
	w.armed = true
	w.timer = time.AfterFunc(w.timeout, func() {
		w.mu.Lock()
		fire := w.armed && w.gen == myGen
		if fire {
			w.armed = false
			w.timedOut.Store(true)
		}
		w.mu.Unlock()
		if fire {
			_ = w.closer.Close()
		}
	})
	return true
}

func (w *sseIdleWatchdog) disarm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.armed = false
	w.gen++
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.mu.Unlock()
}

func (w *sseIdleWatchdog) fired() bool {
	return w != nil && w.timedOut.Load()
}

type sseEventAccumulator struct {
	eventName     string
	eventData     []string
	dataBytes     int
	receivedEvent bool
	onEvent       func(event, data string) error
}

func (a *sseEventAccumulator) flush() error {
	if len(a.eventData) == 0 {
		a.eventName = ""
		return nil
	}
	joined := strings.Join(a.eventData, "\n")
	ev := a.eventName
	a.eventName = ""
	a.eventData = a.eventData[:0]
	a.dataBytes = 0
	a.receivedEvent = true
	if a.onEvent == nil {
		return nil
	}
	return a.onEvent(ev, joined)
}

func (a *sseEventAccumulator) feedLine(line string) (stop bool, err error) {
	trimmedLine := strings.TrimRight(line, "\r\n")
	switch {
	case trimmedLine == "":
		if err := a.flush(); err != nil {
			if errors.Is(err, ErrStopSSE) {
				return true, nil
			}
			return false, err
		}
	case strings.HasPrefix(trimmedLine, ":"):
		// SSE-Kommentar/Keep-Alive ignorieren
	case strings.HasPrefix(trimmedLine, "event:"):
		a.eventName = strings.TrimSpace(strings.TrimPrefix(trimmedLine, "event:"))
	case strings.HasPrefix(trimmedLine, "data:"):
		dataPart := strings.TrimPrefix(trimmedLine, "data:")
		dataPart = strings.TrimPrefix(dataPart, " ")
		if strings.TrimSpace(dataPart) == "[DONE]" && len(a.eventData) == 0 {
			if a.onEvent != nil {
				if err := a.onEvent(a.eventName, "[DONE]"); err != nil && !errors.Is(err, ErrStopSSE) {
					return false, err
				}
			}
			return true, nil
		}
		a.dataBytes += len(dataPart)
		if maxSSELineBytes > 0 && a.dataBytes > maxSSELineBytes {
			return false, fmt.Errorf("%w: SSE-Event überschreitet %d Bytes", ErrResponseTooLarge, maxSSELineBytes)
		}
		a.eventData = append(a.eventData, dataPart)
	}
	return false, nil
}

func sseIdleTimeoutError(receivedEvent bool, idleTimeout time.Duration) error {
	if receivedEvent {
		return fmt.Errorf("%w (%w): SSE-Stream-Idle-Timeout nach %s", ErrStreamLost, ErrLocalTimeout, idleTimeout)
	}
	return fmt.Errorf("%w (%w): SSE-Stream-Idle-Timeout nach %s", ErrUnavailable, ErrLocalTimeout, idleTimeout)
}

// streamSSEWithIdleTimeout liest einen Server-Sent-Events-Stream unter Einhaltung der Zeilen-,
// Stream-Größen- und Idle-Timeout-Limits (idleTimeout <= 0 deaktiviert das Idle-Timeout).
func streamSSEWithIdleTimeout(ctx context.Context, body io.Reader, idleTimeout time.Duration, onEvent func(event, data string) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	watchdog := newSSEIdleWatchdog(body, idleTimeout)
	if watchdog != nil {
		defer watchdog.disarm()
	}
	var bodyReader io.Reader = body
	if maxSSEStreamBytes > 0 {
		bodyReader = &limitedStreamReader{r: body, remaining: int64(maxSSEStreamBytes)}
	}
	reader := bufio.NewReaderSize(bodyReader, 64*1024)
	acc := &sseEventAccumulator{onEvent: onEvent}

	for {
		if !watchdog.arm() {
			return sseIdleTimeoutError(acc.receivedEvent, idleTimeout)
		}
		line, readErr := readBoundedLine(reader, maxSSELineBytes)
		watchdog.disarm()

		if len(line) > 0 {
			stop, err := acc.feedLine(line)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
		}

		if readErr != nil {
			return finalizeSSEReadError(ctx, readErr, acc, watchdog, idleTimeout)
		}
	}
}

func finalizeSSEReadError(ctx context.Context, readErr error, acc *sseEventAccumulator, watchdog *sseIdleWatchdog, idleTimeout time.Duration) error {
	if watchdog.fired() {
		return sseIdleTimeoutError(acc.receivedEvent, idleTimeout)
	}
	if errors.Is(readErr, ErrResponseTooLarge) {
		return readErr
	}
	if err := acc.flush(); err != nil {
		if errors.Is(err, ErrStopSSE) {
			return nil
		}
		return err
	}
	if errors.Is(readErr, io.EOF) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return readErr
}

// chatAPI implementiert die Standard-API "chat" (POST <url>/chat/completions mit SSE-Streaming).

// RunSSEStream führt StreamSSE mit DefaultClient-Fallback aus und klassifiziert
// Transport-, Timeout- und Abbruchfehler einheitlich für alle Provider-Adapter.
func RunSSEStream(ctx context.Context, client *Client, body io.Reader, receivedToken *bool, onEvent func(eventType, data string) error) error {
	if client == nil {
		client = DefaultClient
	}
	err := client.StreamSSE(ctx, body, onEvent)
	if err == nil {
		return nil
	}
	hasToken := receivedToken != nil && *receivedToken
	return classifyStreamError(ctx, err, hasToken)
}

// classifyStreamError ordnet einen SSE-Stream-Fehler anhand von Kontextstatus und
// Token-Fortschritt (vor vs. nach erstem Inhaltstoken) einheitlich ein.
func classifyStreamError(ctx context.Context, err error, receivedToken bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrLocalTimeout) {
		if receivedToken {
			if errors.Is(err, ErrStreamLost) {
				return err
			}
			return fmt.Errorf("%w: %s", ErrStreamLost, err.Error())
		}
		if errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrStreamLost) {
			return err
		}
		return fmt.Errorf("%w (%w): %s", ErrUnavailable, ErrLocalTimeout, err.Error())
	}
	if errors.Is(err, ErrResponseTooLarge) || errors.Is(err, ErrStreamLost) || errors.Is(err, context.Canceled) || (ctx != nil && ctx.Err() != nil) {
		return err
	}
	if _, ok := errors.AsType[*HTTPError](err); ok {
		return err
	}
	if receivedToken {
		return fmt.Errorf("%w: %s", ErrStreamLost, err.Error())
	}
	if errors.Is(err, ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}
