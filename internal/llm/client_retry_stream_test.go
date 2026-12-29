package llm

import (
	"context"

	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"slices"

	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestPatientStopsAtMaxRetryAttempts(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.MaxRetryAttempts = 3
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}

	var calls int
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, ErrUnavailable
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded, bekam: %v", err)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("erwartet gekapseltes ErrUnavailable, bekam: %v", err)
	}
	if calls != 3 {
		t.Fatalf("Anzahl Versuche = %d, erwartet 3", calls)
	}
}

func TestPatientStopsAtMaxRetryDuration(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	start := now
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.MaxRetryAttempts = 100
	client.MaxRetryDuration = 90 * time.Second
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}

	var calls int
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, ErrUnavailable
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded, bekam: %v", err)
	}
	if calls != 3 {
		t.Fatalf("Anzahl Versuche = %d, erwartet 3 (0s, +60s, Abbruch vor +60s)", calls)
	}
	if elapsed := now.Sub(start); elapsed > 90*time.Second {
		t.Fatalf("verstrichene Zeit %s überschreitet MaxRetryDuration 90s", elapsed)
	}
}

func TestDefaultHTTPClientHasResponseHeaderTimeout(t *testing.T) {
	tr, ok := defaultHTTPClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("defaultHTTPClient.Transport = %T, erwartet *http.Transport", defaultHTTPClient.Transport)
	}
	if tr.ResponseHeaderTimeout != DefaultResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout = %s, erwartet %s", tr.ResponseHeaderTimeout, DefaultResponseHeaderTimeout)
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.TLSHandshakeTimeout > 15*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %s, erwartet (0s, 15s]", tr.TLSHandshakeTimeout)
	}
}

func TestStreamSSEWithIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()

	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = io.WriteString(pw, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		time.Sleep(150 * time.Millisecond)
	}()

	var events []string
	err := streamSSEWithIdleTimeout(context.Background(), pr, 40*time.Millisecond, func(_, data string) error {
		events = append(events, data)
		return nil
	})
	if !errors.Is(err, ErrStreamLost) {
		t.Fatalf("erwartet ErrStreamLost bei SSE-Idle-Timeout nach erstem Event, erhalten: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("erwartet 1 Event vor Timeout, erhalten: %d", len(events))
	}
}

func TestStreamSSEWithIdleTimeoutBeforeFirstEventReturnsLocalTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	err := streamSSEWithIdleTimeout(context.Background(), pr, 35*time.Millisecond, func(_, _ string) error {
		return nil
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("erwartet ErrUnavailable vor erstem Event, erhalten: %v", err)
	}
	if !errors.Is(err, ErrLocalTimeout) {
		t.Fatalf("erwartet ErrLocalTimeout vor erstem Event, erhalten: %v", err)
	}
	if errors.Is(err, ErrStreamLost) {
		t.Fatalf("vor erstem Event darf kein ErrStreamLost geliefert werden: %v", err)
	}
}

func TestStreamSSEIdleTimeoutResetOnKeepAlive(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pr.Close() }()

	go func() {
		defer func() { _ = pw.Close() }()
		for range 3 {
			time.Sleep(25 * time.Millisecond)
			_, _ = io.WriteString(pw, ": keep-alive\n")
		}
		_, _ = io.WriteString(pw, "data: [DONE]\n\n")
	}()

	var done bool
	err := streamSSEWithIdleTimeout(context.Background(), pr, 60*time.Millisecond, func(_, data string) error {
		if data == "[DONE]" {
			done = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Fehler trotz Keep-Alive: %v", err)
	}
	if !done {
		t.Fatal("[DONE] Event wurde nicht empfangen")
	}
}

func TestApplyRetryJitterAndConfig(t *testing.T) {
	c := NewClient(nil, nil, nil)
	c.RetryJitter = 0.2
	c.jitterRand = func() float64 { return 0.0 }
	if got := c.applyRetryJitter(10*time.Second, 0); got != 8*time.Second {
		t.Fatalf("jitter r=0: got %v, want 8s", got)
	}
	c.jitterRand = func() float64 { return 0.999999 }
	gotHigh := c.applyRetryJitter(10*time.Second, 0)
	if gotHigh < 11990*time.Millisecond || gotHigh > 12*time.Second {
		t.Fatalf("jitter r~1: got %v, want ~12s", gotHigh)
	}
	c.jitterRand = func() float64 { return 0.0 }
	if gotMin := c.applyRetryJitter(10*time.Second, 10*time.Second); gotMin != 10*time.Second {
		t.Fatalf("jitter minWait: got %v, want 10s", gotMin)
	}
	c.RetryJitter = -1
	if gotOff := c.applyRetryJitter(10*time.Second, 0); gotOff != 10*time.Second {
		t.Fatalf("jitter disabled: got %v, want 10s", gotOff)
	}
}

func TestStreamSSEIdleTimeoutIgnoresSlowOnEvent(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("data: a\n\n"))
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		_ = pw.Close()
	}()

	var got []string
	err := streamSSEWithIdleTimeout(context.Background(), pr, 30*time.Millisecond, func(_, data string) error {
		got = append(got, data)
		if data == "a" {
			time.Sleep(60 * time.Millisecond)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Idle-Timeout während langsamer Event-Verarbeitung: %v", err)
	}
	if !slices.Equal(got, []string{"a", "[DONE]"}) {
		t.Fatalf("unerwartete Events: %#v", got)
	}
}

func TestPatientRetryJitterRespectsRetryAfterBelowSchedule(t *testing.T) {
	hooks := core.NewHookRegistry()
	client := NewClient(nil, hooks, nil)
	client.RetryJitter = 0.2
	client.jitterRand = func() float64 { return 0.0 }

	fakeNow := time.Unix(1_700_000_000, 0)
	var slept []time.Duration
	client.Now = func() time.Time { return fakeNow }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		fakeNow = fakeNow.Add(d)
		return nil
	}

	attempts := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		attempts++
		switch attempts {
		case 1, 2:
			return Response{}, &HTTPError{StatusCode: 429, RetryAfter: 55 * time.Second}
		default:
			return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
		}
	})
	if err != nil {
		t.Fatalf("Patient Fehler: %v", err)
	}
	if len(slept) != 1 || slept[0] < 55*time.Second {
		t.Fatalf("Wartezeit unterschritt Retry-After (55s): %v", slept)
	}
}

func TestStreamSSEIdleTimeoutMultiReadGenerations(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for i := range 5 {
			time.Sleep(5 * time.Millisecond)
			_, _ = fmt.Fprintf(pw, "data: ev%d\n\n", i)
		}
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		_ = pw.Close()
	}()

	var got []string
	err := streamSSEWithIdleTimeout(context.Background(), pr, 25*time.Millisecond, func(_, data string) error {
		got = append(got, data)
		if data != "[DONE]" {
			time.Sleep(30 * time.Millisecond)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unerwarteter Idle-Timeout bei mehreren Read-Generationen: %v", err)
	}
	want := []string{"ev0", "ev1", "ev2", "ev3", "ev4", "[DONE]"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestIsolatedRetryRespectsRetryAfterAndPaceFloor(t *testing.T) {
	hooks := core.NewHookRegistry()
	hooks.Before("llm.pace", 0, func(c *core.Call) error {
		c.Result = 1 * time.Second
		return nil
	})
	client := NewClient(nil, hooks, nil)
	client.RetryJitter = 0.2
	client.jitterRand = func() float64 { return 0.0 }

	var slept []time.Duration
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}

	attempts := 0
	_, err := client.isolatedRetry(context.Background(), Request{MaxRetries: 3}, func(_ context.Context) (Response, error) {
		attempts++
		switch attempts {
		case 1, 2:
			return Response{}, &HTTPError{StatusCode: 503, RetryAfter: 55 * time.Second}
		default:
			return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
		}
	})
	if err != nil {
		t.Fatalf("isolatedRetry Fehler: %v", err)
	}
	if len(slept) != 2 || slept[0] != 1*time.Second || slept[1] < 55*time.Second {
		t.Fatalf("unerwartete Wartezeiten: %v (erwartet [1s, >=55s])", slept)
	}
}

type fakeNetTimeoutErr struct{ msg string }

func (e fakeNetTimeoutErr) Error() string   { return e.msg }
func (e fakeNetTimeoutErr) Timeout() bool   { return true }
func (e fakeNetTimeoutErr) Temporary() bool { return true }

func TestDefaultsForReasoningAndRetryBudget(t *testing.T) {
	if DefaultMaxRetryAttempts != 8 {
		t.Fatalf("DefaultMaxRetryAttempts = %d, erwartet 8", DefaultMaxRetryAttempts)
	}
	if DefaultMaxRetryDuration != 15*time.Minute {
		t.Fatalf("DefaultMaxRetryDuration = %s, erwartet 15m", DefaultMaxRetryDuration)
	}
	if DefaultResponseHeaderTimeout != 300*time.Second {
		t.Fatalf("DefaultResponseHeaderTimeout = %s, erwartet 300s", DefaultResponseHeaderTimeout)
	}
	if DefaultSSEIdleTimeout != 300*time.Second {
		t.Fatalf("DefaultSSEIdleTimeout = %s, erwartet 300s", DefaultSSEIdleTimeout)
	}
}

func TestClientConfigOverridesTimeoutsAndRetryBudget(t *testing.T) {
	cfg, err := core.NewConfig(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Save(map[string]any{
		"llm": map[string]any{
			"response_header_timeout_seconds": 180,
			"sse_idle_timeout_seconds":        240,
			"max_retry_attempts":              5,
			"max_retry_duration_seconds":      420,
		},
	}, false); err != nil {
		t.Fatal(err)
	}
	client := NewClient(cfg, core.NewHookRegistry(), nil)

	if got := client.responseHeaderTimeout(); got != 180*time.Second {
		t.Fatalf("responseHeaderTimeout() = %s, erwartet 180s", got)
	}
	if got := client.sseIdleTimeout(); got != 240*time.Second {
		t.Fatalf("sseIdleTimeout() = %s, erwartet 240s", got)
	}
	if got := client.maxRetryAttempts(); got != 5 {
		t.Fatalf("maxRetryAttempts() = %d, erwartet 5", got)
	}
	if got := client.maxRetryDuration(); got != 420*time.Second {
		t.Fatalf("maxRetryDuration() = %s, erwartet 420s", got)
	}

	hc := client.httpClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("httpClient().Transport = %T, erwartet *http.Transport", hc.Transport)
	}
	if tr.ResponseHeaderTimeout != 180*time.Second {
		t.Fatalf("Transport.ResponseHeaderTimeout = %s, erwartet 180s", tr.ResponseHeaderTimeout)
	}
	if hc2 := client.httpClient(); hc2 != hc {
		t.Fatal("httpClient() hätte bei unverändertem Timeout den gecachten Client liefern müssen")
	}

	client.ResponseHeaderTimeout = 45 * time.Second
	hc3 := client.httpClient()
	if tr3 := hc3.Transport.(*http.Transport); tr3.ResponseHeaderTimeout != 45*time.Second {
		t.Fatalf("Transport.ResponseHeaderTimeout nach Struct-Override = %s, erwartet 45s", tr3.ResponseHeaderTimeout)
	}
}

func TestPatientFailsFastOnRetryAfterExceedingBudget(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.RetryJitter = -1
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei Retry-After > Budget nicht schlafen (d=%s)", d)
		return nil
	}

	// 1. Direkter HTTPError mit RawRetryAfter = 1h bei Default-Budget 15m
	calls := 0
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, &HTTPError{
			StatusCode:    http.StatusTooManyRequests,
			RetryAfter:    900 * time.Second,
			RawRetryAfter: 3600 * time.Second,
		}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded, bekam: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, erwartet 1 (Fail-Fast)", calls)
	}

	// 2. HTTP-Header Retry-After: 3600 via readHTTPError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	hc := NewClient(nil, core.NewHookRegistry(), srv.Client())
	hc.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei HTTP Retry-After 3600s > 15m Budget nicht schlafen (d=%s)", d)
		return nil
	}
	_, err = hc.Patient(context.Background(), func(ctx context.Context) (Response, error) {
		return chatAPI(ctx, hc, Request{
			Provider: Provider{Name: "ra", URL: srv.URL, HasKey: true},
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "hi"}},
		})
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded bei HTTP Retry-After 3600, bekam: %v", err)
	}
}

func TestPatientFailsFastOnPermanentQuotaExhaustion(t *testing.T) {
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.RetryJitter = -1
	client.Sleep = func(_ context.Context, d time.Duration) error {
		return nil
	}

	for _, body := range []string{
		`{"error":{"type":"insufficient_quota","message":"You exceeded your current quota"}}`,
		`{"error":{"message":"Quota exceeded for daily quota limit"}}`,
		`{"error":{"message":"Your credit balance is too low to access the API"}}`,
	} {
		calls := 0
		_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
			calls++
			return Response{}, &HTTPError{StatusCode: http.StatusTooManyRequests, Body: body}
		})
		if err == nil || calls != 1 {
			t.Fatalf("permanente Quota-Erschöpfung (%s) muss nach 1 Versuch abbrechen (calls=%d, err=%v)", body, calls, err)
		}
	}

	// Transientes RPM-429 darf weiterhin wiederholt werden.
	calls := 0
	res, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		if calls == 1 {
			return Response{}, &HTTPError{
				StatusCode: http.StatusTooManyRequests,
				Body:       `{"error":{"message":"Quota exceeded for quota metric 'requests per minute'"}}`,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
	})
	if err != nil || calls != 2 || res.Message.Text() != "ok" {
		t.Fatalf("transientes RPM-429 hätte wiederholt werden müssen: calls=%d, res=%+v, err=%v", calls, res, err)
	}
}

func TestPatientLimitsLocalPreFirstTokenTimeouts(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.RetryJitter = -1
	client.Now = func() time.Time { return now }
	var slept []time.Duration
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}

	calls := 0
	_, err := client.Patient(context.Background(), func(context.Context) (Response, error) {
		calls++
		return Response{}, fakeNetTimeoutErr{msg: "net/http: timeout awaiting response headers"}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded nach lokalen Timeouts, bekam: %v", err)
	}
	if calls != DefaultMaxLocalTimeoutRetries+1 {
		t.Fatalf("calls = %d, erwartet %d", calls, DefaultMaxLocalTimeoutRetries+1)
	}
	wantSleeps := []time.Duration{DefaultLocalTimeoutRetryWait}
	if !slices.Equal(slept, wantSleeps) {
		t.Fatalf("Schlafzeiten bei lokalen Timeouts = %v, erwartet %v (kein 60s/300s/900s Backoff)", slept, wantSleeps)
	}
}

func TestPatientFailsFastOnHTTPDateRetryAfter(t *testing.T) {
	future := time.Now().UTC().Add(2 * time.Hour).Format(http.TimeFormat)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", future)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	hc := NewClient(nil, core.NewHookRegistry(), srv.Client())
	hc.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei HTTP-Datum Retry-After > 15m Budget nicht schlafen (d=%s)", d)
		return nil
	}
	_, err := hc.Patient(context.Background(), func(ctx context.Context) (Response, error) {
		return chatAPI(ctx, hc, Request{
			Provider: Provider{Name: "ra-date", URL: srv.URL, HasKey: true},
			Model:    "m",
			Messages: []Message{{Role: "user", Content: "hi"}},
		})
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded bei HTTP-Datum Retry-After, bekam: %v", err)
	}
}

func TestChatAPIMetadataOnlySSETimeoutStaysLocalTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	client := NewClient(nil, core.NewHookRegistry(), srv.Client())
	client.SSEIdleTimeout = 40 * time.Millisecond

	_, err := chatAPI(context.Background(), client, Request{
		Provider: Provider{Name: "meta", URL: srv.URL, HasKey: true},
		Model:    "m",
		Messages: []Message{{Role: "user", Content: "hi"}},
	})
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrLocalTimeout) {
		t.Fatalf("erwartet ErrUnavailable+ErrLocalTimeout bei Timeout nach reinem Metadaten-Event, bekam: %v", err)
	}
	if errors.Is(err, ErrStreamLost) {
		t.Fatalf("Timeout vor erstem Inhaltstoken darf kein ErrStreamLost sein: %v", err)
	}
}

func TestPatientFailsFastOnHugeRetryAfterWithoutOverflow(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	client := NewClient(nil, core.NewHookRegistry(), nil)
	client.Now = func() time.Time { return now }
	client.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei riesigem Retry-After nicht schlafen (d=%s)", d)
		return nil
	}

	calls := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls++
		// Simuliere > 1s Request-Laufzeit, sodass elapsed + 9223372036s überlaufen würde.
		now = now.Add(2 * time.Second)
		capped, raw := parseRetryAfterHeader("999999999999", now)
		return Response{}, &HTTPError{
			StatusCode:    http.StatusTooManyRequests,
			Body:          "rate limit exceeded",
			RetryAfter:    capped,
			RawRetryAfter: raw,
		}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded trotz riesigem Retry-After, bekam: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, erwartet 1", calls)
	}
}

func TestPatientRetriesDailyLimitWhenRetryAfterFitsBudget(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	hooks := core.NewHookRegistry()
	var waitingWaits []time.Duration
	hooks.After("llm.waiting", 0, func(c *core.Call) error {
		if len(c.Args) > 0 {
			if d, ok := c.Args[0].(time.Duration); ok {
				waitingWaits = append(waitingWaits, d)
			}
		}
		return nil
	})
	client := NewClient(nil, hooks, nil)
	client.MaxRetryAttempts = 2
	client.Now = func() time.Time { return now }
	client.RetryJitter = -1
	var slept []time.Duration
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		now = now.Add(d)
		return nil
	}

	// Auch bei MaxRetryAttempts=2 und kombiniertem Text ("exceeded your current quota for the daily limit")
	// wartet Patient bereits vor dem ersten Retry auf Retry-After, statt den letzten Versuch sofort zu verbrennen.
	resetAt := now.Add(30 * time.Second)
	calls := 0
	resp, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls++
		if now.Before(resetAt) {
			return Response{}, &HTTPError{
				StatusCode:    http.StatusTooManyRequests,
				Body:          "You exceeded your current quota for the daily limit; resets shortly",
				RetryAfter:    30 * time.Second,
				RawRetryAfter: 30 * time.Second,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "ok"}}, nil
	})
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("erwartet Erfolg nach Retry-After trotz daily-limit-Text bei MaxRetryAttempts=2, bekam resp=%+v err=%v", resp, err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, erwartet 2", calls)
	}
	if len(slept) != 1 || slept[0] != 30*time.Second {
		t.Fatalf("slept = %v, erwartet [30s]", slept)
	}
	if len(waitingWaits) != 1 || waitingWaits[0] != 30*time.Second {
		t.Fatalf("llm.waiting = %v, erwartet [30s]", waitingWaits)
	}

	// Gegentest: Tageslimit mit Retry-After > Budget bricht sofort ab.
	client2 := NewClient(nil, core.NewHookRegistry(), nil)
	client2.Now = func() time.Time { return now }
	client2.Sleep = func(_ context.Context, d time.Duration) error {
		t.Fatalf("darf bei daily limit mit Retry-After > Budget nicht schlafen (d=%s)", d)
		return nil
	}
	_, err = client2.Patient(context.Background(), func(_ context.Context) (Response, error) {
		return Response{}, &HTTPError{
			StatusCode:    http.StatusTooManyRequests,
			Body:          "daily limit reached",
			RetryAfter:    maxWaitDuration(),
			RawRetryAfter: 2 * time.Hour,
		}
	})
	if !errors.Is(err, ErrRetryBudgetExceeded) {
		t.Fatalf("erwartet ErrRetryBudgetExceeded bei daily limit + 2h Retry-After, bekam: %v", err)
	}

	// Auch bei MaxRetryDuration=30m, MaxRetryAttempts=2 und Retry-After=1200s (> 900s Cap)
	// wartet Patient volle 1200s bis zum Reset, statt nach 900s den letzten Versuch zu verbrennen.
	now3 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	resetAt3 := now3.Add(1200 * time.Second)
	client3 := NewClient(nil, core.NewHookRegistry(), nil)
	client3.MaxRetryDuration = 30 * time.Minute
	client3.MaxRetryAttempts = 2
	client3.jitterRand = func() float64 { return 0.5 } // Standard-Jitter aktiv (Faktor 1.0)
	client3.Now = func() time.Time { return now3 }
	var slept3 []time.Duration
	client3.Sleep = func(_ context.Context, d time.Duration) error {
		slept3 = append(slept3, d)
		now3 = now3.Add(d)
		return nil
	}
	calls3 := 0
	resp3, err := client3.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls3++
		if now3.Before(resetAt3) {
			return Response{}, &HTTPError{
				StatusCode:    http.StatusTooManyRequests,
				Body:          "daily limit reached",
				RetryAfter:    maxWaitDuration(),
				RawRetryAfter: 1200 * time.Second,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "after-reset"}}, nil
	})
	if err != nil || resp3.Message.Content != "after-reset" {
		t.Fatalf("erwartet Erfolg nach 1200s Reset-Wartezeit, bekam resp=%+v err=%v", resp3, err)
	}
	if calls3 != 2 || len(slept3) != 1 || slept3[0] != 1200*time.Second {
		t.Fatalf("calls=%d slept=%v, erwartet calls=2 slept=[20m0s]", calls3, slept3)
	}

	// Auch bei aktivem Standard-Jitter, unbegrenztem Zeitbudget (MaxRetryDuration=-1) und MaxRetryAttempts=2
	// unterschreitet Patient bei Zeitfenster-Quota nicht die 1200s bis zum Reset (kein 900s-Cap durch Jitter).
	now4 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	resetAt4 := now4.Add(1200 * time.Second)
	client4 := NewClient(nil, core.NewHookRegistry(), nil)
	client4.MaxRetryDuration = -1
	client4.MaxRetryAttempts = 2
	client4.jitterRand = func() float64 { return 0 } // minimaler Jitter-Faktor (0.8)
	client4.Now = func() time.Time { return now4 }
	var slept4 []time.Duration
	client4.Sleep = func(_ context.Context, d time.Duration) error {
		slept4 = append(slept4, d)
		now4 = now4.Add(d)
		return nil
	}
	calls4 := 0
	resp4, err := client4.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls4++
		if now4.Before(resetAt4) {
			return Response{}, &HTTPError{
				StatusCode:    http.StatusTooManyRequests,
				Body:          "weekly limit reached",
				RetryAfter:    maxWaitDuration(),
				RawRetryAfter: 1200 * time.Second,
			}
		}
		return Response{Message: Message{Role: "assistant", Content: "after-unlimited-reset"}}, nil
	})
	if err != nil || resp4.Message.Content != "after-unlimited-reset" {
		t.Fatalf("erwartet Erfolg nach 1200s Reset-Wartezeit bei MaxRetryDuration=-1, bekam resp=%+v err=%v", resp4, err)
	}
	if calls4 != 2 || len(slept4) != 1 || slept4[0] != 1200*time.Second {
		t.Fatalf("calls=%d slept=%v, erwartet calls=2 slept=[20m0s]", calls4, slept4)
	}
}

func TestPatientAbortsImmediatelyOnKimi5HourQuotaWithoutRetryAfter(t *testing.T) {
	client := NewClient(nil, nil, nil)
	client.MaxRetryAttempts = 3
	sleeps := 0
	client.Sleep = func(_ context.Context, _ time.Duration) error {
		sleeps++
		return nil
	}
	calls := 0
	_, err := client.Patient(context.Background(), func(_ context.Context) (Response, error) {
		calls++
		return Response{}, &HTTPError{
			StatusCode: http.StatusTooManyRequests,
			Body:       `{"error":{"message":"You've reached your 5-hour usage limit. Your quota will reset when the current 5-hour window ends.","type":"exceeded_current_quota_error"}}`,
		}
	})
	if err == nil {
		t.Fatal("erwartete 429-Fehler bei Kimi-5h-Quota")
	}
	if calls != 1 || sleeps != 0 {
		t.Fatalf("erwartete sofortigen Abbruch ohne Retry/Sleep, bekam calls=%d sleeps=%d err=%v", calls, sleeps, err)
	}
}

func TestNormalizeModelIDAndPresetRegisterUnregister(t *testing.T) {
	cases := map[string]string{
		"anthropic/claude-sonnet-4-20250514": "claude-sonnet-4",
		"openai/gpt-5-2026-01-15":            "gpt-5",
		"gpt-5-99999999":                     "gpt-5-99999999",
		"  ":                                 "",
	}
	for in, want := range cases {
		if got := NormalizeModelID(in); got != want {
			t.Fatalf("NormalizeModelID(%q) = %q, erwartet %q", in, got, want)
		}
	}

}
