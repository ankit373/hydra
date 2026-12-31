// SPDX-License-Identifier: MIT

package aver

import (
	"math/rand/v2"
	"testing"
)

// staggered is a verdict log where check a judged the first answers, b the next,
// and no wrong answer was judged by both. Each passes a wrong answer with chance p.
func staggered(rng *rand.Rand, wrong int, p float64) []Answer {
	var in []Answer
	for _, check := range []string{"a", "b"} {
		for range wrong {
			in = append(in, Answer{Kind: "k", Head: "m", Verdicts: map[string]bool{check: rng.Float64() < p}})
		}
		in = append(in, rights(50, check)...)
	}
	return in
}

// falseAccepts is the share of wrong answers accepted at alpha when a and b always
// give the same verdict, so the pair is worth one check.
func falseAccepts(rng *rand.Rand, t Table, alpha, p float64, trials int) float64 {
	accepted := 0
	for range trials {
		passed := rng.Float64() < p
		run := NewRun(Bar(alpha, 1))
		for _, c := range t.Cells {
			run.Add(StepFor(c, passed))
		}
		if run.Accepted() {
			accepted++
		}
	}
	return float64(accepted) / float64(trials)
}

func TestGate_ChecksThatNeverOverlappedStayWithinAlpha(t *testing.T) {
	const (
		alpha     = 0.05
		p         = 0.10
		logs      = 40
		perLog    = 2000
		threeSEs  = 0.0033 // 3 sqrt(0.05 x 0.95 / 40000)
		wrongEach = 200
	)
	rng := rand.New(rand.NewPCG(2364, 1))
	var ungated, gated float64
	untestable := 0
	for range logs {
		in := staggered(rng, wrongEach, p)
		tab, g := gate(t, in)
		untestable += g.Untestable
		ungated += falseAccepts(rng, tab, alpha, p, perLog) / logs
		gated += falseAccepts(rng, g.Apply(tab), alpha, p, perLog) / logs
	}
	t.Logf("wrong answers accepted at alpha %.2f: %.4f multiplied, %.4f gated", alpha, ungated, gated)
	if ungated < 2*alpha-0.01 {
		t.Fatalf("the simulation no longer shows the error it guards against: %.4f", ungated)
	}
	if gated > alpha+threeSEs {
		t.Fatalf("accepted %.4f of wrong answers at a stated %.2f", gated, alpha)
	}
	if untestable != logs {
		t.Fatalf("%d of %d logs counted the pair as untestable", untestable, logs)
	}
}

func TestGate_SkippedCheckLinksNobody(t *testing.T) {
	// a and b are separated on 100 shared wrong answers. c only ever judged right
	// answers, so it is skipped and must not join a and b through itself.
	var in []Answer
	for i := range 100 {
		in = append(in, Answer{Kind: "k", Head: "m", Verdicts: map[string]bool{"a": i < 30, "b": i >= 30 && i < 60}})
	}
	in = append(in, rights(50, "a", "b", "c")...)
	if _, g := gate(t, in); g.Untestable != 0 || len(g.Groups) != 0 {
		t.Fatalf("a check that counts for nothing linked others: %+v", g)
	}
}

func TestGate_OnlyTheTablesChecks(t *testing.T) {
	// old and new never overlapped. An answer only new ran on is judged by new alone.
	rng := rand.New(rand.NewPCG(2364, 2))
	in := staggered(rng, 200, 0.10)
	tab, _ := gate(t, in)
	one := Gate(in, tab.For("k", "m", map[string]bool{"b": true}))
	if one.Untestable != 0 || len(one.Groups) != 0 {
		t.Fatalf("a check that did not run was linked: %+v", one)
	}
	both := Gate(in, tab.For("k", "m", map[string]bool{"a": true, "b": false}))
	if both.Untestable != 1 {
		t.Fatalf("both ran, so they are linked: %+v", both)
	}
}
