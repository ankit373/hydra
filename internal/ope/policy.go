// SPDX-License-Identifier: MIT

package ope

import (
	"fmt"
	"sort"
	"strings"
)

// A counterfactual policy says what it would have done in a logged context.
//
// It names heads the log can match a row against. A policy defined by a shift from
// what the router would have picked ("one tier cheaper") cannot be scored: no row
// logs that pick, only the one exploration may have replaced it with.

// Decision is the part of a logged dispatch a policy gets to see. Deliberately
// narrow: a policy that could read the outcome would be cheating.
type Decision struct {
	Enum     string
	Tier     int
	Model    string
	Executor string
	Pool     string
	// Head is the action itself, the head that ran, and Domain the calibration
	// domain the router chose it for. A row written before either was logged
	// carries neither, and a policy that needs them abstains rather than
	// guessing what the context was.
	Head   string
	Domain string
}

// Policy scores how likely it is to have taken the logged action in a context.
type Policy interface {
	// Name is what the report calls it.
	Name() string
	// Would says whether the policy picks the logged head in this context. known is
	// false when the row does not carry what the policy decides on.
	Would(d Decision) (picks, known bool)
}

// Score is each decision's π_target(logged action | context), and whether the policy
// can say. A tier, a model or "local" can match several heads, and the policy does
// not name one, so each is taken equally often; heads is how many matched.
func Score(p Policy, ds []Decision) (probs []float64, known []bool, heads int) {
	probs, known = make([]float64, len(ds)), make([]bool, len(ds))
	matched := map[string]bool{}
	for i, d := range ds {
		var picks bool
		if picks, known[i] = p.Would(d); picks {
			probs[i] = 1
			if d.Head != "" { // rows from before heads were logged name none
				matched[d.Head] = true
			}
		}
	}
	heads = max(1, len(matched))
	if _, one := p.(Constraint); one { // one head per domain, however many domains
		return probs, known, 1
	}
	for i := range probs {
		probs[i] /= float64(heads)
	}
	return probs, known, heads
}

// PinnedTier is "always route to tier n".
type PinnedTier struct{ Tier int }

func (p PinnedTier) Name() string { return fmt.Sprintf("always tier %d", p.Tier) }

func (p PinnedTier) Would(d Decision) (picks, known bool) { return d.Tier == p.Tier, true }

// PinnedModel is "always route to this model".
type PinnedModel struct{ Model string }

func (p PinnedModel) Name() string { return "always " + p.Model }

func (p PinnedModel) Would(d Decision) (picks, known bool) {
	return strings.EqualFold(d.Model, p.Model), true
}

// LocalOnly is "never leave the machine". Pool is the discriminator the cost
// log already carries, so this needs no provider lookup at evaluation time.
type LocalOnly struct{}

func (LocalOnly) Name() string { return "local heads only" }

func (LocalOnly) Would(d Decision) (picks, known bool) {
	return strings.EqualFold(d.Executor, "ollama") || strings.EqualFold(d.Pool, "local"), true
}

// Constraint is "route to the cheapest head measured competent at this row's
// domain", the policy internal/dispatch applies when no tier is pinned.
//
// Chosen answers what that head is today, which is the honest limit of this
// estimate and has to be read with it: the constraint's choice moves as
// calibration accumulates, so this asks what the policy *now* would have done
// with the contexts the log recorded, not what it would have done at the time.
// A domain it cannot answer for abstains, which drops the row rather than
// asserting the policy would have routed somewhere else.
type Constraint struct {
	Chosen func(domain string) (headID string, ok bool)
}

func (Constraint) Name() string { return "cheapest head measured competent in-domain" }

func (p Constraint) Would(d Decision) (picks, known bool) {
	if p.Chosen == nil || d.Domain == "" || d.Head == "" {
		return false, false
	}
	id, ok := p.Chosen(d.Domain)
	return ok && strings.EqualFold(id, d.Head), ok
}

// Env is what a policy needs besides the log row: the machine's own routing, for
// the constraint policy.
type Env struct {
	Chosen func(domain string) (headID string, ok bool)
}

// ParsePolicy resolves a policy name from the command line.
func ParsePolicy(spec string, env Env) (Policy, error) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	switch {
	case spec == "constraint":
		if env.Chosen == nil {
			return nil, fmt.Errorf("ope: the constraint policy needs this machine's heads and calibration, which are not available here")
		}
		return Constraint(env), nil
	case spec == "":
		return nil, fmt.Errorf("ope: name a policy: %s", strings.Join(PolicyNames(), ", "))
	case spec == "cheaper" || spec == "cheaper-by-2" || spec == "stronger":
		return nil, fmt.Errorf("ope: %q cannot be answered: no row logs the tier the router would have picked "+
			"without exploring, so a shift from it is unknown. Try %s", spec, strings.Join(PolicyNames(), ", "))
	case spec == "local":
		return LocalOnly{}, nil
	case strings.HasPrefix(spec, "tier:"):
		var n int
		if _, err := fmt.Sscanf(spec, "tier:%d", &n); err != nil {
			return nil, fmt.Errorf("ope: %q is not tier:<n>", spec)
		}
		return PinnedTier{Tier: n}, nil
	case strings.HasPrefix(spec, "model:"):
		name := strings.TrimPrefix(spec, "model:")
		if name == "" {
			return nil, fmt.Errorf("ope: model: needs a model name")
		}
		return PinnedModel{Model: name}, nil
	}
	return nil, fmt.Errorf("ope: unknown policy %q, try %s", spec, strings.Join(PolicyNames(), ", "))
}

// PolicyNames lists what ParsePolicy accepts, for help text and errors.
func PolicyNames() []string {
	return []string{"local", "constraint", "tier:<n>", "model:<name>"}
}

// TiersIn collects the tiers a log actually contains.
func TiersIn(tiers []int) map[int]bool {
	out := map[int]bool{}
	for _, t := range tiers {
		out[t] = true
	}
	return out
}

// SortedTiers is TiersIn's inverse, for display.
func SortedTiers(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Ints(out)
	return out
}
