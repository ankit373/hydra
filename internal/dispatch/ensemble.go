// SPDX-License-Identifier: MIT

package dispatch

import (
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/signals"
)

// EnsembleTarget is the confidence an ensemble must reach (the caller's, a
// require_confidence rule's or bar, the defect model's) and whether it stays local.
// One copy for hyctl dispatch and the routing bench; the ensembles skip Dispatch (#500).
func (d *Dispatcher) EnsembleTarget(dec signals.Decision, explicit, bar float64, class policy.Classification) (target float64, localOnly bool) {
	target = max(explicit, bar)
	if dec.Action.Type == signals.ActionRequireConfidence {
		target = max(target, dec.Action.Value)
	}
	localOnly = dec.Action.Type == signals.ActionRoute && dec.Action.LocalOnly
	localOnly = localOnly || (class.PII && d.PIILocalOnly())
	return target, localOnly
}
