// SPDX-License-Identifier: MIT

package ope

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

// routerSim is a router whose choice depends on the request: easy requests (60%) go
// to tier 5, hard ones to tier 3, and with chance eps the pick is uniform over both.
type routerSim struct {
	eps    float64
	noTier float64 // share of requests where tier 5 is not on offer, only tiers 3 and 4
}

// Tier 5 passes 93.5% of easy requests and 16% of hard ones, so "always tier 5"
// passes 0.6 x 0.935 + 0.4 x 0.16 = 62.5%. The router's own tier 5 rows are the easy ones.
const alwaysTier5 = 0.625

func (s routerSim) log(rng *rand.Rand, n int) (ds []Decision, values, probs []float64) {
	for range n {
		easy := rng.Float64() < 0.6
		offered := []int{3, 5}
		if easy {
			offered = []int{5, 3}
		}
		if rng.Float64() < s.noTier {
			offered = []int{3, 4}
		}
		pick, prob := offered[0], 1-s.eps/2
		if s.eps == 0 {
			prob = 1
		} else if rng.Float64() < s.eps && rng.IntN(2) == 1 {
			pick, prob = offered[1], s.eps/2
		}
		pass := 0.98
		if pick == 5 {
			pass = 0.16
			if easy {
				pass = 0.935
			}
		}
		ds = append(ds, Decision{Head: string(rune('0' + pick)), Tier: pick})
		values = append(values, boolVal(rng.Float64() < pass))
		probs = append(probs, prob)
	}
	return ds, values, probs
}

func (s routerSim) samples(rng *rand.Rand, n int) []CounterfactualSample {
	ds, values, probs := s.log(rng, n)
	target, _, _ := Score(PinnedTier{Tier: 5}, ds)
	samples := make([]CounterfactualSample, n)
	for i := range samples {
		samples[i] = CounterfactualSample{Value: values[i], LoggedProb: probs[i], TargetProb: target[i]}
	}
	return samples
}

func (s routerSim) evaluate(rng *rand.Rand, n int) (Estimate, error) {
	return Evaluate(s.samples(rng, n), Options{Seed: 1, PassRate: true})
}

func TestEvaluate_RefusesATierTheRouterChoseByRequest(t *testing.T) {
	est, err := routerSim{}.evaluate(rand.New(rand.NewPCG(2367, 1)), 2000)
	if !errors.Is(err, ErrInsufficientSupport) {
		t.Fatalf("estimate %.3f, error %v: the truth is %.3f and the log cannot show it", est.Mean, err, alwaysTier5)
	}
	if math.Abs(est.Unsupported-0.4) > 0.05 || math.Abs(est.MeanWeight-0.6) > 0.05 {
		t.Errorf("unsupported %.2f, mean weight %.2f, want about 0.40 and 0.60", est.Unsupported, est.MeanWeight)
	}
}

// Over many logs: an answerable one is answered with the truth, and one that leaves
// out part of the requests is refused.
func TestEvaluate_AgainstKnownTruthOverManyLogs(t *testing.T) {
	const logs, rows = 200, 1000
	cases := []struct {
		name             string
		sim              routerSim
		minRefuse, maxRe float64
	}{
		{"explores 30%", routerSim{eps: 0.3}, 0, 0.08},
		{"explores 5%", routerSim{eps: 0.05}, 0, 0.08},
		{"tier missing for 30% of requests", routerSim{eps: 0.3, noTier: 0.3}, 0.95, 1},
	}
	for _, c := range cases {
		rng := rand.New(rand.NewPCG(2367, 2))
		refused, covered, sum := 0.0, 0.0, 0.0
		for range logs {
			est, err := c.sim.evaluate(rng, rows)
			if err != nil {
				refused++
				continue
			}
			sum += est.Mean
			if est.Lo <= alwaysTier5 && alwaysTier5 <= est.Hi {
				covered++
			}
		}
		if share := refused / logs; share < c.minRefuse || share > c.maxRe {
			t.Errorf("%s: refused %.3f of logs, want %.2f to %.2f", c.name, share, c.minRefuse, c.maxRe)
		}
		answered := logs - refused
		if answered == 0 {
			t.Logf("%s: refused every log", c.name)
			continue
		}
		t.Logf("%s: refused %.1f%%, mean estimate %.3f (truth %.3f), interval covers it %.1f%%",
			c.name, 100*refused/logs, sum/answered, alwaysTier5, 100*covered/answered)
		if math.Abs(sum/answered-alwaysTier5) > 0.02 {
			t.Errorf("%s: mean estimate %.3f, truth %.3f", c.name, sum/answered, alwaysTier5)
		}
		if covered/answered < 0.90 {
			t.Errorf("%s: the 95%% interval covers the truth in %.1f%% of logs", c.name, 100*covered/answered)
		}
	}
}
