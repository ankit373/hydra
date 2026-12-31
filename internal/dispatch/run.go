// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/pending"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runlog"
)

// run asks the heads of one plan, in order, until one answer is kept.
type run struct {
	*plan
	d  *Dispatcher
	rl *runlog.Logger
	// taskSpan is what every attempt hangs off, derived rather than minted so
	// swarm and parallel agree on the same parent without passing it.
	taskSpan string
	// first is the head picked to go first, which the logs name apart from
	// whichever one the chain ends on.
	first provider.Head
	// chain is how many heads a failure may fall back through. Those past it are
	// the climb, which only an escalation reaches.
	chain int

	attempts []Attempt // the heads that did not give the answer
	lastErr  error
	// last is the newest answer the Escalate hook passed over, which stands
	// when no candidate is left to ask; the hook's owner chooses what to serve.
	last       *Result
	lastReason string
	// retry is what the next head is sent instead, rebuilt by Retry once per
	// rejected answer.
	retry *outgoing
	// escalatedUSD is what the answers passed over cost; a further head is
	// asked only within what they left of the ceiling.
	escalatedUSD float64
	asked        []provider.Head // escalated past; a tie-break avoids their families

	// Refusals the request itself caused, against heads actually sent, so a
	// run that sent nothing can say it was the request and not the heads.
	tooWarm, overCost, sent int
}

// turn is one candidate's place in the chain, and the span its events share.
type turn struct {
	i    int
	head provider.Head
	tier int
	span string
}

// startRun opens the run log, which records the shape of the run: which head was
// picked, when, and how it ended, none of which the cost and dispatch rows
// capture. Observability must never fail the work, so append errors are ignored.
func (d *Dispatcher) startRun(p *plan) *run {
	r := &run{
		plan: p, d: d, rl: runlog.New(p.opts.RunID), taskSpan: runlog.SpanIDFor(p.opts.TaskID),
		first: p.candidates[0], chain: len(p.candidates),
	}
	// Declared, or it is a parent nothing writes: waterfall promotes a span
	// whose parent no event declared to a root, so every attempt read as an
	// unrelated dispatch and no run had a tree at all (#864).
	_ = r.rl.Append(runlog.Event{
		Kind: runlog.KindTaskStarted, TaskID: p.opts.TaskID, SpanID: r.taskSpan, ParentSpanID: p.opts.ParentSpan,
		Detail: p.opts.Enum, Meta: taskMeta(p.opts),
	})
	// A pinned head was the whole list, so nothing was ranked to explain.
	if p.opts.Head == "" {
		_ = r.rl.Append(runlog.Event{
			Kind: runlog.KindRoute, TaskID: p.opts.TaskID, SpanID: r.taskSpan, Domain: p.domain,
			Route: d.route(p.candidates, p.gates, p.scores, p.opts, p.requirement, p.actProb),
		})
	}
	// Escalation swaps its next head into place, so it reorders a copy.
	if p.opts.Escalate != nil || len(p.climb) > 0 {
		r.candidates = slices.Concat(p.candidates, p.climb)
	}
	return r
}

// answer walks the chain. Every way out of it is a kept answer, an error that
// stops the run at once, or closed.
func (r *run) answer(ctx context.Context) (*Result, error) {
	for i := range r.candidates {
		if ctx.Err() != nil || !r.seat(i) {
			break
		}
		t := r.begin(i)
		a := r.guard.Attempt(ctx, t.head, r.call(t))
		if a.Err != nil {
			r.lastErr = a.Err
		}
		if a.Outcome != Withheld {
			r.sent++
			if a.Err != nil {
				// Before the chain advances, so a surface can retract this head's
				// partial output before the next head's tokens interleave with it.
				r.emit(t, StreamAttemptFailed, "", executor.Reason(a.Err))
			}
		}
		var next bool
		var err error
		switch a.Outcome {
		case Withheld:
			next, err = r.withheld(t, a)
		case Cancelled:
			// Every later head would fail the same way.
			r.failed(t, a, runlog.LevelWarn, "canceled")
		case RequestRefused:
			next, err = r.refused(t, a)
		case ModelFailed:
			// Part of the run's shape: it is why the fallback chain advanced, and
			// nothing else records it.
			r.failed(t, a, runlog.LevelError, "failed")
			r.passOver(t, truncate(a.Err.Error(), 200))
			next = true
		case Complete, CutOff:
			// Both are served. The cache tells them apart, in remember.
			if res, kept := r.accept(ctx, t, a); kept {
				return res, nil
			}
			next = true
		}
		if err != nil {
			return nil, err
		}
		if !next {
			break
		}
	}
	return r.closed(ctx)
}

// seat puts the head to ask next at i, and reports whether there is one. Past a
// rejected answer only a head measured in this class to beat it is asked,
// whatever the objective ordered; with none, the answers held stand.
func (r *run) seat(i int) bool {
	if r.last == nil {
		return i < r.chain
	}
	j, ok := rank.Escalation(r.candidates[i:], r.scores, r.last.Head, r.asked)
	if ok {
		r.candidates[i], r.candidates[i+j] = r.candidates[i+j], r.candidates[i]
	}
	return ok
}

// begin records that candidate i was selected. One span per attempt: two attempts
// on one head are then distinct, which a head-derived identity could not express.
func (r *run) begin(i int) turn {
	h := r.candidates[i]
	t := turn{i: i, head: h, tier: rank.UITier(h), span: runlog.NewSpanID()}
	of := r.chain
	if r.last != nil {
		of = len(r.candidates)
	}
	r.log(t, runlog.Event{
		Kind:   runlog.KindHeadSelected,
		Detail: fmt.Sprintf("candidate %d of %d", i+1, of),
		Meta:   attemptMeta(i, of, r.last, r.lastReason, Harness(h, r.opts.Harness)),
	})
	return t
}

// attemptMeta is a head_selected event's Meta, with the harness the head runs in;
// past a rejected answer it names that answer's span and why, as one decision.
func attemptMeta(i, n int, rejected *Result, reason, harness string) map[string]any {
	m := map[string]any{"attempt": i + 1, "candidates": n, MetaHarness: harness}
	if rejected != nil {
		m["escalated_from"], m["reason"] = rejected.SpanID, reason
	}
	return m
}

// log writes e as part of t's attempt.
func (r *run) log(t turn, e runlog.Event) {
	e.TaskID, e.SpanID, e.ParentSpanID = r.opts.TaskID, t.span, r.taskSpan
	e.Head, e.Model, e.Tier = t.head.ID, t.head.Name, t.tier
	_ = r.rl.Append(e)
}

func (r *run) emit(t turn, kind StreamKind, text, reason string) {
	if r.opts.OnStream == nil {
		return
	}
	r.opts.OnStream(StreamEvent{
		Kind: kind, Head: t.head, Tier: t.tier,
		Text: text, Reason: reason, SpanID: t.span,
	})
}

func (r *run) call(t turn) Call {
	opts := r.opts
	c := Call{
		Request: executor.Request{
			MaxTokens:     opts.MaxTokens,
			MaxCompletion: opts.MaxCompletion,
			AnswerTokens:  opts.AnswerTokens,
			Temperature:   opts.Temperature,
			Tools:         opts.Tools,
			ToolChoice:    opts.ToolChoice,
			MaxMemoryMB:   opts.MaxMemoryMB,
			MaxCPUSeconds: opts.MaxCPUSeconds,
			PromptCache:   opts.PromptCache,
		},
		retry:      r.retry,
		maxCostUSD: opts.MaxCostUSD, spentUSD: r.escalatedUSD, costSource: opts.MaxCostSource,
		approvedHead: opts.AnsweredHead,
		// Announced before the executor runs, not after: prefill on a local 7B
		// took 4.2s in measurement, and that whole wait is before any token
		// exists for a surface to render.
		onStart: func() { r.emit(t, StreamAttemptStarted, "", "") },
	}
	if opts.OnStream != nil {
		c.onDelta = func(d string) { r.emit(t, StreamDelta, d, "") }
	}
	return c
}

func (r *run) failed(t turn, a Attempted, level runlog.Level, status string) {
	r.log(t, runlog.Event{
		Kind: runlog.KindError, Level: level, Status: status,
		DurationMS: a.Took.Milliseconds(), Detail: truncate(a.Err.Error(), 200),
	})
}

func (r *run) passOver(t turn, reason string) {
	r.attempts = append(r.attempts, Attempt{Head: t.head.ID, Model: t.head.Name, Tier: t.tier, Reason: reason})
}

// refused handles a request the head turned down. When no head can be asked it,
// the chain stops: every later head would be paid to say the same.
func (r *run) refused(t turn, a Attempted) (next bool, err error) {
	if !errors.Is(a.Err, executor.ErrUnaskable) {
		r.failed(t, a, runlog.LevelError, "failed")
		r.passOver(t, truncate(a.Err.Error(), 200))
		return true, nil
	}
	r.failed(t, a, runlog.LevelError, "refused")
	if r.last != nil {
		return false, nil // the answer already paid for stands
	}
	return false, a.Err
}

// withheld records the gate that held the request back, and asks a person when
// that is what the ledger wants.
func (r *run) withheld(t turn, a Attempted) (next bool, err error) {
	gate := a.Gate
	event := runlog.Event{Kind: runlog.KindError, Level: runlog.LevelError, Status: "denied", Detail: gate.Detail}
	switch gate.Code {
	case GateTemperature:
		r.tooWarm++
	case GateCostCeiling:
		r.overCost++
		event.Detail = "exceeds cost ceiling"
		event.Meta = map[string]any{"est_cost_usd": a.estUSD, "limit_usd": a.limitUSD}
	case GateLedgerAsk:
		// An Ask is not a denial. Going on to the next candidate would run a
		// cheaper head instead, routing around the question rather than asking it.
		if r.last == nil {
			return false, r.park(t)
		}
		// An escalation already holds a paid answer: it stops here rather than
		// park that answer, or route around the question to a head that needs none.
		gate.Detail = "needs approval, so the escalation stops here"
		event.Detail = gate.Detail
	}
	r.passOver(t, gate.Detail)
	r.gates = append(r.gates, gate)
	r.log(t, event)
	return gate.Code != GateLedgerAsk, nil
}

// park saves the task until a person answers. A question that cannot be stored
// has not been asked, so that fails the dispatch rather than proceeding unapproved.
func (r *run) park(t turn) error {
	q := r.question(t.head)
	if err := pending.Save(q); err != nil {
		return fmt.Errorf("cannot park task %s waiting on an answer: %w", q.TaskID, err)
	}
	r.log(t, runlog.Event{
		Kind: runlog.KindQuestionAsked, Level: runlog.LevelWarn, Status: "waiting", Detail: q.Question,
	})
	return &ParkedError{TaskID: q.TaskID, Head: t.head.ID, Question: q.Question}
}
