// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/health"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/provider"
)

// Outcome is how one attempt at a head ended.
type Outcome int

const (
	// Withheld: a gate held the request back, so the head was never sent it.
	Withheld Outcome = iota
	// Complete is an answer the head finished.
	Complete
	// CutOff is an answer that stopped at a length limit. It is served, not cached.
	CutOff
	// Cancelled: the caller went away or ran out of time. No later head is asked.
	Cancelled
	// RequestRefused: the request is at fault and not the head, which is why a
	// different head may still take it unless the error is executor.ErrUnaskable.
	RequestRefused
	// ModelFailed is the only outcome counted against the head.
	ModelFailed
)

// Call is what one attempt asks for beyond the text, which comes from the Guard:
// a prompt, system text or conversation set in Request is not sent.
type Call struct {
	Request executor.Request
	// Executor runs the head; nil is the one its provider needs.
	Executor executor.Executor
	// Around runs ask for a caller with its own deadline or retries. The gates
	// passed once, before it, whatever number of times it asks.
	Around func(ctx context.Context, ask Ask) (*executor.Response, error)

	retry        *outgoing // replaces the Guard's text after a rejected answer
	maxCostUSD   float64   // 0 is no ceiling
	spentUSD     float64   // what earlier answers used of it
	costSource   string    // where the ceiling came from, for the error
	approvedHead string    // the head a person has already allowed
	onStart      func()    // called once the gates pass, before the head is asked
	onDelta      executor.OnDelta
}

// Ask sends the cleared request to the head once.
type Ask func(context.Context) (*executor.Response, error)

// Attempted is one attempt after it ended.
type Attempted struct {
	Outcome  Outcome
	Gate     Gate               // which gate, when Withheld
	Response *executor.Response // when Complete or CutOff, with redacted values put back
	Err      error              // any other outcome
	Took     time.Duration

	estUSD, limitUSD float64 // when the cost ceiling withheld it
	sent             string  // the prompt as this head saw it
	redacted         bool
	unrestored       []string // placeholders the head made up
	miss             string   // why the answer could not use a redacted value
	provenance       egress.Part
}

// Attempt asks h once: every gate, then the call, then what the result says about
// h. Dispatch and a fan-out have no other way to send a request. A nil Guard
// decided nothing, so it withholds everything.
func (g *Guard) Attempt(ctx context.Context, h provider.Head, c Call) Attempted {
	if g == nil {
		return withheld(h, "", "no policy decision was made for this request", nil)
	}
	out, held := g.clear(h, c)
	if held != nil {
		return *held
	}
	started := time.Now()
	if c.onStart != nil {
		c.onStart()
	}
	req := c.Request
	req.Head, req.Prompt, req.System, req.Messages = h, out.prompt, out.system, out.msgs
	exec := c.Executor
	if exec == nil {
		exec = executor.For(h)
	}
	ask := func(ctx context.Context) (*executor.Response, error) {
		return executor.Stream(ctx, exec, req, c.onDelta)
	}
	around := c.Around
	if around == nil {
		around = func(ctx context.Context, ask Ask) (*executor.Response, error) { return ask(ctx) }
	}
	resp, err := around(ctx, ask)
	a := Attempted{
		Outcome: outcomeOf(ctx, resp, err), Response: resp, Err: err, Took: time.Since(started),
		sent: out.prompt, redacted: out.redacted,
	}
	switch a.Outcome {
	case ModelFailed:
		g.d.recordFailure(h, err)
	case Complete, CutOff:
		g.answered(h, &a)
	}
	return a
}

// outcomeOf names how a call ended. ctx is the caller's own, so a head stopped by a
// limit of ours has failed, and one stopped because the caller left has not.
func outcomeOf(ctx context.Context, resp *executor.Response, err error) Outcome {
	switch {
	case err == nil && resp.Truncated:
		return CutOff
	case err == nil:
		return Complete
	case errors.Is(err, executor.ErrUnaskable):
		return RequestRefused
	case ctx.Err() != nil:
		return Cancelled
	case health.Classify(err) == health.RequestFault:
		return RequestRefused
	}
	return ModelFailed
}

// answered closes h's breaker and puts redacted values back before anything reads
// the answer: checks, the cache, the caller.
func (g *Guard) answered(h provider.Head, a *Attempted) {
	g.d.health.Pass(h.ID)
	if a.redacted {
		before := g.vault.Restored()
		a.unrestored, a.miss = restoreResponse(a.Response, g.vault)
		recordRestored(h, g.runID, g.vault.Restored()-before)
	}
	a.provenance = g.rules.ClassifyPart(egress.Part{
		Content: a.Response.Output, Source: egress.SourceHead, Origin: h.ID,
	})
	recordOutputFinding(a.provenance, h)
}

// withheld is an attempt that stopped at a gate. cause is wrapped when there is one.
func withheld(h provider.Head, code GateCode, detail string, cause error) Attempted {
	a := Attempted{Gate: Gate{Head: h.ID, Code: code, Detail: detail}}
	if cause != nil {
		a.Gate.Detail += ": " + cause.Error()
		a.Err = fmt.Errorf("%s: %w: head %s", detail, cause, h.ID)
		return a
	}
	a.Err = fmt.Errorf("%s: head %s", detail, h.ID)
	return a
}

// clear runs every gate for one head. It returns what h may be sent, or the attempt
// the gate that refused ends. Only what the ledger was asked about has an entry there.
func (g *Guard) clear(h provider.Head, c Call) (outgoing, *Attempted) {
	out := g.textFor(h, c)
	refuse := func(code GateCode, detail string, cause error) (outgoing, *Attempted) {
		a := withheld(h, code, detail, cause)
		return outgoing{}, &a
	}
	// A head that cannot carry tool definitions is skipped rather than sent
	// the request without them: a stripped tool array is an agent loop that
	// never ends. A backstop: fit drops such a head before ranking.
	if len(c.Request.Tools) > 0 && !executor.CanUseTools(h) {
		return refuse(GateTools, "cannot carry tool definitions", nil)
	}
	// Skipped like the tools case, never sent and failed: the provider would
	// answer 400, and the breaker would park a healthy head over it.
	if t, limit := c.Request.Temperature, executor.MaxTemperature(h); t != nil && *t > limit {
		return refuse(GateTemperature, fmt.Sprintf("accepts a temperature of at most %g, not %g", limit, *t), nil)
	}
	// Worked out before the ledger is asked, so a head that will not be sent the
	// request has one entry, a denial that says why, and never an allow (#2392).
	why := egressRefusal(out, h, g.d.cfg.StrictEgress())
	leaks := why != ""
	var est, limit float64
	if !leaks && c.maxCostUSD > 0 {
		in := len(out.prompt) / 4
		est, limit = CallCost(g.d.pricing, h, pricing.Usage{In: in, Out: in / 2}), c.maxCostUSD-c.spentUSD
		if est > limit {
			why = fmt.Sprintf("exceeds cost ceiling: estimated $%.4f > limit $%.4f", est, limit)
		}
	}
	// Only an explicit Allow, or an Ask this head was approved for, goes on. A
	// test for Deny would read an Ask as approval (#580), and a check that could
	// not be made (unreadable policy, failed ledger write) is not a yes.
	decision, refused, err := checkLedger(g.agent, g.resource, g.runID, out, h, g.vault, g.namePass, why)
	switch {
	case refused && leaks:
		return refuse(GateEgress, "egress denied: "+why, nil)
	case refused:
		a := withheld(h, GateCostCeiling, fmt.Sprintf("estimated $%.4f exceeds the $%.4f ceiling", est, limit), nil)
		// Named only when the caller said where the ceiling came from.
		// Defaulting to a source would mean printing "--max-cost" at an
		// edit whose ceiling came out of policy.yaml.
		where := ""
		if c.costSource != "" {
			where = " set by " + c.costSource
		}
		a.Err = fmt.Errorf("estimated cost $%.4f for head %s exceeds limit $%.4f%s", est, h.ID, limit, where)
		a.estUSD, a.limitUSD = est, limit
		return outgoing{}, &a
	case err != nil:
		return refuse(GateLedgerError, "ledger policy check failed", err)
	// Approval is per head. An Ask answered for one head must not authorize
	// a different one, or a resume silently re-routes to a head the human
	// was never shown.
	case decision == ledger.Ask && c.approvedHead != h.ID:
		return refuse(GateLedgerAsk, "waiting on a human decision", nil)
	case decision != ledger.Allow && decision != ledger.Ask:
		return refuse(GateLedgerDeny, "denied by ledger policy", nil)
	}
	return out, nil
}

// textFor is what h would be sent: placeholders when it is remote and redaction is on.
func (g *Guard) textFor(h provider.Head, c Call) outgoing {
	text := g.full
	if c.retry != nil {
		text = *c.retry
	}
	switch {
	case h.LocalOnly || g.vault == nil:
		return text
	case g.hosted != nil:
		return *g.hosted
	}
	return redactOutgoing(text, g.vault, g.rules)
}
