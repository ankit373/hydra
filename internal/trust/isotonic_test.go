// SPDX-License-Identifier: MIT

package trust

import (
	"errors"
	"math"
	"math/rand"
	"testing"

	"github.com/ankit373/hydra/internal/reliability"
)

// randomTallies draws n tallies of one to five verdicts each, unsorted on purpose.
func randomTallies(rng *rand.Rand, n int) []tally {
	points := make([]tally, n)
	for i := range points {
		size := 1 + rng.Intn(5)
		points[i] = tally{hits: float64(rng.Intn(size + 1)), n: float64(size), expected: float64(size) / 2}
	}
	return points
}

func TestPAV_OutputIsMonotone(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for trial := 0; trial < 200; trial++ {
		blocks := pav(randomTallies(rng, 1+rng.Intn(60)))
		for i := 1; i < len(blocks); i++ {
			if blocks[i].rate() < blocks[i-1].rate() {
				t.Fatalf("trial %d: block %d rate %v < block %d rate %v",
					trial, i, blocks[i].rate(), i-1, blocks[i-1].rate())
			}
		}
	}
}

// A pooled block's rate comes from its own pooled counts, never the total's.
func TestPAV_PoolsViolatorsOnTheirOwnCounts(t *testing.T) {
	tests := []struct {
		name   string
		points []tally
		want   []block
	}{
		{
			name: "already ordered",
			points: []tally{
				{hits: 0, n: 1},
				{hits: 1, n: 1},
			},
			want: []block{
				{tally: tally{hits: 0, n: 1}, first: 0},
				{tally: tally{hits: 1, n: 1}, first: 1},
			},
		},
		{
			name: "one violator",
			points: []tally{
				{hits: 1, n: 1},
				{hits: 0, n: 1},
			},
			want: []block{
				{tally: tally{hits: 1, n: 2}, first: 0},
			},
		},
		{
			name: "cascade",
			points: []tally{
				{hits: 2, n: 2},
				{hits: 1, n: 2},
				{hits: 0, n: 2},
			},
			want: []block{
				{tally: tally{hits: 3, n: 6}, first: 0},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := pav(tc.points)
			if len(got) != len(tc.want) {
				t.Fatalf("pav = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("pav = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// overconfidentSource states p but is right only at 0.5+0.4(p-0.5): it is
// sure of itself at the ends where it is barely better than a coin.
func overconfidentSource(rng *rand.Rand, n int) []reliability.Observation {
	obs := make([]reliability.Observation, n)
	for i := range obs {
		stated := rng.Float64()
		actual := 0.5 + 0.4*(stated-0.5)
		obs[i] = reliability.Observation{Predicted: stated, Correct: rng.Float64() < actual}
	}
	return obs
}

// repeated returns n verdicts at one stated value, the first hits of them right.
func repeated(stated float64, n, hits int) []reliability.Observation {
	obs := make([]reliability.Observation, n)
	for i := range obs {
		obs[i] = reliability.Observation{Predicted: stated, Correct: i < hits}
	}
	return obs
}

func TestFitCorrection_IsMonotone(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	c, err := fitCorrection(overconfidentSource(rng, 500), evenOdds)
	if err != nil {
		t.Fatal(err)
	}
	prev := c.apply(0)
	for step := 1; step <= 1000; step++ {
		stated := float64(step) / 1000
		got := c.apply(stated)
		if got < prev {
			t.Fatalf("apply(%v) = %v, below apply at a lower stated value (%v)", stated, got, prev)
		}
		prev = got
	}
}

// The measurement the issue asks for: ECE on a held-out split, before and after.
func TestFitCorrection_ShrinksHeldOutErrorOnOverconfidentSource(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	train := overconfidentSource(rng, 2000)
	heldOut := overconfidentSource(rng, 2000)

	c, err := fitCorrection(train, evenOdds)
	if err != nil {
		t.Fatal(err)
	}
	corrected := make([]reliability.Observation, len(heldOut))
	for i, o := range heldOut {
		corrected[i] = reliability.Observation{Predicted: c.apply(o.Predicted), Correct: o.Correct}
	}
	before, err := reliability.Evaluate(heldOut, 0)
	if err != nil {
		t.Fatal(err)
	}
	after, err := reliability.Evaluate(corrected, 0)
	if err != nil {
		t.Fatal(err)
	}
	if after.ECE >= before.ECE/2 {
		t.Errorf("held-out ECE %.4f -> %.4f, want the correction to at least halve it", before.ECE, after.ECE)
	}
}

func TestFitCorrection_BelowFloorIsRefused(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	few := overconfidentSource(rng, reliability.MinObservations-1)
	if _, err := fitCorrection(few, evenOdds); !errors.Is(err, reliability.ErrTooFew) {
		t.Fatalf("err = %v, want ErrTooFew", err)
	}
}

func TestFitCorrection_RefusesNonProbability(t *testing.T) {
	tests := []struct {
		name   string
		stated float64
	}{
		{name: "negative", stated: -0.1},
		{name: "above one", stated: 1.5},
		{name: "NaN", stated: math.NaN()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obs := overconfidentSource(rand.New(rand.NewSource(6)), reliability.MinObservations)
			obs[3].Predicted = tc.stated
			if _, err := fitCorrection(obs, evenOdds); err == nil {
				t.Fatalf("stated %v was accepted", tc.stated)
			}
		})
	}
}

// Three right answers are worth what three verdicts support, however many sit below them.
func TestFitCorrection_BoundsEachBlockByItsOwnCount(t *testing.T) {
	obs := append(repeated(0.6, 1000, 600), repeated(0.99, 3, 3)...)
	c, err := fitCorrection(obs, evenOdds)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.apply(0.99), 4.0/5; got != want {
		t.Errorf("apply(0.99) = %v, want the three-verdict bound %v", got, want)
	}
}

// A perfect source stating a different value each time must not count against itself.
func TestFitCorrection_PoolsEqualRates(t *testing.T) {
	obs := make([]reliability.Observation, 0, 200)
	for i := range 200 {
		stated := 0.9 + 0.1*float64(i)/200
		obs = append(obs, reliability.Observation{Predicted: stated, Correct: true})
	}
	c, err := fitCorrection(obs, evenOdds)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.apply(0.99), 201.0/202; got != want {
		t.Errorf("apply(0.99) = %v for a source right 200 of 200, want %v", got, want)
	}
}

// Corrections share the calibration store's key, so "" and "default" are one cell.
// A cell with too few verdicts, or a value that is not a probability, is left alone.
func TestCorrections_ApplyOnlyWhereThereIsARecord(t *testing.T) {
	cs := FitCorrections(map[reliability.Key]*reliability.Tally{
		{Source: "head-a"}:               {Observations: repeated(0.95, 98, 79)},
		{Source: "head-b"}:               {Observations: repeated(0.95, reliability.MinObservations-1, 0)},
		{Source: "head-a", Domain: "go"}: {Observations: append(repeated(0.9, 30, 30), repeated(1.5, 1, 1)...)},
	})
	for _, tc := range []struct {
		source, domain string
		stated, want   float64
	}{
		{"head-a", DefaultDomain, 0.95, 0.8},
		{"head-b", DefaultDomain, 0.95, 0.95},
		{"head-a", "go", 0.95, 0.95}, // its record is unusable
		{"head-a", "summary", 0.95, 0.95},
		{"head-a", DefaultDomain, 1.2, 1.2},
	} {
		if got := cs.Apply(tc.source, tc.domain, tc.stated); got != tc.want {
			t.Errorf("Apply(%s, %q, %v) = %v, want %v", tc.source, tc.domain, tc.stated, got, tc.want)
		}
	}
	if got := (Corrections{}).Apply("head-a", "", 0.7); got != 0.7 {
		t.Errorf("no corrections = %v, want the stated 0.7", got)
	}
}
