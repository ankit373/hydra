// SPDX-License-Identifier: MIT

package dispatch

import (
	"fmt"
	"strings"

	"github.com/ankit373/hydra/internal/budget"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/provider"
)

// ErrNoneFit is ErrNoHeads because no head that could be asked can do the job.
var ErrNoneFit = fmt.Errorf("%w: no head can do this job", ErrNoHeads)

// need is what a request asks of any head that runs it.
type need struct {
	tokens int
	tools  bool
	json   bool
}

func needOf(prompt string, opts Options) need {
	return need{
		tokens: executor.EstimateTokens(prompt) + executor.EstimateTokens(opts.System),
		tools:  len(opts.Tools) > 0,
		json:   opts.NeedsJSON,
	}
}

// fit drops heads that cannot do the job before they are ranked, each with a
// gate code. Only a known flag drops one: unknown is never a reason.
func (d *Dispatcher) fit(heads []provider.Head, gates []Gate, n need) ([]provider.Head, []Gate) {
	kept := make([]provider.Head, 0, len(heads))
	for _, h := range heads {
		if code, why := d.unfit(h, n); code != "" {
			gates = append(gates, Gate{Head: h.ID, Code: code, Detail: why})
			continue
		}
		kept = append(kept, h)
	}
	return kept, gates
}

func (d *Dispatcher) unfit(h provider.Head, n need) (GateCode, string) {
	var flags struct {
		ctx         int
		json, tools *bool
	}
	if d.caps != nil {
		if e, ok := d.caps.Entry(h.ID); ok {
			flags.ctx, flags.json, flags.tools = e.EffectiveContext, e.StrictJSON, e.Tools
		}
	}
	// Only a window the server reported, never budget's fallback guesses.
	if flags.ctx == 0 {
		flags.ctx, _ = budget.EffectiveContext(h)
	}
	if flags.ctx == 0 {
		flags.ctx, _ = budget.ContextCeiling(h)
	}
	if flags.ctx > 0 && n.tokens > flags.ctx {
		return GateContext, fmt.Sprintf("the prompt is about %d tokens and it reliably uses %d", n.tokens, flags.ctx)
	}
	if n.json && flags.json != nil && !*flags.json {
		return GateJSON, "cannot promise strict JSON output"
	}
	// A known yes cannot make an executor send tools, so both must allow it.
	if n.tools && ((flags.tools != nil && !*flags.tools) || !executor.CanUseTools(h)) {
		return GateTools, "cannot carry tool definitions"
	}
	return "", ""
}

// unfitHeads names each head fit dropped and why, one per line, so a request
// no head can do says what it asked for rather than pointing at probe.
func unfitHeads(gates []Gate) string {
	var b strings.Builder
	for _, g := range gates {
		switch g.Code {
		case GateContext, GateJSON, GateTools:
			fmt.Fprintf(&b, "  %s: %s\n", g.Head, g.Detail)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}
