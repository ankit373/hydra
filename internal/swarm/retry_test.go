// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/testutil"
)

// scriptedExecutor fails with each error in turn, then answers.
type scriptedExecutor struct {
	mu    sync.Mutex
	errs  []error
	calls int
}

func (e *scriptedExecutor) Execute(context.Context, executor.Request) (*executor.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if len(e.errs) > 0 {
		err := e.errs[0]
		e.errs = e.errs[1:]
		return nil, err
	}
	return &executor.Response{Output: "ok"}, nil
}

// noWait records the waits instead of sleeping and pins jitter to zero.
func noWait(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	origSleep, origJitter := retrySleep, retryJitter
	retrySleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		return ctx.Err()
	}
	retryJitter = func() float64 { return 0.5 }
	t.Cleanup(func() { retrySleep, retryJitter = origSleep, origJitter })
	return &waits
}

func status(code int) error { return &executor.StatusError{HeadID: "h", Code: code} }

func TestExecuteHead_RetriesATransientFailure(t *testing.T) {
	testutil.NewSandbox(t)
	waits := noWait(t)
	e := &scriptedExecutor{errs: []error{status(503), status(502)}}
	withStubExecutor(t, e)

	a := executeHead(context.Background(), registryHead("h", "H", 90), Options{guard: guardFor(t, "p"), Retries: 2}, nil)
	if a.Status != StatusOK || e.calls != 3 {
		t.Fatalf("status = %s after %d calls, want ok after 3", a.Status, e.calls)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second}
	if a.Retries != 2 || len(a.RetryDelays) != 2 || a.RetryDelays[0] != want[0] || a.RetryDelays[1] != want[1] {
		t.Errorf("Retries = %d, delays = %v, want 2 and %v", a.Retries, a.RetryDelays, want)
	}
	if len(*waits) != 2 {
		t.Errorf("slept %d times, want 2", len(*waits))
	}
}

func TestExecuteHead_StopsAfterTheRetryBudget(t *testing.T) {
	testutil.NewSandbox(t)
	noWait(t)
	e := &scriptedExecutor{errs: []error{status(503), status(503), status(503), status(503)}}
	withStubExecutor(t, e)

	a := executeHead(context.Background(), registryHead("h", "H", 90), Options{guard: guardFor(t, "p"), Retries: 2}, nil)
	if a.Status != StatusFailed || e.calls != 3 || a.Retries != 2 {
		t.Errorf("status = %s, calls = %d, retries = %d; want failed, 3, 2", a.Status, e.calls, a.Retries)
	}
}

func TestExecuteHead_ZeroRetriesAsksOnce(t *testing.T) {
	testutil.NewSandbox(t)
	noWait(t)
	e := &scriptedExecutor{errs: []error{status(503)}}
	withStubExecutor(t, e)

	a := executeHead(context.Background(), registryHead("h", "H", 90), Options{guard: guardFor(t, "p")}, nil)
	if a.Status != StatusFailed || e.calls != 1 {
		t.Errorf("status = %s after %d calls, want failed after 1", a.Status, e.calls)
	}
}

func TestExecuteHead_NeverRetriesWhatWillNotClear(t *testing.T) {
	cases := map[string]error{
		"auth":     &executor.AuthRequiredError{Pool: "p"},
		"401":      status(401),
		"400":      status(400),
		"500":      status(500),
		"timeout":  context.DeadlineExceeded,
		"canceled": context.Canceled,
		"local":    errors.New("decode failed"),
	}
	for name, err := range cases {
		t.Run(name, func(t *testing.T) {
			testutil.NewSandbox(t)
			noWait(t)
			e := &scriptedExecutor{errs: []error{err}}
			withStubExecutor(t, e)
			a := executeHead(context.Background(), registryHead("h", "H", 90), Options{guard: guardFor(t, "p"), Retries: 2}, nil)
			if e.calls != 1 || a.Retries != 0 {
				t.Errorf("calls = %d, retries = %d, want one call and no retry", e.calls, a.Retries)
			}
		})
	}
}

func TestRetryDelay(t *testing.T) {
	noWait(t)
	p := defaultRetryPolicy
	cases := []struct {
		name string
		n    int
		err  error
		want time.Duration
		ok   bool
	}{
		{"first 503", 0, status(503), 500 * time.Millisecond, true},
		{"doubles", 2, status(503), 2 * time.Second, true},
		{"capped", 10, status(503), 10 * time.Second, true},
		{"429 starts longer", 0, status(429), 2 * time.Second, true},
		{"Retry-After wins", 0, &executor.StatusError{Code: 429, RetryAfter: 5 * time.Second}, 5 * time.Second, true},
		{"Retry-After too long", 0, &executor.StatusError{Code: 429, RetryAfter: time.Minute}, 0, false},
	}
	for _, c := range cases {
		got, ok := p.delay(c.n, c.err)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: delay = %v, %v; want %v, %v", c.name, got, ok, c.want, c.ok)
		}
	}

	retryJitter = func() float64 { return 1 }
	if got, _ := p.delay(0, status(503)); got != 600*time.Millisecond {
		t.Errorf("full jitter = %v, want +20%%", got)
	}
}

// A cancel during the wait ends the head as canceled and keeps the failure.
func TestExecuteHead_CancelDuringBackoff(t *testing.T) {
	testutil.NewSandbox(t)
	noWait(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &scriptedExecutor{errs: []error{status(503)}}
	withStubExecutor(t, e)

	a := executeHead(ctx, registryHead("h", "H", 90), Options{guard: guardFor(t, "p"), Retries: 2}, nil)
	var se *executor.StatusError
	if a.Status != StatusCanceled || !errors.As(a.Err, &se) || e.calls != 1 {
		t.Errorf("status = %s, err = %v, calls = %d; want canceled keeping the 503 after 1 call", a.Status, a.Err, e.calls)
	}
}

func TestLogAttempts_WritesRetries(t *testing.T) {
	retried := costAttempt("a", StatusOK, 1)
	retried.Retries, retried.RetryDelays = 2, []time.Duration{500 * time.Millisecond, time.Second}
	attempts := []Attempt{retried, costAttempt("b", StatusOK, 0)}

	rows := readCostRows(t, func() { logAttempts(attempts, ModeBest, Options{}, "p") })
	byHead := map[any]map[string]any{}
	for _, r := range rows {
		byHead[r["head"]] = r
	}
	r := byHead["a"]
	d, _ := r["retry_delays_ms"].([]any)
	if r["retries"] != float64(2) || len(d) != 2 || d[0] != float64(500) || d[1] != float64(1000) {
		t.Errorf("row = %v, want retries 2 and delays [500 1000]", r)
	}
	if _, ok := byHead["b"]["retries"]; ok {
		t.Error("an attempt with no retries wrote retries")
	}
}
