// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"

	"github.com/ankit373/hydra/internal/budget"
	"github.com/ankit373/hydra/internal/cache"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/handoff"
	"github.com/ankit373/hydra/internal/pending"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/rank"
)

// plan is everything Dispatch decides before it asks a model.
type plan struct {
	opts    Options // as the rules, the quota governor and the objective left them
	prompt  string  // with the handoff in front
	handoff string  // what --handoff put there, "" without one
	tier    string
	domain  string
	guard   *Guard
	cached  cache.Outcome // when found, nothing below is decided except for a dry run

	candidates []provider.Head
	// climb is every routable head outside a pinned tier, which only an
	// escalation past a rejected answer may ask (#1836).
	climb       []provider.Head
	gates       []Gate
	scores      map[string]rank.Score
	requirement float64
	actProb     float64 // the probability candidates[0] was picked
}

func (d *Dispatcher) plan(ctx context.Context, prompt string, opts Options) (*plan, error) {
	// Rules first: a block refuses before anything is validated, probed or
	// spent, and a route has to land before the tier hint is resolved below.
	// Evaluated once, here or by the caller, never per fallback candidate.
	dec := opts.Decision
	if dec == nil {
		computed := d.Decide(ctx, prompt, opts.Domain, nil, opts.Messages, opts.Head)
		dec = &computed
	}
	if err := applyDecision(*dec, &opts); err != nil {
		return nil, err
	}

	if err := ValidateTierHint(opts.TierHint); err != nil {
		return nil, err
	}
	if opts.Recipe != nil {
		if err := opts.Recipe.Validate(); err != nil {
			return nil, err
		}
	}
	tier, err := d.governTier(&opts)
	if err != nil {
		return nil, err
	}
	p := &plan{prompt: prompt, tier: tier, domain: routingDomain(opts)}

	// The user named this file, so one that cannot be read fails the dispatch
	// (#450). What it added is kept for recordContextEcho, which tells whether a
	// head repeated it back (#872).
	if opts.HandoffFile != "" {
		injected, err := handoff.Inject(opts.HandoffFile, prompt)
		if err != nil {
			return nil, fmt.Errorf("--handoff %s: %w", opts.HandoffFile, err)
		}
		p.handoff, p.prompt = strings.TrimSuffix(injected, prompt), injected
	}
	p.opts = opts

	// Before selection, the cache and any spend: a conversation no head can be
	// asked is the caller's own payload, and walking the chain only pays every
	// head to say the same thing while the breaker parks healthy ones.
	if err := executor.CheckAskable(opts.Messages); err != nil {
		return nil, err
	}
	if p.guard, err = d.newGuard(ctx, "hydra-dispatch", p.prompt, opts, tier); err != nil {
		return nil, err
	}

	// After the policy, so a denied prompt stays denied. A dry run carries the
	// outcome too, so it can say the cache would answer (#167). No tier reads as
	// 0, which holds a stored answer to no bar.
	wantTier, _ := strconv.Atoi(tier)
	cached, consulted := d.fromCache(ctx, p.prompt, opts, p.guard.full.class, wantTier)
	p.cached = cached
	if consulted && !opts.DryRun {
		d.recordLookup(cached)
	}
	if cached.Found && !opts.DryRun {
		return p, nil
	}

	if err := d.shortlist(p); err != nil {
		return nil, err
	}
	d.order(p)
	return p, nil
}

// governTier turns the tier hint into the tier this run routes on, which quota
// pressure may lower. It leaves in opts.Objective the one that orders the
// candidates, or none.
func (d *Dispatcher) governTier(opts *Options) (string, error) {
	// Before the governor, which reads only numbers: a named tier left the whole
	// token-preservation table inert (#165). A bad hint is rejected here, so the
	// error blames the hint and not the heads (#451, #454).
	hint, err := resolveTierHint(opts.TierHint)
	if err != nil {
		return "", err
	}

	// Apply quota preservation, may downgrade tier or abort.
	tier, q, mode := d.quotaMode(hint)
	// Under quota pressure an objective route goes back to the pinned default it
	// replaced, so the governor downgrades it exactly as it did before E1.
	if hint == "" && opts.Head == "" && opts.Objective != "" && mode >= budget.ModeWarning {
		opts.Enum, hint = ServedDefaultEnum, EnumToTier(ServedDefaultEnum)
		tier, q, mode = d.quotaMode(hint)
	}
	if tier != "" || opts.Head != "" {
		opts.Objective = ""
	}
	if mode == budget.ModeEmergency {
		tier = "10"
		opts.LocalOnly = true
	}
	if line := governorLog(q, mode, hint, tier); line != "" {
		log.Print(line)
	}
	return tier, nil
}

// shortlist fills p.candidates with the heads that may have this request and can
// do it, and p.gates with the rest. An error means there is none.
func (d *Dispatcher) shortlist(p *plan) error {
	g, opts := p.guard, p.opts
	// Classify where every span of the outgoing payload came from, before head
	// selection, so a secret payload prefers a local head rather than being
	// refused at the gate further down.
	if err := g.classifyParts(p.prompt, opts); err != nil {
		return err
	}
	// With redaction on, what counts is what a hosted head would be sent.
	leaving := g.full.parts
	if g.vault != nil {
		leaving = redactParts(leaving, g.vault, g.rules)
	}
	g.keepSecretsLocal(leaving)

	fitting := func() ([]provider.Head, []Gate) {
		heads, gates := d.gateHeads(p.tier, g.LocalOnly, p.domain)
		return d.fit(heads, gates, g.job)
	}
	p.candidates, p.gates = fitting()
	// The reroute failed: the content is secret and nothing local can run it.
	if len(p.candidates) == 0 && g.forced {
		if err := g.NoLocalHead(); err != nil {
			return err
		}
		p.candidates, p.gates = fitting()
	}
	if g.forced && len(p.candidates) > 0 {
		log.Printf("secret content (%s), routing to a local head only",
			strings.Join(g.secret, ", "))
	}

	if opts.Head != "" {
		// A pinned head is the whole list, so no other model can answer instead.
		// Pinned but unroutable is an error with a reason, not a substitution.
		pinned, err := d.pinHead(opts.Head, g.LocalOnly)
		if err != nil {
			return err
		}
		p.candidates, p.gates = []provider.Head{pinned}, nil
	}
	if len(p.candidates) == 0 {
		return d.noCandidates(p)
	}
	return nil
}

// noCandidates says why no head was left to ask. It reports the LocalOnly the
// policy may have forced, not just the caller's flag, and names the blocked heads:
// `hyctl probe` lists a head no executor can drive and does not say so (#248).
func (d *Dispatcher) noCandidates(p *plan) error {
	localOnly := p.guard.LocalOnly
	if unfit := unfitHeads(p.gates); unfit != "" {
		return fmt.Errorf("%w (localOnly=%v).\n%s", ErrNoneFit, localOnly, unfit)
	}
	if blocked := d.blockedHeads(localOnly); blocked != "" {
		return fmt.Errorf("%w: no routable heads for %s (localOnly=%v).\n%s",
			ErrNoHeads, tierClause(p.tier), localOnly, blocked)
	}
	return fmt.Errorf("%w: no available heads for %s (localOnly=%v); "+
		"check `hyctl probe` and the tier names in your config",
		ErrNoHeads, tierClause(p.tier), localOnly)
}

// order puts the head to try first at index 0. With no tier pinned that is the
// strongest measured head for quality, else the cheapest measured competent one.
// A pinned tier is an instruction and is left as resolved (#782).
func (d *Dispatcher) order(p *plan) {
	switch opts := p.opts; {
	case opts.Head != "":
		if opts.DryRun {
			p.scores = d.explain(p.candidates, p.domain)
		}
	case p.tier != "":
		climbing, _ := d.fit(d.selectHeads("", p.guard.LocalOnly, p.domain), nil, p.guard.job)
		p.climb = outside(climbing, p.candidates)
		p.scores = d.explain(slices.Concat(p.candidates, p.climb), p.domain)
	case opts.Objective == rank.Quality:
		p.candidates, p.scores = rank.Strongest(p.candidates, d.explain(p.candidates, p.domain), d.price)
	default:
		p.candidates, p.scores, p.requirement = d.constrain(p.candidates, p.domain, requirementFor(p.guard.full.class))
	}

	// At the default ExploreRate of 0 this is the identity and actProb is 1.
	p.candidates, p.actProb = d.pick(p.candidates, p.opts)
}

// outside is every head in all that is not in in, in all's order.
func outside(all, in []provider.Head) []provider.Head {
	seen := make(map[string]bool, len(in))
	for _, h := range in {
		seen[h.ID] = true
	}
	return slices.DeleteFunc(all, func(h provider.Head) bool { return seen[h.ID] })
}

// preview is the answer to a dry run: what would be asked, and why in this
// order. A reordering the user cannot see the evidence for is
// indistinguishable from an arbitrary one.
func (p *plan) preview() *Result {
	r := &Result{
		Head: p.candidates[0], Fallbacks: p.candidates[1:],
		Domain: p.domain, Scores: p.scores, Requirement: p.requirement, Objective: p.opts.Objective,
		Gates: p.gates,
	}
	if p.cached.Found {
		// Named, not served: a dry run runs nothing, including the cache,
		// so nothing is counted and no answer is handed back.
		r.Cache = &p.cached.Hit
	}
	return r
}

// question is what a person is asked when the ledger wants h approved, with what
// Resume needs to run the task again.
func (p *plan) question(h provider.Head) pending.Question {
	g, opts := p.guard, p.opts
	return pending.Question{
		TaskID: opts.TaskID, RunID: opts.RunID,
		Question: askText(h, opts.Resource, g.full.class),
		Prompt:   p.prompt, Head: h.ID, Resource: opts.Resource,
		Enum: opts.Enum, TierHint: opts.TierHint, System: opts.System,
		LocalOnly: g.LocalOnly, MaxTokens: opts.MaxTokens, MaxCompletion: opts.MaxCompletion,
		Domain: opts.Domain, Temperature: opts.Temperature,
		MaxCostUSD: opts.MaxCostUSD, MaxCostSource: opts.MaxCostSource,
		NoCache: opts.NoCache, Objective: string(opts.Objective),
		Redact: g.vault != nil, RedactNames: g.namePass != "",
	}
}
