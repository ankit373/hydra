// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/provider"
)

// defaultPerHeadTimeout bounds any head whose executor does not self-limit.
// Without a deadline a single hung head (e.g. a reachable-but-TTY-blocked CLI,
// or a subprocess that never returns) blocks runAll's wg.Wait forever. Aligned
// with the agy executor's own 300s print-timeout so this acts as a backstop
// rather than preempting executor-level handling. Override per call via
// Options.PerHeadTimeout.
const defaultPerHeadTimeout = 300 * time.Second

// executorFor resolves the executor for a head. Indirected through a package
// variable so tests can inject a stub without a live provider.
var executorFor = executor.For

// effectiveTimeout returns the per-head deadline to apply: the caller's explicit
// Options.PerHeadTimeout when positive, otherwise defaultPerHeadTimeout. Swarm
// never runs a head unbounded, a zero value means "use the default", not "no
// limit".
func effectiveTimeout(opts Options) time.Duration {
	if opts.PerHeadTimeout > 0 {
		return opts.PerHeadTimeout
	}
	return defaultPerHeadTimeout
}

// executeHead runs one head and returns a completed Attempt.
// Never returns an error, all failures are captured in Attempt.Status/Err.
//
// The finish is reported from a defer, so a head that never reached its
// executor, a ledger denial, reports as finished too; a surface that showed it
// starting must never be left rendering it as still running.
func executeHead(ctx context.Context, h provider.Head, opts Options, pr PricingReader) (a Attempt) {
	opts.progress.emit(Progress{Kind: ProgressStarted, Head: h})
	defer func() {
		a.EstCostUSD = attemptCost(a, pr)
		opts.progress.emit(Progress{Kind: ProgressFinished, Head: h, Attempt: a})
	}()

	a = Attempt{
		Head:      h,
		Status:    StatusRunning,
		StartedAt: time.Now(),
	}

	// Cleared per head by the gates a plain dispatch runs. An error is a refusal,
	// so a check that could not be made holds the prompt back.
	sent, err := opts.guard.Clear(h)
	if err != nil {
		a.FinishedAt = time.Now()
		a.Duration = a.FinishedAt.Sub(a.StartedAt)
		a.Status, a.Err = StatusFailed, err
		return a
	}

	execCtx, cancel := context.WithTimeout(ctx, effectiveTimeout(opts))
	defer cancel()

	resp, err := executeWithRetry(execCtx, executorFor(h), executor.Request{
		Prompt:      sent.Prompt,
		Head:        h,
		MaxTokens:   opts.MaxTokens,
		System:      sent.System,
		PromptCache: opts.PromptCache,
	}, opts.Retries, &a)

	a.FinishedAt = time.Now()
	a.Duration = a.FinishedAt.Sub(a.StartedAt)

	if err != nil {
		opts.guard.Failed(ctx, h, err)
		a.Status = classifyError(err)
		a.Err = err
		return a
	}

	opts.guard.Answered(h, sent, resp)
	a.Status = StatusOK
	a.Output = resp.Output
	a.InputTokens = resp.InputTokens
	a.OutputTokens = resp.OutputTokens
	a.CacheReadTokens = resp.CacheReadTokens
	a.CacheWriteTokens = resp.CacheWriteTokens
	a.TokensEstimated = resp.TokensEstimated
	a.ReportedCostUSD = resp.CostUSD
	a.Truncated = resp.Truncated
	return a
}

// runRace fires all heads concurrently and returns as soon as the first
// StatusOK attempt arrives. All other goroutines are canceled and drained
// before returning, no goroutine leaks, no zombie subprocesses.
func runRace(ctx context.Context, heads []provider.Head, opts Options, pr PricingReader) []Attempt {
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	attempts := make([]Attempt, len(heads))
	var mu sync.Mutex
	won := false

	var wg sync.WaitGroup
	for i, h := range heads {
		i, h := i, h
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := executeHead(raceCtx, h, opts, pr)

			mu.Lock()
			defer mu.Unlock()

			if a.Status == StatusOK && !won {
				won = true
				cancel() // signal all other goroutines to stop
				a.Rank = 1
			}
			attempts[i] = a
		}()
	}

	wg.Wait()

	// Any attempt that didn't finish before cancel is marked Canceled.
	mu.Lock()
	defer mu.Unlock()
	for i := range attempts {
		if attempts[i].Status == StatusRunning || attempts[i].Status == StatusPending {
			attempts[i].Status = StatusCanceled
			attempts[i].Head = heads[i]
		}
	}
	return attempts
}

// runAll fires all heads concurrently and waits for every one to finish.
// Used by both ModeAll (rank by CapScore) and ModeBest (feed to judge).
// Uses sync.WaitGroup (not errgroup), guarantees goroutine drain regardless
// of errors, preventing zombie agy subprocesses.
func runAll(ctx context.Context, heads []provider.Head, opts Options, pr PricingReader) []Attempt {
	attempts := make([]Attempt, len(heads))
	var mu sync.Mutex
	var wg sync.WaitGroup

	for i, h := range heads {
		i, h := i, h
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := executeHead(ctx, h, opts, pr)
			mu.Lock()
			attempts[i] = a
			mu.Unlock()
		}()
	}
	wg.Wait()
	return attempts
}
