// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runlog"
)

// accept books an answer and decides whether it is the one to keep. It is not when
// the Escalate hook rejects it, and the chain goes on.
func (r *run) accept(ctx context.Context, t turn, a Attempted) (*Result, bool) {
	res := r.book(t, a)
	if a.miss != "" {
		r.log(t, runlog.Event{
			Kind:  runlog.KindScore,
			Score: &runlog.Score{Name: "redaction", Value: 0, Source: "redaction", Comment: a.miss},
		})
		// Without the handoff, which the rerun's own Dispatch puts back.
		asked := strings.TrimPrefix(r.prompt, r.handoff)
		if local, ok := r.d.rerunLocal(ctx, asked, r.opts, a.miss); ok {
			r.closeTask(res, "rerun", "rerun on local head "+local.Head.ID+": "+a.miss)
			return local, true
		}
	}
	if r.opts.Escalate != nil {
		if next, reason := r.opts.Escalate(ctx, res); next {
			r.escalate(t, res, reason)
			return nil, false
		}
	}
	r.keep(ctx, t, res)
	return res, true
}

// book builds the result and writes what the call used to every log. It runs for a
// rejected answer too: that one was paid for as well.
func (r *run) book(t turn, a Attempted) *Result {
	d, opts, resp := r.d, r.opts, a.Response
	res := &Result{
		Output: resp.Output, Head: t.head, Fallbacks: r.candidates[t.i+1:], Retries: t.i,
		Attempts: r.attempts, Gates: r.gates, Response: resp,
		Domain: r.domain, Scores: r.scores, Objective: opts.Objective, SpanID: t.span,
		Harness: Harness(t.head, opts.Harness), CostUSD: responseCost(d.pricing, t.head, resp),
		OutputProvenance: a.provenance,
	}
	if a.redacted {
		res.Redacted, res.Unrestored, res.RedactionMiss = r.guard.vault.Len(), a.unrestored, a.miss
	}
	recordContextEcho(resp.Output, hiddenContextFor(opts, r.handoff), t.head)
	inRef, outRef := d.capturePayloads(a.sent, opts, resp)
	d.captureRecall(t.span, r.prompt)
	logAgentEvents(r.rl, opts.TaskID, t.span, resp.AgentEvents)
	_ = r.rl.Append(runlog.Event{
		Kind: runlog.KindDispatchFinished, TaskID: opts.TaskID,
		SpanID: t.span, ParentSpanID: r.taskSpan,
		InputRef: inRef, OutputRef: outRef,
		Head: t.head.ID, Model: resp.Model, Tier: t.tier, Status: "ok",
		CostUSD:          res.CostUSD,
		DurationMS:       resp.Duration.Milliseconds(),
		InputTokens:      resp.InputTokens,
		OutputTokens:     resp.OutputTokens,
		CacheReadTokens:  resp.CacheReadTokens,
		CacheWriteTokens: resp.CacheWriteTokens,
		TTFTMs:           resp.TTFT.Milliseconds(),
		Meta:             dispatchMeta(opts, resp),
	})
	_ = d.logDispatch(res, r.prompt, opts, firstPick{head: r.first, prob: r.actProb, step: t.i}, t.span)
	d.recordBudget(res)
	return res
}

// escalate holds a rejected answer and sets up the next head to be asked. The
// answer is on the books; what it must not become is the cached or handed-off one.
func (r *run) escalate(t turn, res *Result, reason string) {
	r.passOver(t, "escalated: "+reason)
	r.last, r.lastReason = res, reason
	r.escalatedUSD += res.CostUSD
	r.asked = append(r.asked, t.head)
	// Scored on its own span, so the trace shows why the next attempt exists.
	r.log(t, runlog.Event{
		Kind:  runlog.KindScore,
		Score: &runlog.Score{Name: "check", Value: 0, Source: "escalation", Comment: reason},
	})
	if r.opts.Retry == nil {
		return
	}
	// The rejected answer came from a head, so it is declared to the ledger and
	// the egress gate like any other part.
	text := r.guard.full
	text.prompt = r.opts.Retry(r.prompt, res, reason)
	text.parts = append(slices.Clip(text.parts), res.OutputProvenance, r.guard.rules.ClassifyPart(egress.Part{
		Content: reason, Source: egress.SourceHead, Origin: t.head.ID,
	}))
	r.retry = &text
}

// keep is what only the answer the caller gets does: the cache, the handoff, the
// state file and the end of the task.
func (r *run) keep(ctx context.Context, t turn, res *Result) {
	r.d.remember(ctx, r.prompt, r.opts, r.guard.full.class, res)
	if from, err := r.d.writeHandoff(res, r.prompt, r.opts); err == nil {
		// last_handoff.json keeps only the newest. Appending the handoff
		// here is what makes a *chain* of them reconstructable, which is
		// the stated purpose of KindHandoff and did not happen before #204.
		r.log(t, runlog.Event{
			Kind: runlog.KindHandoff, Agent: t.head.ID, Ref: from, Detail: "context handed to " + from,
		})
	}
	r.d.syncStateJSON(res)
	r.closeTask(res, "ok", "")
}

// closeTask ends the task's span with res as its answer.
func (r *run) closeTask(res *Result, status, detail string) {
	_ = r.rl.Append(runlog.Event{
		Kind: runlog.KindTaskFinished, TaskID: r.opts.TaskID, SpanID: r.taskSpan,
		Head: res.Head.ID, Model: res.Response.Model, Tier: rank.UITier(res.Head),
		Status: status, Detail: detail,
	})
}

// closed ends a run with no kept answer: the last rejected one, else why there is
// none. It closes the span too, or its bar ends at whichever attempt logged last.
// A parked task never gets here: it is waiting on a human, not finished.
func (r *run) closed(ctx context.Context) (*Result, error) {
	if r.last != nil {
		r.last.Gates = r.gates
		r.closeTask(r.last, "ok", "")
		return r.last, nil
	}
	end := runlog.Event{Kind: runlog.KindTaskFinished, TaskID: r.opts.TaskID, SpanID: r.taskSpan}
	if err := ctx.Err(); err != nil {
		end.Level, end.Status, end.Detail = runlog.LevelWarn, "canceled", err.Error()
		_ = r.rl.Append(end)
		return nil, fmt.Errorf("stopped before any head answered: %w", err)
	}
	end.Level, end.Status, end.Detail = runlog.LevelError, "failed", fmt.Sprintf("all %d heads failed", r.chain)
	_ = r.rl.Append(end)
	switch {
	case r.tooWarm == r.chain:
		return nil, fmt.Errorf("%w: temperature %g is above what every candidate head accepts",
			executor.ErrUnaskable, *r.opts.Temperature)
	case r.sent == 0 && r.overCost > 0:
		r.lastErr = overCeiling{r.lastErr}
	}
	return nil, fmt.Errorf("all heads failed (tried %d): %w", r.chain, r.lastErr)
}
