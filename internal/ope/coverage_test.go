// SPDX-License-Identifier: MIT

package ope

import (
	"math/rand/v2"
	"testing"
)

// covers is how often the 95% interval holds the true rate over many logs, and how
// often it has no width at all.
func covers(t *testing.T, logs int, truth float64, opts Options, log func() []CounterfactualSample) (coverage, noWidth float64) {
	t.Helper()
	answered := 0.0
	for range logs {
		est, err := Evaluate(log(), opts)
		if err != nil {
			continue
		}
		answered++
		if est.Lo <= truth && truth <= est.Hi {
			coverage++
		}
		if est.Hi == est.Lo {
			noWidth++
		}
	}
	if answered < 0.9*float64(logs) {
		t.Fatalf("only %.0f of %d logs were answered", answered, logs)
	}
	return coverage / answered, noWidth / answered
}

// 30 rows is the fewest a pass rate is given for (passRateMinRows in cmd/hydra).
func TestEvaluate_PassRateCoverageNearOne(t *testing.T) {
	for _, truth := range []float64{0.90, 0.95, 0.98} {
		rng := rand.New(rand.NewPCG(2368, uint64(truth*100)))
		log := func() []CounterfactualSample {
			out := make([]CounterfactualSample, 30)
			for i := range out {
				out[i] = CounterfactualSample{Value: boolVal(rng.Float64() < truth), LoggedProb: 1, TargetProb: 1}
			}
			return out
		}
		old, oldFlat := covers(t, 600, truth, Options{Bootstrap: 400}, log)
		got, flat := covers(t, 4000, truth, Options{PassRate: true}, log)
		t.Logf("rate %.2f, 30 rows: bootstrap covers %.1f%% (no width %.1f%%), Wilson %.1f%% (no width %.1f%%)",
			truth, old*100, oldFlat*100, got*100, flat*100)
		// Coverage of a rate on 30 rows moves in steps; Wilson's exact value here is
		// 97.4%, 93.9% and 97.8%. Two points under 95% is the floor.
		if got < 0.93 || flat > 0 {
			t.Errorf("rate %.2f: covers %.3f at a stated 0.95, no width in %.3f", truth, got, flat)
		}
	}
}

// Rare rows carry the weight and are the uncertain ones, so Kish's size alone is
// too large: it covers about 87% here.
func TestEvaluate_PassRateCoverageWithUnevenWeights(t *testing.T) {
	for _, eps := range []float64{0.05, 0.3} {
		rng := rand.New(rand.NewPCG(2368, uint64(eps*100)))
		got, _ := covers(t, 1000, alwaysTier5, Options{PassRate: true}, func() []CounterfactualSample {
			return routerSim{eps: eps}.samples(rng, 1000)
		})
		t.Logf("explores %.0f%%: covers %.1f%%", eps*100, got*100)
		if got < 0.93 {
			t.Errorf("explores %.0f%%: covers %.3f at a stated 0.95", eps*100, got)
		}
	}
}
