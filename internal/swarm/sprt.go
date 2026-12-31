// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/trust"
)

// SPRTResult wraps a trust.Run outcome with the executions it drove, so callers
// can render both the decision (candidate, confidence, ledger) and the per-head
// attempts.
type SPRTResult struct {
	Trust    *trust.Result
	Attempts []Attempt
	Domain   string
	Prompt   string
	Target   float64 // requested target confidence

	// Enum and Tier are the routing decision this run was made under, carried
	// so a verdict on the answer can be filed against it. routing.yaml is
	// editable, so the map in force when the heads ran is not recoverable later.
	Enum string
	Tier int

	// SpanID is the root span this run was logged under, so a verdict landing
	// on that span can find the evidence ledger that it trains (#1144).
	SpanID string
}

// Sources maps heads to SPRT sources, with the per-call cost estimate that
// orders and budgets them. The bench harness reuses it so it cannot drift.
func (s *Swarm) Sources(prompt string, heads []provider.Head) []trust.Source {
	estIn := len(prompt) / 4
	sources := make([]trust.Source, 0, len(heads))
	for _, h := range heads {
		var cost float64
		if s.pricing != nil {
			cost = s.pricing.EstimateCost(rank.UITier(h), estIn, estIn/2)
		}
		sources = append(sources, trust.Source{ID: h.ID, Family: provider.Family(h), Model: provider.Model(h), EstCostUSD: cost})
	}
	return sources
}

// RunSPRT routes a prompt through the SPRT optimal-stopping ensemble: it samples
// the selected heads adaptively, in most-diagnostic-per-dollar order, stopping as
// soon as the calibrated confidence reaches opts.Confidence. It is the production
// caller of trust.Run, the swarm executor is adapted to trust.Executor here.
func (s *Swarm) RunSPRT(ctx context.Context, prompt string, opts Options) (*SPRTResult, error) {
	if math.IsNaN(opts.Confidence) || opts.Confidence <= 0 || opts.Confidence >= 1 {
		return nil, fmt.Errorf("swarm sprt: confidence must be in (0,1), got %v", opts.Confidence)
	}
	if err := validateSwarmTiers(opts); err != nil {
		return nil, err
	}
	prompt, err := injectHandoff(prompt, opts)
	if err != nil {
		return nil, err
	}

	// Resolved once, here, because ResolveTask mints a fresh id when the caller
	// named none: calling it again below would log the samples under one span
	// and report another, which is the #1144 join broken in a new place.
	opts.TaskID = runid.ResolveTask(opts.TaskID)

	opts.progress = &progressSink{fn: opts.OnProgress}
	selected, err := resolveSelector(opts).Select(s.heads, opts)
	if err != nil {
		return nil, err
	}
	if len(selected) == 0 {
		// Wrapped so a caller can tell "this machine has no head" from a
		// failure about one task: it is the same condition dispatch reports,
		// and it repeats identically for every task (#1152).
		return nil, fmt.Errorf("%w: swarm sprt: no heads available", dispatch.ErrNoHeads)
	}
	opts.progress.emit(Progress{Kind: ProgressSelected, Heads: selected})

	// Classify once, before any head is sampled, every executeHead call the
	// adapter makes below reuses this instead of each re-scanning prompt (#522).
	if opts.Classification == nil {
		c := policy.Classify(prompt)
		opts.Classification = &c
	}

	domain := trust.Domain(opts.Domain)

	cal, err := trust.New(trust.DefaultPath())
	if err != nil {
		return nil, fmt.Errorf("swarm sprt: calibration load: %w", err)
	}

	sources := s.Sources(prompt, selected)
	byID := make(map[string]provider.Head, len(selected))
	for _, h := range selected {
		byID[h.ID] = h
	}

	adapter := &sprtExecutor{swarm: s, prompt: prompt, opts: opts, byID: byID}

	// Behavior-based agreement: two independently-correct answers that differ only
	// in wording must count as agreement, not disagreement, the effect that capped
	// real SPRT confidence at 32.9% (see the findings doc §3). nil when no
	// dispatcher is available, in which case trust.Run keeps its textual default.
	var equiv trust.AnswerEquivalence
	if s.d != nil {
		equiv = s.judgeEquivalence(ctx, prompt, opts)
	}

	// The running Λ and the threshold it is walking toward exist only inside
	// trust.Run: a head finishing is not the same event as its answer being
	// weighed, and only the second says why the ensemble has not stopped.
	observe := func(e trust.Evidence, accept float64) {
		opts.progress.emit(Progress{Kind: ProgressEvidence, Evidence: e, Threshold: accept})
	}

	res, err := trust.Run(ctx, trust.Task{Domain: domain}, sources, adapter, cal, trust.Target{
		Confidence: opts.Confidence,
		MaxCostUSD: opts.MaxEstCostUSD,
	}, trust.WithEquivalence(equiv), trust.WithObserver(observe))
	if err != nil {
		return nil, err
	}

	// Mark the winning attempt (the one whose output became the candidate).
	for i := range adapter.attempts {
		if adapter.attempts[i].Output == res.Candidate {
			adapter.attempts[i].Rank = 1
			break
		}
	}

	// Log the sampled heads to cost.jsonl, exactly as Run does for race/best/all.
	// Without this the ensemble's per-head spend is invisible to `hyctl cost` and
	// `hyctl stats`, only the aggregate trust.jsonl row survives (#175).
	logAttempts(adapter.attempts, ModeSPRT, opts, truncate(prompt, 80))

	// Samples come from the LLR ledger, not from the attempt list: the ledger is
	// what carries the running confidence after each source was weighed, which
	// is the whole reason --confidence exists. Emitting attempts here instead
	// would record that N heads ran but not what their evidence did (#204).
	logSamples(res.Ledger, adapter.attempts, opts)

	// validateSwarmTiers already rejected an unresolvable hint above, so this
	// cannot fail; an empty hint resolves to 0, which is "unrouted", not tier 0.
	tier, _ := dispatch.ResolveTier(opts.tier())
	return &SPRTResult{
		Trust: res, Attempts: adapter.attempts, Domain: domain, Prompt: prompt,
		Target: opts.Confidence, Enum: opts.Enum, Tier: tier,
		SpanID: SPRTSpanID(opts.TaskID),
	}, nil
}

// sprtExecutor adapts the swarm's per-head execution to the trust.Executor
// interface and records every attempt it makes.
type sprtExecutor struct {
	swarm    *Swarm
	prompt   string
	opts     Options
	byID     map[string]provider.Head
	attempts []Attempt
}

func (e *sprtExecutor) Execute(ctx context.Context, src trust.Source, _ trust.Task) (trust.Answer, error) {
	h, ok := e.byID[src.ID]
	if !ok {
		return trust.Answer{}, fmt.Errorf("sprt: unknown source %q", src.ID)
	}
	// executeHead prices the attempt, so cost logging and the budget guard see
	// the same number the panel already showed.
	a := executeHead(ctx, h, e.prompt, e.opts, e.swarm.pricing)
	a.FinishedAt = time.Now()
	e.attempts = append(e.attempts, a)

	if a.Status != StatusOK {
		return trust.Answer{}, fmt.Errorf("sprt: head %s failed: %s", h.ID, a.Status)
	}
	return trust.Answer{Text: a.Output, CostUSD: a.EstCostUSD}, nil
}

// judgeEquivalence returns a behavior-based trust.AnswerEquivalence backed by the
// LLM judge: it asks whether two answers are equivalent solutions to the prompt,
// so two independently-correct answers that differ only in wording count as
// agreement rather than disagreement. Identical text (mod formatting) short-
// circuits without a call; any dispatch/parse failure degrades to the textual
// default, so the ensemble never blocks on the judge. Like the ModeBest judge,
// these calls are ensemble overhead and are not added to the SPRT sample spend.
func (s *Swarm) judgeEquivalence(ctx context.Context, prompt string, opts Options) trust.AnswerEquivalence {
	timeout := opts.JudgeTimeout
	if timeout <= 0 {
		timeout = defaultJudgeTimeout
	}
	return func(candidate, answer string) bool {
		if trust.TextEquivalence(candidate, answer) {
			return true // identical mod formatting, no need to spend a judge call
		}
		jctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		out, err := s.ask()(jctx, buildEquivalencePrompt(prompt, candidate, answer),
			judgeOptions(opts, opts.JudgeTierHint,
				"You compare two answers for equivalence. Reply with exactly one word: YES or NO."))
		if err != nil {
			return trust.TextEquivalence(candidate, answer) // degrade, never block
		}
		return parseYesNo(out.Output)
	}
}

// buildEquivalencePrompt asks whether two answers are equivalent solutions.
func buildEquivalencePrompt(prompt, a, b string) string {
	var sb strings.Builder
	sb.WriteString("Two answers were given to the same task. Decide whether they are EQUIVALENT, ")
	sb.WriteString("both correct/valid solutions that satisfy the task, even if they differ in ")
	sb.WriteString("wording, identifiers, formatting, or style.\n\nTask:\n---\n")
	sb.WriteString(prompt)
	sb.WriteString("\n---\n\nAnswer A:\n---\n")
	sb.WriteString(a)
	sb.WriteString("\n---\n\nAnswer B:\n---\n")
	sb.WriteString(b)
	sb.WriteString("\n---\n\nAre A and B equivalent? Reply with exactly one word: YES or NO.")
	return sb.String()
}

// parseYesNo extracts a yes/no decision from a judge reply. Ambiguous or empty
// replies are treated as NO, the conservative direction for a trust check, so a
// confused judge never inflates agreement.
func parseYesNo(s string) bool {
	for _, f := range strings.Fields(strings.ToLower(s)) {
		switch {
		case strings.HasPrefix(f, "yes"):
			return true
		case strings.HasPrefix(f, "no"):
			return false
		}
	}
	return false
}
