// SPDX-License-Identifier: MIT

package dispatch

import (
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/signals"
)

func TestEnsembleTarget(t *testing.T) {
	plain := &Dispatcher{cfg: &config.Config{}}
	local := &Dispatcher{cfg: &config.Config{Policies: map[string]config.Policy{"pii": {Action: "local-only"}}}}
	need := func(v float64) signals.Decision {
		return signals.Decision{Action: signals.Action{Type: signals.ActionRequireConfidence, Value: v}}
	}
	route := signals.Decision{Action: signals.Action{Type: signals.ActionRoute, LocalOnly: true}}
	pii := policy.Classification{PII: true}
	for _, c := range []struct {
		name      string
		d         *Dispatcher
		dec       signals.Decision
		explicit  float64
		bar       float64
		class     policy.Classification
		target    float64
		wantLocal bool
	}{
		{"nothing asked", plain, signals.Decision{}, 0, 0, policy.Classification{}, 0, false},
		{"explicit stands", plain, need(0.8), 0.9, 0, policy.Classification{}, 0.9, false},
		{"rule raises", plain, need(0.95), 0.9, 0, policy.Classification{}, 0.95, false},
		{"defect bar raises", plain, need(0.8), 0, 0.97, policy.Classification{}, 0.97, false},
		{"route rule keeps it local", plain, route, 0, 0, policy.Classification{}, 0, true},
		{"pii under a local-only policy", local, signals.Decision{}, 0, 0, pii, 0, true},
		{"pii with no such policy", plain, signals.Decision{}, 0, 0, pii, 0, false},
	} {
		target, localOnly := c.d.EnsembleTarget(c.dec, c.explicit, c.bar, c.class)
		if target != c.target || localOnly != c.wantLocal {
			t.Errorf("%s: got %v, %v; want %v, %v", c.name, target, localOnly, c.target, c.wantLocal)
		}
	}
}
