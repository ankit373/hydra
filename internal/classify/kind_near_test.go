// SPDX-License-Identifier: MIT

package classify

import (
	"math/rand"
	"testing"
)

const nearDim = 16

// kindCluster is n examples around axis, each with a domain from domains in turn.
func kindCluster(rng *rand.Rand, axis, n int, domains ...string) []Vectored {
	out := make([]Vectored, 0, n)
	for i := range n {
		v := make([]float32, nearDim)
		v[axis] = 1
		for j := range v {
			v[j] += float32(rng.NormFloat64() * 0.05)
		}
		out = append(out, Vectored{Vec: v, Enum: "SIMPLE", Passed: true, Domain: domains[i%len(domains)]})
	}
	return out
}

// nearCorpus is twelve tight clusters, six of them unlabelled work, so the
// corpus baseline sits between clusters and a query inside one is a real neighbourhood.
func nearCorpus() *Corpus {
	rng := rand.New(rand.NewSource(7))
	var ex []Vectored
	ex = append(ex, kindCluster(rng, 0, 12, "summary.meetings")...)
	ex = append(ex, kindCluster(rng, 1, 12, "extraction.invoices", "extraction.receipts")...)
	ex = append(ex, kindCluster(rng, 2, 12, "writing.general", "summary.general")...)
	ex = append(ex, kindCluster(rng, 3, 12, "analysis.general")...)
	ex = append(ex, kindCluster(rng, 4, 12, "answer.general")...)
	ex = append(ex, kindCluster(rng, 5, 12, "code.go")...)
	for a := 6; a < 12; a++ {
		ex = append(ex, kindCluster(rng, a, 12, "default")...)
	}
	return &Corpus{Model: "m", Examples: ex}
}

func axis(i int) []float32 {
	v := make([]float32, nearDim)
	v[i] = 1
	return v
}

func TestKindNear_ClearMajorityIsSure(t *testing.T) {
	g := KindNear(nearCorpus(), axis(0))
	if !g.Sure || g.Kind != "summary" || g.Area != "meetings" || g.Basis != BasisExamples {
		t.Errorf("KindNear = %+v, want sure summary.meetings from examples", g)
	}
	// They agree on the kind but split on the area, so the area is general.
	if g := KindNear(nearCorpus(), axis(1)); !g.Sure || g.Kind != "extraction" || g.Area != "general" {
		t.Errorf("KindNear = %+v, want sure extraction, area general", g)
	}
}

func TestKindNear_SplitVoteIsNotSure(t *testing.T) {
	if g := KindNear(nearCorpus(), axis(2)); g.Sure || g.Kind != "" {
		t.Errorf("KindNear on a 5/5 split = %+v, want not sure", g)
	}
}

func TestKindNear_FarNeighbourhoodIsNotSure(t *testing.T) {
	if g := KindNear(nearCorpus(), axis(nearDim-1)); g.Sure {
		t.Errorf("KindNear far from every example = %+v, want not sure", g)
	}
	if g := KindNear(nil, axis(0)); g.Sure {
		t.Errorf("KindNear with no corpus = %+v, want not sure", g)
	}
}

func TestClassify_RulesWinWhenSure(t *testing.T) {
	g := Classify("Translate this paragraph into French", false, axis(0), nearCorpus())
	if !g.Sure || g.Kind != "translation" || g.Basis != BasisRule {
		t.Errorf("Classify = %+v, want the rules' translation", g)
	}
	g = Classify("Boil this down for the team", false, axis(0), nearCorpus())
	if !g.Sure || g.Kind != "summary" || g.Basis != BasisExamples {
		t.Errorf("Classify = %+v, want summary from the examples", g)
	}
	if g := Classify("hello", false, axis(nearDim-1), nearCorpus()); g.Sure {
		t.Errorf("Classify = %+v, want not sure when neither knows", g)
	}
}

// Held out one at a time, the examples name the kind of prompts the rules miss.
// The share is swept to show what 60, 70 and 80% give on this fixture.
func TestKindNear_HoldOutAccuracyAboveRules(t *testing.T) {
	c := nearCorpus()
	missed := map[string]string{ // phrasings no rule matches
		"summary": "Boil this down for the team", "extraction": "Which supplier and how much?",
		"analysis": "What is going on with churn", "answer": "Look at this and tell me",
		"code": "Make the parser cope with empty input", "writing": "Something warm for the landlord",
	}
	hits := map[float64]int{}
	ruleHits, total := 0, 0
	for i, e := range c.Examples {
		want, _, ok := kindKey(e.Domain)
		if !ok {
			continue
		}
		total++
		if g := KindOf(missed[want], false); g.Sure && g.Kind == want {
			ruleHits++
		}
		for _, share := range []float64{0.6, 0.7, 0.8} {
			if g := c.kindNear(e.Vec, i, share); g.Sure && g.Kind == want {
				hits[share]++
			}
		}
	}
	for _, share := range []float64{0.6, 0.7, 0.8} {
		t.Logf("share %.1f: %d of %d held-out examples named right", share, hits[share], total)
	}
	if hits[KindShare] <= ruleHits {
		t.Errorf("examples named %d, rules %d of %d: the examples add nothing", hits[KindShare], ruleHits, total)
	}
	// The 5/5 writing and summary cluster can never be sure; everything else should be.
	if want := total - 12; hits[KindShare] != want {
		t.Errorf("examples named %d of %d, want %d", hits[KindShare], total, want)
	}
}
