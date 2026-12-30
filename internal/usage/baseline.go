// SPDX-License-Identifier: MIT

package usage

import "github.com/ankit373/hydra/internal/pricing"

// Price is what a call to model at a routing level costs; pass
// (*pricing.DB).CostForUsage so the baseline is priced like the log.
type Price func(model string, tier int, u pricing.Usage) float64

// Baseline is an estimate of what the request would have cost another way.
// Saved is baseline minus actual and may be negative: splitting can lose.
type Baseline struct {
	In         int     `json:"in"`
	Out        int     `json:"out"`
	USD        float64 `json:"usd"`
	SavedIn    int     `json:"saved_in"`
	SavedUSD   float64 `json:"saved_usd"`
	Estimated  bool    `json:"estimated"`
	Assumption string  `json:"assumption"`
}

// NaiveSplit is every call sent the whole request's input (all parts' input
// summed) plus its own output, on the head that ran it, with no cache hits.
func NaiveSplit(rec Record, price Price) Baseline {
	whole := 0
	for _, p := range rec.Parts {
		whole += p.In
	}
	b := Baseline{Estimated: true, Assumption: "each call sent the whole request's input, no cache hits"}
	for _, p := range rec.Parts {
		if p.AnswerCacheHit {
			continue
		}
		b.In += whole
		b.Out += p.Out
		b.USD += price(p.Model, p.Tier, pricing.Usage{In: whole, Out: p.Out})
	}
	b.SavedIn = b.In - rec.Total.In
	b.SavedUSD = b.USD - rec.Total.USD
	return b
}
