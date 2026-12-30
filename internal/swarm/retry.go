// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/ankit373/hydra/internal/executor"
)

// retryPolicy is how long a head waits before asking again after a
// transient failure. The count comes from Options.Retries.
type retryPolicy struct {
	BaseDelay      time.Duration
	RateLimitDelay time.Duration // base for a 429, which needs longer to clear
	MaxDelay       time.Duration
	Multiplier     float64
	Jitter         float64 // ±fraction, so heads hit by one outage do not retry in step
}

// defaultRetryPolicy is 500ms doubling to 10s, ±20%, and 2s for a 429.
var defaultRetryPolicy = retryPolicy{
	BaseDelay:      500 * time.Millisecond,
	RateLimitDelay: 2 * time.Second,
	MaxDelay:       10 * time.Second,
	Multiplier:     2,
	Jitter:         0.2,
}

// DefaultRetries is the --swarm-retries default: three attempts in all.
const DefaultRetries = 2

// Indirected so tests run without waiting or randomness.
var (
	retryJitter = rand.Float64
	retrySleep  = sleepCtx
)

// retryable is a head that was busy rather than broken. Auth failures, local
// errors, timeouts and cancellations are never asked again.
func retryable(err error) bool {
	var se *executor.StatusError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// delay is the wait before retry n (0-based). A Retry-After longer than the
// computed wait replaces it; one longer than MaxDelay means give up, since
// the fan-out has other heads and should not stall on this one.
func (p retryPolicy) delay(n int, err error) (time.Duration, bool) {
	var se *executor.StatusError
	errors.As(err, &se)
	base := p.BaseDelay
	if se != nil && se.Code == http.StatusTooManyRequests {
		base = p.RateLimitDelay
	}
	d := time.Duration(float64(base) * math.Pow(p.Multiplier, float64(n)))
	d = min(d, p.MaxDelay)
	d = time.Duration(float64(d) * (1 + p.Jitter*(2*retryJitter()-1)))
	if se != nil && se.RetryAfter > d {
		if se.RetryAfter > p.MaxDelay {
			return 0, false
		}
		d = se.RetryAfter
	}
	return d, true
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// executeWithRetry runs one head, asking again up to retries times while it
// fails transiently. Every wait shares ctx, so the per-head deadline bounds
// the whole sequence. A cut-short wait keeps the last failure alongside the
// context error.
func executeWithRetry(ctx context.Context, exec executor.Executor, req executor.Request,
	retries int, a *Attempt) (*executor.Response, error) {
	for n := 0; ; n++ {
		resp, err := exec.Execute(ctx, req)
		if err == nil || n >= retries || !retryable(err) {
			return resp, err
		}
		d, ok := defaultRetryPolicy.delay(n, err)
		if !ok {
			return nil, err
		}
		if serr := retrySleep(ctx, d); serr != nil {
			return nil, errors.Join(serr, err)
		}
		a.Retries++
		a.RetryDelays = append(a.RetryDelays, d)
	}
}
