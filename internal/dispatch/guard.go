// SPDX-License-Identifier: MIT

package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/health"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/runid"
)

// Guard is what Dispatch decides before it sends one request anywhere, for a
// caller that runs the heads itself: the policy, redaction, the ledger, the
// egress gate, the breaker and what each head can do, through the same functions
// Dispatch calls.
type Guard struct {
	// LocalOnly is what the caller asked for, or the policy or a secret forced.
	LocalOnly bool

	d        *Dispatcher
	agent    string
	runID    string
	resource string
	full     outgoing
	hosted   outgoing // what a remote head is sent; full unless redaction is on
	vault    *policy.Vault
	namePass string
	rules    *egress.Rules
	secret   []string // origins only a local head may see
	forced   bool     // LocalOnly is the secret's doing alone
	job      need
}

// Guard decides once for the request. A nil Dispatcher has no policy, config or
// breaker of its own, and still runs the ledger and a strict egress gate.
func (d *Dispatcher) Guard(ctx context.Context, agent, prompt string, opts Options) (*Guard, error) {
	if d == nil {
		d = &Dispatcher{policy: policy.New(nil)}
	}
	g, err := d.newGuard(ctx, agent, prompt, opts, opts.TierHint)
	if err != nil {
		return nil, err
	}
	if err := g.classifyParts(prompt, opts); err != nil {
		return nil, err
	}
	g.hosted = g.full
	if g.vault != nil {
		g.hosted = redactOutgoing(g.full, g.vault, g.rules)
	}
	g.keepSecretsLocal(g.hosted.parts)
	return g, nil
}

// newGuard applies the policy, which comes before anything else is worked out: a
// denied request goes no further. tier is what the policy's rules are matched on.
func (d *Dispatcher) newGuard(ctx context.Context, agent, prompt string, opts Options, tier string) (*Guard, error) {
	// Classified once and reused for the policy and for every head's ledger
	// entry: DetectPII and InjectionMarker are pure functions of prompt (#522).
	class := opts.Classification
	if class == nil {
		c := policy.Classify(prompt)
		class = &c
	}
	action, vault, namePass, err := d.applyPolicy(ctx, prompt, opts, class, tier)
	if err != nil {
		return nil, err
	}
	return &Guard{
		LocalOnly: action.LocalOnly || opts.LocalOnly,
		d:         d, agent: agent, runID: runid.ResolveRun(opts.RunID), resource: opts.Resource,
		full:  outgoing{prompt: prompt, system: opts.System, msgs: opts.Messages, class: class},
		vault: vault, namePass: namePass, job: needOf(prompt, opts),
	}, nil
}

// classifyParts records where each part of the request came from. An unavailable
// gate is not a reason to send the request anyway, so an error stops it.
func (g *Guard) classifyParts(prompt string, opts Options) error {
	parts, rules, err := g.d.provenance(prompt, opts)
	if err != nil {
		return fmt.Errorf("egress classification unavailable, refusing to route: %w", err)
	}
	g.full.parts, g.rules = parts, rules
	return nil
}

// keepSecretsLocal limits the request to local heads when leaving, what a hosted
// head would be sent, still holds a secret.
func (g *Guard) keepSecretsLocal(leaving []egress.Part) {
	if g.secret = egress.Origins(leaving); len(g.secret) > 0 && !g.LocalOnly {
		g.LocalOnly, g.forced = true, true
	}
}

// NoLocalHead is called when nothing local can run a request a secret keeps on
// this machine. It refuses under strict egress, else lifts the limit and says so.
func (g *Guard) NoLocalHead() error {
	if !g.forced {
		return nil
	}
	if err := secretNeedsLocal(g.secret, g.d.cfg.StrictEgress()); err != nil {
		return err
	}
	g.LocalOnly, g.forced = false, false
	return nil
}

// Parked is why the breaker is holding h back, "" when it is not.
func (g *Guard) Parked(h provider.Head) string {
	why, _ := g.d.health.Blocked(h.ID, time.Now())
	return why
}

// Fit keeps the heads that can do the job. When that is none of them, the error is
// ErrNoneFit and names each with the reason. A nil Guard drops none; Clear refuses them.
func (g *Guard) Fit(heads []provider.Head) ([]provider.Head, error) {
	if g == nil {
		return heads, nil
	}
	kept, gates := g.d.fit(heads, nil, g.job)
	if len(kept) == 0 && len(gates) > 0 {
		return nil, fmt.Errorf("%w (localOnly=%v).\n%s", ErrNoneFit, g.LocalOnly, unfitHeads(gates))
	}
	return kept, nil
}

// Sent is what one head was cleared to receive.
type Sent struct {
	Prompt, System string
	redacted       bool
}

// Clear asks the ledger and the egress gate whether h may have the request, and
// returns the form it may have. A nil Guard clears nothing.
func (g *Guard) Clear(h provider.Head) (Sent, error) {
	if g == nil {
		return Sent{}, fmt.Errorf("no policy decision was made for this request: head %s", h.ID)
	}
	out := g.full
	if !h.LocalOnly {
		out = g.hosted
	}
	why := egressRefusal(out, h, g.d.cfg.StrictEgress())
	decision, refused, err := checkLedger(g.agent, g.resource, g.runID, out, h, g.vault, g.namePass, why)
	switch {
	case refused:
		return Sent{}, fmt.Errorf("egress denied: %s: head %s", why, h.ID)
	case err != nil:
		return Sent{}, fmt.Errorf("ledger policy check failed: %w: head %s", err, h.ID)
	case decision == ledger.Ask:
		// Not a denial: nobody can be asked while several heads run at once.
		return Sent{}, fmt.Errorf("waiting on a human decision, so skipped in fan-out: head %s", h.ID)
	case decision != ledger.Allow:
		return Sent{}, fmt.Errorf("denied by ledger policy: head %s", h.ID)
	}
	return Sent{Prompt: out.prompt, System: out.system, redacted: out.redacted}, nil
}

// Answered closes h's breaker and puts redacted values back into its answer.
func (g *Guard) Answered(h provider.Head, sent Sent, resp *executor.Response) {
	g.d.health.Pass(h.ID)
	if sent.redacted {
		before := g.vault.Restored()
		restoreResponse(resp, g.vault)
		recordRestored(h, g.runID, g.vault.Restored()-before)
	}
	recordOutputFinding(g.rules.ClassifyPart(egress.Part{
		Content: resp.Output, Source: egress.SourceHead, Origin: h.ID,
	}), h)
}

// Failed counts a failure towards h's breaker. ctx is the caller's own, so a head
// stopped because another one won the race is not blamed for it.
func (g *Guard) Failed(ctx context.Context, h provider.Head, err error) {
	if ctx.Err() == nil && !errors.Is(err, executor.ErrUnaskable) {
		g.d.recordFailure(h, err)
	}
}

// Close writes the breaker's state, once per request.
func (g *Guard) Close() { _ = g.d.health.Flush() }

// applyPolicy evaluates the policy rules, and fills a vault when they or the
// caller ask for redaction. One vault serves the request, so every head that
// answers it sees the same placeholders.
func (d *Dispatcher) applyPolicy(ctx context.Context, prompt string, opts Options, class *policy.Classification, tier string) (policy.Action, *policy.Vault, string, error) {
	action := d.policy.Evaluate(policy.Request{Prompt: prompt, TierHint: tier, PII: &class.PII})
	if action.Deny {
		return action, nil, "", fmt.Errorf("dispatch denied by policy: %s", action.Reason)
	}
	if !opts.Redact && !action.Redact {
		return action, nil, "", nil
	}
	vault := cmp.Or(opts.Vault, policy.NewVault())
	if opts.DryRun || (!opts.RedactNames && !action.Names) {
		return action, vault, "", nil
	}
	texts := []string{prompt, opts.System}
	for _, m := range opts.Messages {
		texts = append(texts, m.Content)
		for _, c := range m.ToolCalls {
			texts = append(texts, c.Function.Arguments)
		}
	}
	namePass, err := d.namePass(ctx, texts, vault)
	return action, vault, namePass, err
}

// secretNeedsLocal refuses a secret no local head can take, or, with
// egress.strict off, warns that it is about to leave this machine.
func secretNeedsLocal(origins []string, strict bool) error {
	names := strings.Join(origins, ", ")
	if strict {
		return fmt.Errorf(
			"%w: content classified secret (%s) and no local head is routable. "+
				"Start one (`ollama serve`), or set egress.strict = false in config.toml to allow it out",
			ErrNoHeads, names)
	}
	log.Printf("warning: egress.strict is off: secret content (%s) is going to a head that leaves this machine", names)
	return nil
}

// checkLedger asks the ledger policy whether h may have out, and records one entry.
// refusal is the caller's own reason it will not be sent. Unless the policy denies
// it anyway, that is what the entry says, and refused is true.
func checkLedger(agent, resource, runID string, out outgoing, h provider.Head, v *policy.Vault, namePass, refusal string) (d ledger.Decision, refused bool, err error) {
	prov := provenanceRecord(out, h, runID, v, namePass)
	if refusal != "" {
		class := ""
		if out.class.PII {
			class = "pii"
		}
		pol, err := ledger.LoadPolicy(ledger.DefaultPolicyPath())
		if err != nil {
			return "", false, err
		}
		if d, _ := pol.Decide(agent, h.ID, resource, ledger.Exec, class); d != ledger.Deny {
			// Held back whether or not this can be written, so an error changes nothing.
			_ = ledger.Record(ledger.DefaultPath(), ledger.Event{
				Agent: agent, Tool: h.ID, Resource: resource, Action: ledger.Exec,
				Decision: ledger.Deny, Reason: refusal,
				Classification: class, PIITypes: out.class.PIITypes,
				Flagged: out.class.FlagReason != "", FlagReason: out.class.FlagReason, Provenance: prov,
			})
			return ledger.Deny, true, nil
		}
	}
	d, err = ledger.CheckAndRecordDispatch(ledger.Dispatch{
		Agent: agent, HeadID: h.ID, Resource: resource,
		Content: out.prompt, Class: out.class, Provenance: prov,
	})
	return d, false, err
}

// egressRefusal is the last gate before h is handed out: why it may not have it, or
// "". Independent of the ledger, which answers who may act, not where content may
// go. The local reroute should make a refusal here unreachable.
func egressRefusal(out outgoing, h provider.Head, strict bool) string {
	sink := egress.Sink{Kind: egress.SinkRemote, Head: h.ID}
	if h.LocalOnly {
		sink.Kind = egress.SinkLocal
	}
	if v := egress.Guard(out.parts, sink, strict); v.Decision != egress.Allow {
		return v.Reason
	}
	return ""
}

// recordFailure parks a head so the rest of this run, and the next one, skip it.
// A missing binary or an unknown model opens the breaker at once; anything that
// might not recur gets a second chance; a rate limit waits as long as it said.
func (d *Dispatcher) recordFailure(h provider.Head, err error) {
	stated, _ := health.StatedWait(err)
	d.health.FailFor(h.ID, truncate(err.Error(), 120), health.Classify(err), time.Now(), stated)
}
