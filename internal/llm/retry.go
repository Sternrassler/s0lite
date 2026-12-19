package llm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func (c *Client) Patient(ctx context.Context, fn func(context.Context) (Response, error)) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := c.now()
	maxDuration := DefaultMaxRetryDuration
	if c != nil {
		if c.MaxRetryDuration > 0 {
			maxDuration = c.MaxRetryDuration
		} else if c.MaxRetryDuration < 0 {
			maxDuration = 0
		}
	}
	parentCtx := ctx
	if maxDuration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxDuration)
		defer cancel()
	}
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
		if errors.Is(err, ErrStreamLost) || !IsUnavailable(err) {
			return Response{}, err
		}

		maxAttempts := DefaultMaxRetryAttempts
		if c != nil {
			if c.MaxRetryAttempts > 0 {
				maxAttempts = c.MaxRetryAttempts
			} else if c.MaxRetryAttempts < 0 {
				maxAttempts = 0
			}
		}
		if maxAttempts > 0 && attempt+1 >= maxAttempts {
			return Response{}, fmt.Errorf("%w (maxAttempts=%d): %w", ErrRetryBudgetExceeded, maxAttempts, err)
		}

		elapsed := c.now().Sub(start)
		wait := WaitForAttempt(attempt, elapsed)
		minWait := time.Duration(0)
		// Bestehender Patient-Vertrag (TestPatientCapsRetryAfterAtMaxWait): attempt==0 bleibt Sofort-Retry (0s),
		// ab attempt>=1 gilt Retry-After als Untergrenze bis maxWaitDuration() (900s).
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.RetryAfter > 0 && attempt >= 1 {
			retryAfter := httpErr.RetryAfter
			if maxWait := maxWaitDuration(); maxWait > 0 && retryAfter > maxWait {
				retryAfter = maxWait
			}
			minWait = retryAfter
			if retryAfter > wait {
				wait = retryAfter
			}
		}
		wait = c.applyRetryJitter(wait, minWait)

		paceRes, paceErr := c.hooks().InvokeContext(ctx, "llm.pace", func(_ context.Context, _ *core.Call) (any, error) {
			return true, nil
		}, attempt+1, wait, err)
		if paceErr != nil {
			return Response{}, mapRetryBudgetErr(parentCtx, ctx, maxDuration > 0, paceErr)
		}
		if cont, ok := paceRes.(bool); ok && !cont {
			return Response{}, err
		}
		if customWait, ok := paceRes.(time.Duration); ok && customWait >= 0 {
			wait = customWait
			if minWait > 0 && wait < minWait {
				wait = minWait
			}
		}

		if attempt >= 1 {
			_, waitErr := c.hooks().InvokeContext(ctx, "llm.waiting", func(_ context.Context, _ *core.Call) (any, error) {
				return nil, nil
			}, wait, err, attempt+1)
			if waitErr != nil {
				return Response{}, mapRetryBudgetErr(parentCtx, ctx, maxDuration > 0, waitErr)
			}
		}

		elapsed = c.now().Sub(start)
		if maxDuration > 0 && elapsed+wait > maxDuration {
			return Response{}, fmt.Errorf("%w (maxDuration=%s): %w", ErrRetryBudgetExceeded, maxDuration, err)
		}

		if wait > 0 {
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return Response{}, mapRetryBudgetErr(parentCtx, ctx, maxDuration > 0, sleepErr)
			}
		}
	}
}

// Patient verwendet DefaultClient.Patient.
func Patient(ctx context.Context, fn func(context.Context) (Response, error)) (Response, error) {
	return DefaultClient.Patient(ctx, fn)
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
	shift := attempt - 1
	if shift > 6 {
		shift = 6
	}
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
			if directHTTP, ok := err.(*HTTPError); ok && directHTTP != nil {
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
			retryAfter := httpErr.RetryAfter
			if maxWait := maxWaitDuration(); maxWait > 0 && retryAfter > maxWait {
				retryAfter = maxWait
			}
			minWait = retryAfter
			if retryAfter > wait {
				wait = retryAfter
			}
		}
		wait = c.applyRetryJitter(wait, minWait)
		paceRes, paceErr := c.hooks().InvokeContext(ctx, "llm.pace", func(_ context.Context, _ *core.Call) (any, error) {
			return true, nil
		}, attempt+1, wait, err)
		if paceErr != nil {
			if resolved, done := resolveIsolatedContextError(ctx.Err(), paceErr, lastHTTPError); done {
				return Response{}, resolved
			}
			return Response{}, paceErr
		}
		if cont, ok := paceRes.(bool); ok && !cont {
			return Response{}, err
		}
		if customWait, ok := paceRes.(time.Duration); ok && customWait >= 0 {
			wait = customWait
			if minWait > 0 && wait < minWait {
				wait = minWait
			}
		}

		_, waitErr := c.hooks().InvokeContext(ctx, "llm.waiting", func(_ context.Context, _ *core.Call) (any, error) {
			return nil, nil
		}, wait, err, attempt+1)
		if waitErr != nil {
			if resolved, done := resolveIsolatedContextError(ctx.Err(), waitErr, lastHTTPError); done {
				return Response{}, resolved
			}
			return Response{}, waitErr
		}

		if wait > 0 {
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				if resolved, done := resolveIsolatedContextError(ctx.Err(), sleepErr, lastHTTPError); done {
					return Response{}, resolved
				}
				return Response{}, sleepErr
			}
		}
	}
}

func mapRetryBudgetErr(parentCtx, retryCtx context.Context, hasBudget bool, err error) error {
	if err == nil {
		return nil
	}
	if hasBudget && parentCtx.Err() == nil && errors.Is(retryCtx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrRetryBudgetExceeded, err)
	}
	return err
}

func (c *Client) sseIdleTimeout() time.Duration {
	if c != nil {
		if c.SSEIdleTimeout < 0 {
			return 0
		}
		if c.SSEIdleTimeout > 0 {
			return c.SSEIdleTimeout
		}
		if cfg := c.config(); cfg != nil {
			for _, path := range [][]string{{"llm", "sse_idle_timeout_seconds"}, {"sse_idle_timeout_seconds"}} {
				if raw, ok := cfg.Get(path...); ok && raw != nil {
					if secs, valid := configFloat64(raw); valid {
						if secs <= 0 {
							return 0
						}
						return time.Duration(secs * float64(time.Second))
					}
				}
			}
		}
	}
	return DefaultSSEIdleTimeout
}

func (c *Client) retryJitter() float64 {
	if c != nil {
		if c.RetryJitter < 0 {
			return 0
		}
		if c.RetryJitter > 0 {
			if c.RetryJitter > 1 {
				return 1
			}
			return c.RetryJitter
		}
		if cfg := c.config(); cfg != nil {
			for _, path := range [][]string{{"llm", "retry_jitter"}, {"retry_jitter"}} {
				if raw, ok := cfg.Get(path...); ok && raw != nil {
					if v, valid := configFloat64(raw); valid {
						if v <= 0 {
							return 0
						}
						if v > 1 {
							return 1
						}
						return v
					}
				}
			}
		}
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
	if jittered < minWait {
		jittered = minWait
	}
	if maxWait := maxWaitDuration(); maxWait > 0 && jittered > maxWait {
		jittered = maxWait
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
