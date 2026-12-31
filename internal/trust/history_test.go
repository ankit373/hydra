// SPDX-License-Identifier: MIT

package trust

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/reliability"
)

// world is a set of models and the kind of work they face. On a hard task every model
// is right only a fifth of the time or so, which is what makes them fail together.
type world struct {
	models  int
	rate    float64 // each model's pass rate on ordinary tasks
	hard    float64 // share of tasks that are hard
	onHard  float64 // each model's pass rate on those
	wrongs  int     // how many different wrong answers there are to give
	outside bool    // calibrated from records outside any run, where nothing is shared
}

func (w world) sources() []Source {
	out := make([]Source, w.models)
	for i := range out {
		out[i].ID = fmt.Sprintf("m%d", i)
	}
	return out
}

type answers map[string]string

func (a answers) Execute(_ context.Context, s Source, _ Task) (Answer, error) {
	return Answer{Text: a[s.ID]}, nil
}

func (w world) task(rng *rand.Rand) answers {
	rate := w.rate
	if rng.Float64() < w.hard {
		rate = w.onHard
	}
	out := answers{}
	for _, s := range w.sources() {
		out[s.ID] = "right"
		if rng.Float64() >= rate {
			out[s.ID] = fmt.Sprintf("wrong %d", rng.IntN(w.wrongs))
		}
	}
	return out
}

// tallied is what a stretch of runs stated and what was true.
type tallied struct{ runs, stated, right, accepted, wrong float64 }

func (a tallied) String() string {
	return fmt.Sprintf("stated %.3f, right %.3f, accepted %.1f%% of which %.1f%% wrong",
		a.stated/a.runs, a.right/a.runs, 100*a.accepted/a.runs, 100*a.errorRate())
}

func (a tallied) errorRate() float64 { return a.wrong / max(a.accepted, 1) }

// live runs work through Run the way --confidence does, each outcome training the next
// run, and tallies the runs before and after the first `settle`.
func (w world) live(t *testing.T, target float64, runs, settle int, history bool) (early, late tallied) {
	t.Helper()
	for rep := range 12 {
		rng := rand.New(rand.NewPCG(2365, uint64(rep)))
		cal, err := New("")
		if err != nil {
			t.Fatal(err)
		}
		if w.outside {
			overall := w.rate*(1-w.hard) + w.onHard*w.hard
			for _, s := range w.sources() {
				for i := range 100 {
					actual := OutcomeFor(i%2 == 0)
					judgedWell := rng.Float64() < overall
					_ = cal.Update(s.ID, "", (actual == OutcomeCorrect) == judgedWell, actual)
				}
			}
		}
		var past []reliability.Observation
		for i := range runs {
			opts := []RunOption{AllowNoEvidence(), WithCoAgreement(&CoAgreement{})}
			if history {
				opts = append(opts, WithHistory(past))
			}
			res, err := Run(context.Background(), Task{}, w.sources(), w.task(rng), cal, Target{Confidence: target}, opts...)
			if err != nil {
				t.Fatal(err)
			}
			right := res.Candidate == "right"
			past = append(past, reliability.Observation{Predicted: res.RawConfidence, Correct: right})
			if _, err := ApplyRunOutcome(cal, "", res.Ledger, OutcomeFor(right)); err != nil {
				t.Fatal(err)
			}
			tally := &late
			if i < settle {
				tally = &early
			}
			tally.runs++
			tally.stated += res.Confidence
			if right {
				tally.right++
			}
			if res.Decision == DecisionAccept {
				tally.accepted++
				if !right {
					tally.wrong++
				}
			}
		}
	}
	return early, late
}

// Three independent models, each right 85% of the time, trained from the runs' own
// outcomes. Even odds undersold them by 23 points and never accepted.
func TestRun_HistoryStatesWhatIndependentModelsAreWorth(t *testing.T) {
	const target = 0.95
	w := world{models: 3, rate: 0.85, wrongs: 5}
	_, even := w.live(t, target, 400, 50, false)
	early, late := w.live(t, target, 400, 50, true)
	t.Logf("even odds:    %v", even)
	t.Logf("with history: %v (first 50 runs: %v)", late, early)
	if gap := even.right/even.runs - even.stated/even.runs; gap < 0.15 || even.accepted > 0 {
		t.Fatalf("the simulation no longer shows the gap it guards against: %v", even)
	}
	if gap := math.Abs(late.right/late.runs - late.stated/late.runs); gap > 0.10 {
		t.Errorf("stated and real accuracy are %.3f apart: %v", gap, late)
	}
	if late.accepted < late.runs/2 {
		t.Errorf("accepts too few of answers that are right 95%% of the time: %v", late)
	}
	if early.errorRate() > 1-target || late.errorRate() > 1-target {
		t.Errorf("over the stated error: first 50 %v, then %v", early, late)
	}
}

// Eight models that fail together on a fifth of the work. Records from outside any run
// cannot show that, so agreement looks like proof until outcomes come back.
func TestRun_HistoryCatchesModelsThatFailTogether(t *testing.T) {
	const target = 0.95
	w := world{models: 8, rate: 0.97, hard: 0.2, onHard: 0.3, wrongs: 1, outside: true}
	evenEarly, even := w.live(t, target, 400, 50, false)
	early, late := w.live(t, target, 400, 50, true)
	t.Logf("even odds:    %v (first 50 runs: %v)", even, evenEarly)
	t.Logf("with history: %v (first 50 runs: %v)", late, early)
	if evenEarly.errorRate() < 0.12 || even.errorRate() < 0.07 {
		t.Fatalf("the simulation no longer shows the error it guards against: %v, then %v", evenEarly, even)
	}
	if late.errorRate() > 1-target {
		t.Errorf("after 50 outcomes %.1f%% of accepted answers were wrong at a target of %.0f%%", 100*late.errorRate(), 100*target)
	}
	if early.errorRate() >= evenEarly.errorRate() {
		t.Errorf("first 50 runs: %v, no better than %v", early, evenEarly)
	}
}

func TestStartLogOdds_NeedsARecord(t *testing.T) {
	srcs := []Source{{ID: "a"}, {ID: "b"}}
	record := func(right, wrong int) *Calibrator {
		cal, err := New("")
		if err != nil {
			t.Fatal(err)
		}
		for i := range right + wrong {
			_ = cal.Update("a", "summary", true, OutcomeFor(i < right))
		}
		_ = cal.Update("other", "summary", true, OutcomeIncorrect) // not asked, so not counted
		return cal
	}
	for _, tc := range []struct {
		right, wrong int
		want         float64
	}{
		{0, 0, 0.5},
		{3, 0, 0.5},     // Wilson's lower bound on 3 of 3 is 0.44
		{90, 10, 0.826}, // and on 90 of 100, 0.826
		{2, 8, 3.0 / 12},
	} {
		if got := sigmoid(startLogOdds(record(tc.right, tc.wrong), srcs, "summary")); math.Abs(got-tc.want) > 0.001 {
			t.Errorf("%d right, %d wrong starts at %.3f, want %.3f", tc.right, tc.wrong, got, tc.want)
		}
	}
	if got := startLogOdds(record(90, 10), srcs, "extraction"); got != 0 {
		t.Errorf("another kind of work starts at %v, want even odds", got)
	}
}

func TestTighten_OnlyLowersAndOnlyWithARecord(t *testing.T) {
	reached := append(repeated(0.97, 40, 32), repeated(0.80, 100, 100)...) // below the target, not read
	lower := tighten(reached, 0.95)
	if got, want := lower(0.97), (32+2*0.97)/42; got != want {
		t.Errorf("0.97 became %v, want %v", got, want)
	}
	if got := lower(0.90); got != 0.90 {
		t.Errorf("a confidence under the target became %v", got)
	}
	if got := tighten(repeated(0.995, 40, 40), 0.99)(0.995); got != 0.995 {
		t.Errorf("40 of 40 right lowered 0.995 to %v", got)
	}
	if got := tighten(repeated(0.97, reliability.MinObservations-1, 0), 0.95)(0.97); got != 0.97 {
		t.Errorf("%d outcomes are too few to say, got %v", reliability.MinObservations-1, got)
	}
}

func TestPastRuns_JoinsOutcomesToTheUncorrectedConfidence(t *testing.T) {
	dir := t.TempDir()
	runs, marks := filepath.Join(dir, "trust.jsonl"), filepath.Join(dir, "applied.jsonl")
	for _, r := range []RunLog{
		{SpanID: "right", Domain: "summary", FinalConf: 0.8, RawConf: 0.97},
		{SpanID: "wrong", Domain: "summary", FinalConf: 0.96, RawConf: 0.96},
		{SpanID: "old", Domain: "summary", FinalConf: 0.96},
		{SpanID: "elsewhere", Domain: "extraction", FinalConf: 0.96, RawConf: 0.96},
		{SpanID: "unjudged", Domain: "summary", FinalConf: 0.96, RawConf: 0.96},
	} {
		if err := LogRun(runs, r); err != nil {
			t.Fatal(err)
		}
	}
	for span, o := range map[string]Outcome{"right": OutcomeCorrect, "wrong": OutcomeIncorrect, "old": OutcomeCorrect, "elsewhere": OutcomeCorrect} {
		if err := MarkApplied(marks, span, o); err != nil {
			t.Fatal(err)
		}
	}
	got, err := PastRuns(runs, marks, "summary")
	if err != nil {
		t.Fatal(err)
	}
	want := []reliability.Observation{{Predicted: 0.97, Correct: true, Ref: "right"}, {Predicted: 0.96, Ref: "wrong"}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("past runs = %+v, want %+v", got, want)
	}
	if got, err := PastRuns(runs, filepath.Join(dir, "none"), "summary"); err != nil || got != nil {
		t.Errorf("no outcomes = %v, %v", got, err)
	}
}

func TestRun_StartAtMostCapsTheStart(t *testing.T) {
	cal, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	calibrateSymmetric(cal, "a", "", 0.9, 200)
	for range 200 {
		_ = cal.Update("a", "", true, OutcomeCorrect)
	}
	conf := func(opts ...RunOption) float64 {
		res, err := Run(context.Background(), Task{}, []Source{{ID: "a"}}, answers{"a": "x"}, cal,
			Target{Confidence: 0.9999}, append(opts, WithCoAgreement(&CoAgreement{}))...)
		if err != nil {
			t.Fatal(err)
		}
		return res.Confidence
	}
	even, started := conf(), conf(WithHistory(nil))
	if started <= even {
		t.Fatalf("history starts at %v, even odds at %v", started, even)
	}
	if got := conf(WithHistory(nil), StartAtMost(0.5)); got != even {
		t.Errorf("a start capped at one half gives %v, want %v", got, even)
	}
}
