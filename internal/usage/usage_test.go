// SPDX-License-Identifier: MIT

package usage

import (
	"math"
	"testing"

	"github.com/ankit373/hydra/internal/runlog"
)

func finished(span, head, model string, in, out int, usd float64) runlog.Event {
	return runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindDispatchFinished, SpanID: span,
		Head: head, Model: model, Status: "ok", InputTokens: in, OutputTokens: out, CostUSD: usd}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

func TestFold_SingleDispatch(t *testing.T) {
	route := runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindRoute, Domain: "summary"}
	rec := Fold([]runlog.Event{route, finished("s1", "h1", "m1", 1000, 200, 0.01)})

	if rec.RunID != "r1" || rec.TaskID != "t1" || len(rec.Parts) != 1 {
		t.Fatalf("record = %+v, want one part of r1/t1", rec)
	}
	if p := rec.Parts[0]; p.KindOfWork != "summary" || p.In != 1000 || p.Out != 200 {
		t.Errorf("part = %+v, want summary with 1000 in and 200 out", p)
	}
	if rec.Total.Calls != 1 || !near(rec.Total.USD, 0.01) || rec.ByModel["m1"].Calls != 1 {
		t.Errorf("totals = %+v by model %+v", rec.Total, rec.ByModel)
	}
}

// A fallback is two calls: the failed one and the one that answered.
func TestFold_RetryCountsBothCalls(t *testing.T) {
	failed := runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindError, SpanID: "s1",
		Head: "h1", Model: "m1", Status: "failed", CostUSD: 0.002}
	denied := runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindError, SpanID: "s0",
		Head: "h0", Status: "denied"}
	rec := Fold([]runlog.Event{denied, failed, finished("s2", "h2", "m2", 500, 100, 0.005)})

	if len(rec.Parts) != 2 || rec.Total.Calls != 2 {
		t.Fatalf("parts = %d, calls = %d, want the failed call and the answer, not the denial",
			len(rec.Parts), rec.Total.Calls)
	}
	if !near(rec.Total.USD, 0.007) || rec.ByModel["m1"].Calls != 1 || rec.ByModel["m2"].Calls != 1 {
		t.Errorf("totals = %+v by model %+v", rec.Total, rec.ByModel)
	}
}

func TestFold_AnswerCacheHitIsZeroSpend(t *testing.T) {
	hit := runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindCacheHit, SpanID: "s1", Head: "h1",
		Meta: map[string]any{"avoided_usd": 0.5}}
	rec := Fold([]runlog.Event{hit})

	if len(rec.Parts) != 1 || !rec.Parts[0].AnswerCacheHit || rec.Parts[0].USD != 0 {
		t.Fatalf("parts = %+v, want one cache-hit part with no spend", rec.Parts)
	}
	if rec.AnswerCacheHits != 1 || rec.Total.Calls != 0 || len(rec.ByModel) != 0 {
		t.Errorf("a cache hit was counted as a model call: %+v", rec)
	}
}

func TestFold_UnscoredPartIsNotChecked(t *testing.T) {
	score := runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindScore, SpanID: "s1",
		Score: &runlog.Score{Name: "correct", Value: 1, Source: "ground"}}
	rec := Fold([]runlog.Event{
		finished("s1", "h1", "m1", 10, 10, 0), finished("s2", "h2", "m2", 10, 10, 0), score})

	if got := rec.Parts[0].Check; got != "ground" {
		t.Errorf("scored part check = %q, want ground", got)
	}
	if got := rec.Parts[1].Check; got != NotChecked {
		t.Errorf("unscored part check = %q, want %q", got, NotChecked)
	}
}

func TestFold_EstimatedTokensFlagged(t *testing.T) {
	est := finished("s1", "h1", "m1", 400, 100, 0)
	est.Meta = map[string]any{"tokens_estimated": true}
	rec := Fold([]runlog.Event{est, finished("s2", "h2", "m2", 10, 10, 0)})

	if !rec.Parts[0].Estimated || rec.Parts[1].Estimated {
		t.Errorf("estimated flags = %v, %v; want only the first", rec.Parts[0].Estimated, rec.Parts[1].Estimated)
	}
	if !rec.Total.Estimated || !rec.ByModel["m1"].Estimated || rec.ByModel["m2"].Estimated {
		t.Errorf("totals do not say they include estimates: %+v by model %+v", rec.Total, rec.ByModel)
	}
}

// The parent's done-when: a run with a retry, a cache hit and one scored part.
func TestFold_RecordedRun(t *testing.T) {
	events := []runlog.Event{
		{RunID: "r1", TaskID: "t1", Kind: runlog.KindRoute, Domain: "extract"},
		{RunID: "r1", TaskID: "t1", Kind: runlog.KindError, SpanID: "s1", Head: "h1", Model: "m1", Status: "failed"},
		finished("s2", "h2", "m2", 800, 200, 0.004),
		{RunID: "r1", TaskID: "t1", Kind: runlog.KindScore, SpanID: "s2",
			Score: &runlog.Score{Name: "correct", Value: 1, Source: "match"}},
		{RunID: "r1", TaskID: "t1", Kind: runlog.KindCacheHit, SpanID: "s3", Head: "h2"},
	}
	rec := Fold(events)
	if rec.Total.Calls != 2 || rec.AnswerCacheHits != 1 || !near(rec.Total.USD, 0.004) {
		t.Errorf("totals = %+v, cache hits %d", rec.Total, rec.AnswerCacheHits)
	}
	want := []string{NotChecked, "match", NotChecked}
	for i, p := range rec.Parts {
		if p.Check != want[i] || p.KindOfWork != "extract" {
			t.Errorf("part %d = check %q kind %q, want %q extract", i, p.Check, p.KindOfWork, want[i])
		}
	}
}

func step(task, span, kind, model string, usd float64) []runlog.Event {
	return []runlog.Event{
		{RunID: "r1", TaskID: task, Kind: runlog.KindRoute, Domain: kind},
		{RunID: "r1", TaskID: task, Kind: runlog.KindDispatchFinished, SpanID: span, Model: model,
			InputTokens: 100, OutputTokens: 10, CostUSD: usd},
	}
}

// A workflow mixing a summary step and a code step folds into one record, and
// each part keeps its own kind of work and check.
func TestFold_WorkflowStepsAreOneRequest(t *testing.T) {
	var events []runlog.Event
	events = append(events, step("s1", "a", "summary", "m1", 0.001)...)
	events = append(events, step("s2", "b", "code.go", "m2", 0.002)...)
	events = append(events, step("s3", "c", "review", "m1", 0.003)...)
	events = append(events, runlog.Event{RunID: "r1", TaskID: "s2", Kind: runlog.KindScore, SpanID: "b",
		Score: &runlog.Score{Name: "tests", Value: 1, Source: "go test"}})
	rec := Fold(events)

	if len(rec.Parts) != 3 || rec.TaskID != "" || rec.RunID != "r1" {
		t.Fatalf("record = %+v, want 3 parts of run r1 under no single task", rec)
	}
	kinds := []string{"summary", "code.go", "review"}
	checks := []string{NotChecked, "go test", NotChecked}
	for i, p := range rec.Parts {
		if p.KindOfWork != kinds[i] || p.Check != checks[i] {
			t.Errorf("part %d = %s/%s, want %s/%s", i, p.KindOfWork, p.Check, kinds[i], checks[i])
		}
	}
	if rec.ByModel["m1"].Calls != 2 || !near(rec.Total.USD, 0.006) {
		t.Errorf("totals = %+v by model %+v", rec.Total, rec.ByModel)
	}
}

func TestFold_ParallelTasksAreOneRequest(t *testing.T) {
	batch := runlog.Event{RunID: "r1", Kind: runlog.KindTaskStarted, Agent: "parallel-batch",
		SpanID: runlog.RequestSpanID("r1")}
	events := append([]runlog.Event{batch}, step("t1", "a", "extract", "m1", 0.001)...)
	events = append(events, step("t2", "b", "extract", "m2", 0.001)...)
	rec := Fold(events)
	if len(rec.Parts) != 2 || rec.Total.Calls != 2 || rec.Parts[0].TaskID == rec.Parts[1].TaskID {
		t.Errorf("record = %+v, want both tasks as parts of one request", rec)
	}
}

// Losing swarm attempts were paid for: they are spend, beside the winner.
func TestFold_SwarmLosersCountAsSpend(t *testing.T) {
	attempt := func(span, head, detail string, usd float64) runlog.Event {
		return runlog.Event{RunID: "r1", TaskID: "t1", Kind: runlog.KindAttempt, SpanID: span,
			Head: head, Model: head, Status: "ok", CostUSD: usd, Detail: detail}
	}
	rec := Fold([]runlog.Event{
		attempt("a", "h1", "best · winner", 0.004),
		attempt("b", "h2", "best", 0.002),
		attempt("c", "h3", "best", 0.001),
	})
	if rec.Total.Calls != 3 || !near(rec.Total.USD, 0.007) {
		t.Errorf("totals = %+v, want all three attempts as spend", rec.Total)
	}
}
