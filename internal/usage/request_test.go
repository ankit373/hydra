// SPDX-License-Identifier: MIT

package usage

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/testutil"
)

func parts(n int) []runlog.Event {
	var events []runlog.Event
	for i := range n {
		events = append(events, runlog.Event{RunID: "r1", TaskID: fmt.Sprintf("t%d", i),
			Kind: runlog.KindDispatchFinished, SpanID: fmt.Sprintf("s%d", i),
			ParentSpanID: runlog.RequestSpanID("r1"), Model: "some-provider/a-long-model-name",
			InputTokens: 100, OutputTokens: 20, CostUSD: 0.001})
	}
	return events
}

func TestRequestEvent_MatchesFold(t *testing.T) {
	rec := Fold(parts(3))
	e, err := RequestEvent(rec, NaiveSplit(rec, perMillion), runlog.Event{SpanID: "root"})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := ReadRequest(e)
	if !ok || e.SpanID != "root" {
		t.Fatalf("event %+v does not read back as a request on its owner's span", e)
	}
	if got.Total != rec.Total || len(got.Parts) != 3 || got.NaiveSplit.SavedIn != 600 {
		t.Errorf("read back %+v, want the fold's totals %+v and its baseline", got.Total, rec.Total)
	}
}

// A very wide request keeps its totals but lists only the first parts, so the
// event stays one atomic append.
func TestRequestEvent_WideRequestFitsOneEvent(t *testing.T) {
	rec := Fold(parts(500))
	e, err := RequestEvent(rec, NaiveSplit(rec, perMillion), runlog.Event{RunID: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(e)
	if len(raw) > runlog.MaxEventBytes {
		t.Errorf("request event is %d bytes, over the %d cap", len(raw), runlog.MaxEventBytes)
	}
	got, _ := ReadRequest(e)
	if len(got.Parts) != MaxRequestParts || got.PartsOmitted != 500-MaxRequestParts || got.Total.Calls != 500 {
		t.Errorf("parts %d omitted %d calls %d", len(got.Parts), got.PartsOmitted, got.Total.Calls)
	}
}

// What a workflow and a parallel batch do: open the request, run parts under
// it, close it. One request event, on the request span, totals equal the fold.
func TestOpen_WritesOneRequestEvent(t *testing.T) {
	testutil.NewSandbox(t)
	rl := runlog.New("r1")
	closeRequest := Open(rl, "workflow", "wf-1")
	for _, e := range parts(3) {
		if err := rl.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	closeRequest(perMillion)

	events, err := runlog.Load("r1")
	if err != nil {
		t.Fatal(err)
	}
	var reqs []Request
	for _, e := range events {
		if r, ok := ReadRequest(e); ok {
			if e.SpanID != runlog.RequestSpanID("r1") {
				t.Errorf("request event on span %q, want the request span", e.SpanID)
			}
			reqs = append(reqs, r)
		}
	}
	if len(reqs) != 1 {
		t.Fatalf("%d request events, want 1", len(reqs))
	}
	if want := Fold(events).Total; reqs[0].Total != want || want.Calls != 3 {
		t.Errorf("request totals %+v, folding the spans gives %+v", reqs[0].Total, want)
	}
	if last := events[len(events)-1]; last.Kind != runlog.KindTaskFinished || last.SpanID != runlog.RequestSpanID("r1") {
		t.Errorf("last event %s on %s, want the request span closed", last.Kind, last.SpanID)
	}
}

// PriceFrom is the table's own price, and zero when there is no table, so a
// dispatcher that loaded no pricing still writes a record rather than failing.
func TestPriceFrom_TableOrZero(t *testing.T) {
	testutil.NewSandbox(t)
	u := pricing.Usage{In: 1000, Out: 100}
	if got := PriceFrom(nil)("m", 1, u); got != 0 {
		t.Errorf("no table priced a call at %v, want 0", got)
	}
	db := pricing.Load()
	if got, want := PriceFrom(db)("m", 1, u), db.CostForUsage("m", 1, u); got != want {
		t.Errorf("PriceFrom = %v, the table says %v", got, want)
	}
}

// Finish with a task folds only that task, and a task with no parts writes nothing.
func TestFinish_OneTaskAndNothingToWrite(t *testing.T) {
	testutil.NewSandbox(t)
	rl := runlog.New("r1")
	for _, e := range parts(2) {
		if err := rl.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := Finish(rl, "t0", perMillion, runlog.Event{TaskID: "t0"}); err != nil {
		t.Fatal(err)
	}
	if err := Finish(rl, "no-such-task", perMillion, runlog.Event{}); err != nil {
		t.Fatal(err)
	}
	events, err := runlog.Load("r1")
	if err != nil {
		t.Fatal(err)
	}
	var reqs []Request
	for _, e := range events {
		if r, ok := ReadRequest(e); ok {
			reqs = append(reqs, r)
		}
	}
	if len(reqs) != 1 || reqs[0].Total.Calls != 1 || reqs[0].TaskID != "t0" {
		t.Errorf("request events = %+v, want one record of task t0's single call", reqs)
	}
	if _, ok := ReadRequest(events[0]); ok {
		t.Error("a dispatch event read as a request")
	}
}

// An answer-cache hit is not a call, so the naive baseline sends it nothing.
func TestBaselines_CacheHitIsNotACall(t *testing.T) {
	rec := Fold([]runlog.Event{{RunID: "r1", TaskID: "t", Kind: runlog.KindCacheHit, SpanID: "s"}})
	if b := NaiveSplit(rec, perMillion); b.In != 0 || b.USD != 0 {
		t.Errorf("baseline %+v for a cache hit, want nothing", b)
	}
}
