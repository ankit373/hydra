// SPDX-License-Identifier: MIT

package trust

import (
	"fmt"
	"slices"
	"sort"

	"github.com/ankit373/hydra/internal/reliability"
)

// correction maps a source's stated probability to the accuracy it was measured
// to have. Build one with fitCorrection; there is no identity value.
type correction struct {
	from []float64 // lowest stated probability in each block, ascending
	to   []float64 // that block's smoothed accuracy, nondecreasing
}

// tally is a run of verdicts: how many there were, how many were right, and the sum of
// what each was expected to be before anything was judged.
type tally struct {
	hits, n, expected float64
}

// rate counts the expectation as two more verdicts, so a few that went all one way stay
// finite evidence instead of a certainty. At even odds it is the rule of succession.
func (t tally) rate() float64 { return (t.hits + 2*t.expected/t.n) / (t.n + 2) }

// evenOdds expects nothing of a source's own number until verdicts bear it out.
func evenOdds(float64) float64 { return 0.5 }

// asStated expects the number to be right until verdicts say otherwise.
func asStated(stated float64) float64 { return stated }

// fitCorrection fits a nondecreasing step function from stated probability to
// observed accuracy. Sorting is O(n log n); pooling adjacent violators is O(n).
func fitCorrection(obs []reliability.Observation, expect func(stated float64) float64) (correction, error) {
	if len(obs) < reliability.MinObservations {
		need := reliability.MinObservations
		return correction{}, fmt.Errorf("%w: have %d, need %d", reliability.ErrTooFew, len(obs), need)
	}
	if err := checkProbabilities(obs); err != nil {
		return correction{}, err
	}
	sorted := slices.Clone(obs)
	slices.SortFunc(sorted, func(a, b reliability.Observation) int {
		return compareFloat(a.Predicted, b.Predicted)
	})

	// Equal stated values pool into one tally first, so apply stays a function.
	var stated []float64
	var points []tally
	for _, o := range sorted {
		hit := 0.0
		if o.Correct {
			hit = 1
		}
		last := len(stated) - 1
		if last >= 0 && stated[last] == o.Predicted {
			points[last].hits += hit
			points[last].n++
			points[last].expected += expect(o.Predicted)
			continue
		}
		stated = append(stated, o.Predicted)
		points = append(points, tally{hits: hit, n: 1, expected: expect(o.Predicted)})
	}

	var c correction
	for _, b := range pav(points) {
		c.from = append(c.from, stated[b.first])
		c.to = append(c.to, b.rate())
	}
	return c, nil
}

// apply returns the corrected probability. A stated value below the first block
// takes that block's accuracy, since nothing lower was ever observed.
func (c correction) apply(stated float64) float64 {
	next := sort.Search(len(c.from), func(i int) bool { return c.from[i] > stated })
	return c.to[max(next-1, 0)]
}

// block is a run of adjacent points pooled together, starting at index first.
type block struct {
	tally
	first int
}

// pav pools adjacent points until each block's own rate is nondecreasing. Each
// point is pushed once and merged away at most once, so the pass is O(n).
func pav(points []tally) []block {
	stack := make([]block, 0, len(points))
	for i, p := range points {
		stack = append(stack, block{tally: p, first: i})
		for len(stack) > 1 {
			top := stack[len(stack)-1]
			prev := stack[len(stack)-2]
			// Ties pool too: each smoothed block of one would cap a perfect run at 2/3.
			if prev.rate() < top.rate() {
				break
			}
			stack = stack[:len(stack)-1]
			stack[len(stack)-1].hits += top.hits
			stack[len(stack)-1].n += top.n
			stack[len(stack)-1].expected += top.expected
		}
	}
	return stack
}

// Corrections is one correction per (source, domain), keyed the way the calibration
// store is. The zero value corrects nothing.
type Corrections struct {
	byKey map[calibKey]correction
}

// FitCorrections fits every record with enough verdicts; the rest state what they state.
func FitCorrections(records map[reliability.Key]*reliability.Tally) Corrections {
	cs := Corrections{byKey: map[calibKey]correction{}}
	for k, t := range records {
		if c, err := fitCorrection(t.Observations, evenOdds); err == nil {
			cs.byKey[keyFor(k.Source, k.Domain)] = c
		}
	}
	return cs
}

// Apply is how often this source was right when it stated about this much. Until it
// has reliability.MinObservations verdicts, that is the stated value itself.
func (cs Corrections) Apply(source, domain string, stated float64) float64 {
	c, ok := cs.byKey[keyFor(source, domain)]
	if !ok || !isProbability(stated) {
		return stated
	}
	return c.apply(stated)
}

// checkProbabilities refuses rather than clamps, as reliability.Evaluate does: a
// value outside [0,1] means the caller handed over something that is not a probability.
func checkProbabilities(obs []reliability.Observation) error {
	for i, o := range obs {
		if !isProbability(o.Predicted) {
			return fmt.Errorf("trust: observation %d stated %v, not a probability", i, o.Predicted)
		}
	}
	return nil
}

func isProbability(p float64) bool { return p >= 0 && p <= 1 }

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
