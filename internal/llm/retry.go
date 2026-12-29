package llm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func (c *Client) Patient(ctx context.Context, fn func(context.Context) (Response, error)) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := core.Now(c.Now)
	maxDuration := c.maxRetryDuration()
	parentCtx := ctx
	if maxDuration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxDuration)
		defer cancel()
	}
	localTimeouts := 0
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return Response{}, mapRetryBudgetErr(parentCtx, ctx, maxDuration > 0, err)
		}

		res, err := fn(ctx)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return Response{}, mapRetryBudgetErr(parentCtx, ctx, maxDuration > 0, ctx.Err())
		}
		if errors.Is(err, ErrStreamLost) || !IsUnavailable(err) || isPermanentQuotaError(err) {
			return Response{}, err
		}

		maxAttempts := c.maxRetryAttempts()
		if maxAttempts > 0 && attempt+1 >= maxAttempts {
			return Response{}, fmt.Errorf("%w (maxAttempts=%d): %w", ErrRetryBudgetExceeded, maxAttempts, err)
		}

		elapsed := core.Now(c.Now).Sub(start)
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode == http.StatusTooManyRequests {
			if reqRA := requestedRetryAfter(httpErr); reqRA > 0 && exceedsDurationBudget(elapsed, reqRA, maxDuration) {
				return Response{}, fmt.Errorf("%w (retryAfter=%s, maxDuration=%s): %w", ErrRetryBudgetExceeded, reqRA, maxDuration, err)
			}
		}

		localTimeout := isLocalTimeoutError(err)
		if localTimeout {
			localTimeouts++
			if DefaultMaxLocalTimeoutRetries >= 0 && localTimeouts > DefaultMaxLocalTimeoutRetries {
				return Response{}, fmt.Errorf("%w (localTimeoutRetries=%d): %w", ErrRetryBudgetExceeded, DefaultMaxLocalTimeoutRetries, err)
			}
		}

		wait, minWait := c.computePatientWait(attempt, localTimeout, localTimeouts, httpErr, maxDuration, elapsed)

		if retryErr := c.paceAndSleepPatient(parentCtx, ctx, start, maxDuration, attempt, wait, minWait, err); retryErr != nil {
			return Response{}, retryErr
		}
	}
}

func (c *Client) paceAndSleepPatient(parentCtx, ctx context.Context, start time.Time, maxDuration time.Duration, attempt int, wait, minWait time.Duration, cause error) error {
	hasBudget := maxDuration > 0
	paceRes, paceErr := c.Hooks.InvokeContext(ctx, core.HookLLMPace, func(_ context.Context, _ *core.Call) (any, error) {
		return true, nil
	}, attempt+1, wait, cause)
	if paceErr != nil {
		return mapRetryBudgetErr(parentCtx, ctx, hasBudget, paceErr)
	}
	if cont, ok := paceRes.(bool); ok && !cont {
		return cause
	}
	if customWait, ok := paceRes.(time.Duration); ok && customWait >= 0 {
		wait = max(customWait, minWait)
	}
	if attempt >= 1 || wait > 0 {
		_, waitErr := c.Hooks.InvokeContext(ctx, core.HookLLMWaiting, func(_ context.Context, _ *core.Call) (any, error) {
			return nil, nil
		}, wait, cause, attempt+1)
		if waitErr != nil {
			return mapRetryBudgetErr(parentCtx, ctx, hasBudget, waitErr)
		}
	}
	if exceedsDurationBudget(core.Now(c.Now).Sub(start), wait, maxDuration) {
		return fmt.Errorf("%w (maxDuration=%s): %w", ErrRetryBudgetExceeded, maxDuration, cause)
	}
	if wait > 0 {
		if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
			return mapRetryBudgetErr(parentCtx, ctx, hasBudget, sleepErr)
		}
	}
	return nil
}

func (c *Client) computePatientWait(attempt int, localTimeout bool, localTimeouts int, httpErr *HTTPError, maxDuration, elapsed time.Duration) (time.Duration, time.Duration) {
	wait := waitForAttempt(attempt, elapsed)
	if localTimeout {
		if localTimeouts <= 1 {
			wait = 0
		} else {
			wait = DefaultLocalTimeoutRetryWait
		}
	}
	minWait := time.Duration(0)
	// Bestehender Patient-Vertrag (TestPatientCapsRetryAfterAtMaxWait): bei generischem 429
	// bleibt attempt==0 Sofort-Retry (0s) und Retry-After wird auf maxWaitDuration() (900s) gekappt.
	// Bei Zeitfenster-Quotas mit angekündigtem Reset (Retry-After > 0) gilt der ungekürzte
	// Headerwert (auch bei unbegrenztem Zeitbudget) bereits ab attempt==0 als Untergrenze,
	// damit der letzte Versuch nicht vor dem Reset verbraucht wird.
	if retryAfter := effectiveRetryAfter(httpErr, attempt); retryAfter > 0 {
		minWait = retryAfter
		wait = max(wait, retryAfter)
	}
	baseWait := wait
	wait = c.applyRetryJitter(wait, minWait)
	if maxDuration > 0 {
		if remaining := maxDuration - elapsed; remaining >= minWait && baseWait <= remaining && wait > remaining {
			wait = baseWait
		}
	}

	return wait, minWait
}

func effectiveRetryAfter(httpErr *HTTPError, attempt int) time.Duration {
	if httpErr == nil {
		return 0
	}
	quotaWindow := isQuotaWindowError(httpErr)
	if attempt < 1 && !quotaWindow {
		return 0
	}
	retryAfter := httpErr.RetryAfter
	if quotaWindow {
		retryAfter = requestedRetryAfter(httpErr)
	}
	if retryAfter <= 0 {
		return 0
	}
	if !quotaWindow {
		return clampToMaxWait(retryAfter)
	}
	return retryAfter
}

func clampToMaxWait(d time.Duration) time.Duration {
	if maxWait := maxWaitDuration(); maxWait > 0 && d > maxWait {
		return maxWait
	}
	return d
}

func effectiveMaxRetries(maxRetries int) int {
	if maxRetries < 0 {
		return 0
	}
	if maxRetries == 0 {
		return 1
	}
	return maxRetries
}

func isTooManyRequestsError(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode == http.StatusTooManyRequests
}

func cloneHTTPErrorWithCode(httpErr *HTTPError) *HTTPError {
	if httpErr == nil {
		return nil
	}
	cp := *httpErr
	cp.Code = cp.SanitizedCode()
	return &cp
}

func isolatedRetryWait(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	shift := min(attempt-1, 6)
	wait := 100 * time.Millisecond << uint(shift)
	if wait > 5*time.Second {
		return 5 * time.Second
	}
	return wait
}

func resolveIsolatedContextError(ctxErr, callErr error, lastHTTPError *HTTPError) (error, bool) {
	if errors.Is(ctxErr, context.Canceled) || errors.Is(callErr, context.Canceled) {
		return context.Canceled, true
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(callErr, context.DeadlineExceeded) {
		if lastHTTPError != nil {
			return lastHTTPError, true
		}
		if ctxErr != nil {
			return ctxErr, true
		}
		return callErr, true
	}
	return nil, false
}

func (c *Client) isolatedRetry(ctx context.Context, req Request, fn func(context.Context) (Response, error)) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	maxRetries := effectiveMaxRetries(req.MaxRetries)
	var lastHTTPError *HTTPError

	for attempt := 0; ; attempt++ {
		if resolved, done := resolveIsolatedContextError(ctx.Err(), nil, lastHTTPError); done {
			return Response{}, resolved
		}

		res, err := fn(ctx)
		if err == nil {
			return res, nil
		}

		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr != nil {
			sanitized := cloneHTTPErrorWithCode(httpErr)
			lastHTTPError = sanitized
			if directHTTP, ok := err.(*HTTPError); ok && directHTTP != nil { //nolint:errorlint // intentionally replace only unwrapped *HTTPError
				err = sanitized
			}
		}

		if resolved, done := resolveIsolatedContextError(ctx.Err(), err, lastHTTPError); done {
			return Response{}, resolved
		}
		if isTooManyRequestsError(err) || errors.Is(err, ErrStreamLost) || !IsUnavailable(err) {
			return Response{}, err
		}
		if attempt >= maxRetries {
			return Response{}, err
		}

		wait := isolatedRetryWait(attempt)
		minWait := time.Duration(0)
		if httpErr != nil && httpErr.RetryAfter > 0 && attempt >= 1 {
			minWait = clampToMaxWait(httpErr.RetryAfter)
			wait = max(wait, minWait)
		}
		wait = c.applyRetryJitter(wait, minWait)
		paceRes, paceErr := c.Hooks.InvokeContext(ctx, core.HookLLMPace, func(_ context.Context, _ *core.Call) (any, error) {
			return true, nil
		}, attempt+1, wait, err)
		if paceErr != nil {
			return Response{}, resolveOrKeepIsolatedError(ctx.Err(), paceErr, lastHTTPError)
		}
		if cont, ok := paceRes.(bool); ok && !cont {
			return Response{}, err
		}
		if customWait, ok := paceRes.(time.Duration); ok && customWait >= 0 {
			wait = max(customWait, minWait)
		}

		_, waitErr := c.Hooks.InvokeContext(ctx, core.HookLLMWaiting, func(_ context.Context, _ *core.Call) (any, error) {
			return nil, nil
		}, wait, err, attempt+1)
		if waitErr != nil {
			return Response{}, resolveOrKeepIsolatedError(ctx.Err(), waitErr, lastHTTPError)
		}

		if wait > 0 {
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return Response{}, resolveOrKeepIsolatedError(ctx.Err(), sleepErr, lastHTTPError)
			}
		}
	}
}

func resolveOrKeepIsolatedError(ctxErr, fallback error, lastHTTPError *HTTPError) error {
	if resolved, done := resolveIsolatedContextError(ctxErr, fallback, lastHTTPError); done {
		return resolved
	}
	return fallback
}

func mapRetryBudgetErr(parentCtx, retryCtx context.Context, hasBudget bool, err error) error {
	if err == nil {
		return nil
	}
	if hasBudget && parentCtx.Err() == nil && errors.Is(retryCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s", ErrRetryBudgetExceeded, err.Error())
	}
	return err
}

func requestedRetryAfter(httpErr *HTTPError) time.Duration {
	if httpErr == nil {
		return 0
	}
	if httpErr.RawRetryAfter > httpErr.RetryAfter {
		return httpErr.RawRetryAfter
	}
	return httpErr.RetryAfter
}

func isLocalTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrLocalTimeout) {
		return true
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil && netErr.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func exceedsDurationBudget(elapsed, needed, maxDuration time.Duration) bool {
	if maxDuration <= 0 {
		return false
	}
	if elapsed < 0 {
		elapsed = 0
	}
	remaining := maxDuration - elapsed
	if needed <= 0 {
		return remaining < 0
	}
	return remaining <= 0 || needed > remaining
}

func isQuotaWindowError(httpErr *HTTPError) bool {
	if httpErr == nil || httpErr.StatusCode != http.StatusTooManyRequests {
		return false
	}
	body := strings.ToLower(httpErr.Body)
	if body == "" {
		return false
	}
	for _, marker := range []string{
		"exceeded your current quota",
		"exceeded_current_quota_error",
		"5-hour usage limit",
		"requests per day",
		"limit_requests_per_day",
		"daily quota",
		"daily limit",
		"weekly quota",
		"weekly limit",
	} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

func isPermanentQuotaError(err error) bool {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr == nil || httpErr.StatusCode != http.StatusTooManyRequests {
		return false
	}
	body := strings.ToLower(httpErr.Body)
	if body == "" {
		return false
	}
	for _, marker := range []string{
		"insufficient_quota",
		"credit balance is too low",
	} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	// Zeitfenster-/Kontingent-Quotas (inkl. "exceeded your current quota" für
	// Tages-/Wochenlimits) können kurz vor dem Reset einen positiven Retry-After-Header
	// tragen, der noch ins Budget passt. Ohne positiven Retry-After sofort abbrechen;
	// mit positivem Retry-After entscheidet der Budgetvergleich.
	if isQuotaWindowError(httpErr) {
		return requestedRetryAfter(httpErr) <= 0
	}
	return false
}

func (c *Client) lookupConfigFloat(key string) (float64, bool) {
	if c == nil {
		return 0, false
	}
	cfg := core.ResolveConfig(c.Config, nil)
	if cfg == nil {
		return 0, false
	}
	for _, path := range [][]string{{"llm", key}, {key}} {
		raw, ok := cfg.Get(path...)
		if !ok || raw == nil {
			continue
		}
		if v, valid := configFloat64(raw); valid {
			return v, true
		}
	}
	return 0, false
}

func (c *Client) maxRetryAttempts() int {
	if c == nil {
		return DefaultMaxRetryAttempts
	}
	if c.MaxRetryAttempts < 0 {
		return 0
	}
	if c.MaxRetryAttempts > 0 {
		return c.MaxRetryAttempts
	}
	if v, ok := c.lookupConfigFloat("max_retry_attempts"); ok {
		if v <= 0 {
			return 0
		}
		return int(v)
	}
	return DefaultMaxRetryAttempts
}

func (c *Client) resolveDurationSetting(override time.Duration, key string, fallback time.Duration) time.Duration {
	if c == nil {
		return fallback
	}
	if override < 0 {
		return 0
	}
	if override > 0 {
		return override
	}
	if secs, ok := c.lookupConfigFloat(key); ok {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs * float64(time.Second))
	}
	return fallback
}

func (c *Client) maxRetryDuration() time.Duration {
	var override time.Duration
	if c != nil {
		override = c.MaxRetryDuration
	}
	return c.resolveDurationSetting(override, "max_retry_duration_seconds", DefaultMaxRetryDuration)
}

func (c *Client) responseHeaderTimeout() time.Duration {
	var override time.Duration
	if c != nil {
		override = c.ResponseHeaderTimeout
	}
	return c.resolveDurationSetting(override, "response_header_timeout_seconds", DefaultResponseHeaderTimeout)
}

func (c *Client) sseIdleTimeout() time.Duration {
	var override time.Duration
	if c != nil {
		override = c.SSEIdleTimeout
	}
	return c.resolveDurationSetting(override, "sse_idle_timeout_seconds", DefaultSSEIdleTimeout)
}

func (c *Client) retryJitter() float64 {
	if c == nil {
		return DefaultRetryJitter
	}
	if c.RetryJitter < 0 {
		return 0
	}
	if c.RetryJitter > 0 {
		return min(c.RetryJitter, 1)
	}
	cfg := core.ResolveConfig(c.Config, nil)
	if cfg == nil {
		return DefaultRetryJitter
	}
	for _, path := range [][]string{{"llm", "retry_jitter"}, {"retry_jitter"}} {
		raw, ok := cfg.Get(path...)
		if !ok || raw == nil {
			continue
		}
		v, valid := configFloat64(raw)
		if !valid {
			continue
		}
		if v <= 0 {
			return 0
		}
		return min(v, 1)
	}
	return DefaultRetryJitter
}

func (c *Client) applyRetryJitter(wait, minWait time.Duration) time.Duration {
	if wait <= 0 {
		return 0
	}
	jitter := c.retryJitter()
	if jitter <= 0 {
		return wait
	}
	randFn := rand.Float64
	if c != nil && c.jitterRand != nil {
		randFn = c.jitterRand
	}
	r := randFn()
	if r < 0 {
		r = 0
	} else if r >= 1 {
		r = math.Nextafter(1, 0)
	}
	factor := 1.0 + (2.0*r-1.0)*jitter
	jittered := time.Duration(float64(wait) * factor)
	if maxWait := maxWaitDuration(); maxWait > 0 && minWait <= maxWait && jittered > maxWait {
		jittered = maxWait
	}
	if jittered < minWait {
		jittered = minWait
	}
	return jittered
}

func configFloat64(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case float32:
		f := float64(v)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
}

// FormatWaitReason fasst einen Retry-Ausloeser kompakt fuer Status- und Progress-Anzeigen zusammen.
func FormatWaitReason(err error) string {
	if err == nil {
		return "Retry"
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode > 0 {
		return fmt.Sprintf("HTTP %d", httpErr.StatusCode)
	}
	if errors.Is(err, ErrLocalTimeout) {
		return "Timeout"
	}
	if errors.Is(err, ErrUnavailable) {
		return "Unavailable"
	}
	return "Fehler"
}
