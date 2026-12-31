// SPDX-License-Identifier: MIT

package usage

import (
	"testing"

	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/runlog"
)

// perMillion prices every model at $1 per million input and $2 per million output.
func perMillion(_ string, _ int, u pricing.Usage) float64 {
	return (float64(u.In) + 2*float64(u.Out)) / 1e6
}

// The parent's done-when: parts of 100, 200 and 300 input tokens would each
// have been sent all 600, so the split saved 3*600 - 600 = 1200 input tokens.
func TestBaselines_SplitRequestSavedTokens(t *testing.T) {
	var events []runlog.Event
	for i, in := range []int{100, 200, 300} {
		events = append(events, runlog.Event{RunID: "r1", TaskID: string(rune('a' + i)),
			Kind: runlog.KindDispatchFinished, SpanID: string(rune('a' + i)), Model: "m",
			InputTokens: in, OutputTokens: 50, CostUSD: perMillion("m", 0, pricing.Usage{In: in, Out: 50})})
	}
	b := NaiveSplit(Fold(events), perMillion)

	if b.In != 1800 || b.Out != 150 || b.SavedIn != 1200 {
		t.Errorf("baseline in %d out %d saved %d, want 1800, 150, 1200", b.In, b.Out, b.SavedIn)
	}
	if !near(b.SavedUSD, 1200/1e6) || !b.Estimated {
		t.Errorf("saved $%.6f (estimated %v), want $0.001200 marked as an estimate", b.SavedUSD, b.Estimated)
	}
}

// One call is its own naive split: nothing saved, nothing lost.
func TestBaselines_SingleCallSavesNothing(t *testing.T) {
	rec := Fold([]runlog.Event{{RunID: "r1", TaskID: "t", Kind: runlog.KindDispatchFinished, SpanID: "s",
		Model: "m", InputTokens: 400, OutputTokens: 100, CostUSD: perMillion("m", 0, pricing.Usage{In: 400, Out: 100})}})
	if b := NaiveSplit(rec, perMillion); b.SavedIn != 0 || !near(b.SavedUSD, 0) {
		t.Errorf("saved %d tokens, $%.6f on a single call, want 0", b.SavedIn, b.SavedUSD)
	}
}

// Saved is not clamped: a provider that reported more than the price table
// says shows as a loss, never hidden as zero.
func TestBaselines_SavedCanBeNegative(t *testing.T) {
	rec := Fold([]runlog.Event{{RunID: "r1", TaskID: "t", Kind: runlog.KindDispatchFinished, SpanID: "s",
		Model: "m", InputTokens: 1000, OutputTokens: 0, CostUSD: 0.002}})
	if b := NaiveSplit(rec, perMillion); b.SavedUSD >= 0 {
		t.Errorf("saved $%.6f, want negative: the actual call cost more than the baseline prices", b.SavedUSD)
	}
}
