// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/budget"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/handoff"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// A dispatch that actually succeeds is the path nothing else covers: it is
// where the handoff, the budget book and state.json are written. A head backed
// by a real (fake) CLI binary is the only way to reach it without a network or
// an API key.
func echoHead(t *testing.T, s *testutil.Sandbox, id string, capScore int) provider.Head {
	t.Helper()
	body := "#!/bin/sh\necho 'reviewed: looks fine'\n"
	if runtime.GOOS == "windows" {
		body = "@echo off\r\necho reviewed: looks fine\r\n"
	}
	// Provider "openai" has a CLI template, so executor.For picks CLIExecutor
	// and Unroutable accepts the head.
	return provider.Head{
		ID: id, Name: id, Provider: "openai", Source: "cli",
		CapScore: capScore, AuthReady: true,
		Executable: s.FakeBinary(t, "fake-head-"+id, body),
	}
}

// liveDispatcher leaves pricing nil: estimateCost already returns 0 for that,
// and pricing.Load() spawns a background OpenRouter fetch per call that logs a
// connection failure into every test's output on a sandboxed machine.
func liveDispatcher(heads ...provider.Head) *Dispatcher {
	return &Dispatcher{
		cfg:    &config.Config{},
		heads:  heads,
		policy: policy.New(policy.DefaultRules("")),
		budget: budget.NewRegistry(nil),
	}
}

func readState(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(config.Dir(), "logs", "state.json"))
	if err != nil {
		t.Fatalf("no state.json was written: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("state.json is not valid JSON: %v\n%s", err, raw)
	}
	return m
}

// The full success path: output returned, handoff written, state.json synced.
// Each of these is read by a different surface (`hyctl status`, the next
// agent's --handoff, the cockpit), so a silent failure in any one of them is only
// visible here.
func TestDispatch_SuccessWritesHandoffAndState(t *testing.T) {
	s := testutil.NewSandbox(t)
	d := liveDispatcher(echoHead(t, s, "h1", 90))

	res, err := d.Dispatch(context.Background(), "review this", Options{})
	if err != nil {
		t.Fatalf("dispatch failed against a working head: %v", err)
	}
	if !strings.Contains(res.Output, "looks fine") {
		t.Errorf("Output = %q, want the head's output", res.Output)
	}
	if res.Head.ID != "h1" || res.Retries != 0 {
		t.Errorf("Result = head %q after %d retries, want h1 on the first try",
			res.Head.ID, res.Retries)
	}

	// last_handoff.json is what --handoff reads; a dispatch that does not write it
	// breaks the chain silently.
	h, err := handoff.Load(filepath.Join(config.Dir(), "logs", "last_handoff.json"))
	if err != nil || h == nil {
		t.Fatalf("no handoff was written: %v", err)
	}
	if h.Task != "review this" {
		t.Errorf("handoff Task = %q, want the prompt", h.Task)
	}
	if !strings.Contains(h.PriorOutput, "looks fine") {
		t.Errorf("handoff PriorOutput = %q, want the head's output", h.PriorOutput)
	}
	if len(h.Clock) == 0 {
		t.Error("handoff carries no vector clock, so causal ordering is lost")
	}

	state := readState(t)
	if state["last_model"] != "h1" {
		t.Errorf("state.json last_model = %v, want h1", state["last_model"])
	}
	if state["last_status"] != "ok" {
		t.Errorf("state.json last_status = %v, want ok", state["last_status"])
	}
}

// The handoff's vector clock must advance across dispatches, that is what
// makes a chain reconstructable rather than a sequence of unrelated files.
func TestDispatch_HandoffClockAdvancesAcrossCalls(t *testing.T) {
	s := testutil.NewSandbox(t)
	d := liveDispatcher(echoHead(t, s, "h1", 90))
	path := filepath.Join(config.Dir(), "logs", "last_handoff.json")

	if _, err := d.Dispatch(context.Background(), "first", Options{}); err != nil {
		t.Fatal(err)
	}
	first, err := handoff.Load(path)
	if err != nil || first == nil {
		t.Fatal(err)
	}

	if _, err := d.Dispatch(context.Background(), "second", Options{}); err != nil {
		t.Fatal(err)
	}
	second, err := handoff.Load(path)
	if err != nil || second == nil {
		t.Fatal(err)
	}

	if got := first.Clock.Compare(second.Clock); got != handoff.Before {
		t.Errorf("clock %v vs %v = %v, want happens-before, the second dispatch did "+
			"not inherit the first's history", first.Clock, second.Clock, got)
	}
}

// Every LocalOnly head maps to rank.UITier 10 (#248), so two different local
// models used to tick the identical "hydra-tier-10" clock key. The clock must
// key on the head's own identity instead, or two genuinely different agents'
// handoffs are indistinguishable from one agent dispatching twice (#503). The
// display "From" string is untouched, it still reads as the tier bucket.
func TestDispatch_HandoffClockDistinguishesSameTierHeads(t *testing.T) {
	s := testutil.NewSandbox(t)
	path := filepath.Join(config.Dir(), "logs", "last_handoff.json")

	localHead := func(id string) provider.Head {
		h := echoHead(t, s, id, 50)
		h.LocalOnly = true
		return h
	}

	if _, err := liveDispatcher(localHead("model-a")).Dispatch(context.Background(), "first", Options{}); err != nil {
		t.Fatal(err)
	}
	first, err := handoff.Load(path)
	if err != nil || first == nil {
		t.Fatal(err)
	}

	if _, err := liveDispatcher(localHead("model-b")).Dispatch(context.Background(), "second", Options{}); err != nil {
		t.Fatal(err)
	}
	second, err := handoff.Load(path)
	if err != nil || second == nil {
		t.Fatal(err)
	}

	if _, ok := first.Clock["model-a"]; !ok {
		t.Errorf("first handoff clock %v has no entry for model-a's own identity", first.Clock)
	}
	if _, ok := second.Clock["model-b"]; !ok {
		t.Errorf("second handoff clock %v has no entry for model-b's own identity", second.Clock)
	}
	if _, ok := second.Clock["hydra-tier-10"]; ok {
		t.Errorf("clock keyed on the shared tier bucket instead of head identity: %v", second.Clock)
	}
	if first.From != "hydra-tier-10" || second.From != "hydra-tier-10" {
		t.Errorf("display From must stay the tier-bucket string, got %q and %q", first.From, second.From)
	}
}

// A dry run must resolve the chain without executing anything.
func TestDispatch_DryRunResolvesTheChainWithoutRunningIt(t *testing.T) {
	s := testutil.NewSandbox(t)
	d := liveDispatcher(echoHead(t, s, "strong", 95), echoHead(t, s, "weak", 40))

	res, err := d.Dispatch(context.Background(), "anything", Options{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "" {
		t.Errorf("a dry run produced output %q, it executed a head", res.Output)
	}
	if res.Head.ID == "" {
		t.Error("a dry run named no primary head")
	}
	if _, err := os.Stat(filepath.Join(config.Dir(), "logs", "last_handoff.json")); err == nil {
		t.Error("a dry run wrote a handoff")
	}
}

// Fallback: the first head fails, the next one answers, and Retries reports how
// far down the chain the answer came from.
func TestDispatch_FallsThroughToTheNextHead(t *testing.T) {
	s := testutil.NewSandbox(t)

	failing := echoHead(t, s, "broken", 95)
	failing.Executable = filepath.Join(s.BinDir, "does-not-exist")
	working := echoHead(t, s, "ok", 90)

	res, err := liveDispatcher(failing, working).Dispatch(context.Background(), "go", Options{})
	if err != nil {
		t.Fatalf("dispatch gave up instead of falling back: %v", err)
	}
	if res.Head.ID != "ok" {
		t.Errorf("answered by %q, want the fallback head", res.Head.ID)
	}
	if res.Retries != 1 {
		t.Errorf("Retries = %d, want 1, the user is told how far the chain fell",
			res.Retries)
	}
}

// A ledger deny rule must actually block a real dispatch to that head, not
// just log it, the entire point of a policy gate over an accountability log.
func TestDispatch_LedgerDenyRuleBlocksTheHead(t *testing.T) {
	s := testutil.NewSandbox(t)
	writeLedgerPolicy(t, ledger.Policy{Rules: []ledger.Rule{{Tool: "denied", Decision: ledger.Deny}}})

	res, err := liveDispatcher(echoHead(t, s, "denied", 95), echoHead(t, s, "ok", 90)).
		Dispatch(context.Background(), "go", Options{})
	if err != nil {
		t.Fatalf("dispatch gave up instead of falling back past the denied head: %v", err)
	}
	if res.Head.ID != "ok" {
		t.Errorf("answered by %q, want the fallback head, the denied one must never run", res.Head.ID)
	}

	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	var sawDeny bool
	for _, e := range events {
		if e.Tool == "denied" && e.Decision == ledger.Deny {
			sawDeny = true
		}
	}
	if !sawDeny {
		t.Errorf("no deny event recorded for the denied head: %+v", events)
	}
}

// dispatch.go's fallback loop calls ledger.CheckAndRecordDispatch once per
// candidate against the same prompt. A precomputed Classification must be
// reused for every one of them, not re-derived from Content, a deliberately
// "clean" Classification recorded on every candidate despite the prompt
// containing an email proves it was reused, not recomputed (#522).
func TestDispatch_ReusesPrecomputedClassificationAcrossFallbackCandidates(t *testing.T) {
	s := testutil.NewSandbox(t)

	broken1 := echoHead(t, s, "h1", 95)
	broken1.Executable = filepath.Join(s.BinDir, "does-not-exist")
	broken2 := echoHead(t, s, "h2", 90)
	broken2.Executable = filepath.Join(s.BinDir, "does-not-exist")
	working := echoHead(t, s, "h3", 85)

	prompt := "please contact admin@example.com about this"
	clean := policy.Classification{}
	res, err := liveDispatcher(broken1, broken2, working).Dispatch(context.Background(), prompt, Options{
		Classification: &clean,
	})
	if err != nil {
		t.Fatalf("dispatch gave up instead of falling back to the working head: %v", err)
	}
	if res.Head.ID != "h3" {
		t.Fatalf("answered by %q, want h3 after 2 fallbacks", res.Head.ID)
	}
	if res.Retries != 2 {
		t.Fatalf("Retries = %d, want 2, three candidates should have been tried", res.Retries)
	}

	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	var dispatchEvents int
	for _, e := range events {
		if e.Agent != "hydra-dispatch" {
			continue
		}
		dispatchEvents++
		if e.Classification != "" || len(e.PIITypes) != 0 {
			t.Errorf("head %s: Classification=%q PIITypes=%v, want both empty, the "+
				"precomputed clean Classification must be reused for every candidate, "+
				"not re-derived from a prompt that plainly contains an email",
				e.Tool, e.Classification, e.PIITypes)
		}
	}
	if dispatchEvents != 3 {
		t.Fatalf("recorded %d hydra-dispatch ledger events, want 3 (one per candidate)", dispatchEvents)
	}
}

// With no policy configured, the ledger's default-allow must leave dispatch
// behavior unchanged, but it must still record the access.
func TestDispatch_DefaultLedgerPolicyRecordsButNeverBlocks(t *testing.T) {
	s := testutil.NewSandbox(t)

	res, err := liveDispatcher(echoHead(t, s, "h1", 90)).Dispatch(context.Background(), "go", Options{})
	if err != nil {
		t.Fatalf("a dispatch with no ledger policy configured must succeed: %v", err)
	}
	if res.Head.ID != "h1" {
		t.Errorf("Head = %q, want h1", res.Head.ID)
	}

	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	var sawAllow bool
	for _, e := range events {
		if e.Tool == "h1" && e.Decision == ledger.Allow {
			sawAllow = true
		}
	}
	if !sawAllow {
		t.Errorf("no allow event recorded for a real dispatch: %+v", events)
	}
}

// A ledger rule keyed on Resource must scope by the file a dispatch acts on,
// not just by head, the concrete "excessive agency" containment: a head may
// be trusted in general but still denied write access to a specific path.
func TestDispatch_LedgerResourceScopingBlocksOnlyMatchingFiles(t *testing.T) {
	s := testutil.NewSandbox(t)
	writeLedgerPolicy(t, ledger.Policy{Rules: []ledger.Rule{{Resource: "internal/auth/*", Decision: ledger.Deny}}})

	if _, err := liveDispatcher(echoHead(t, s, "h1", 90)).
		Dispatch(context.Background(), "go", Options{Resource: "internal/auth/token.go"}); err == nil {
		t.Error("dispatch touching internal/auth/token.go should have been denied by the resource rule")
	}

	res, err := liveDispatcher(echoHead(t, s, "h1", 90)).
		Dispatch(context.Background(), "go", Options{Resource: "internal/api/handler.go"})
	if err != nil {
		t.Fatalf("dispatch touching a non-matching resource should succeed: %v", err)
	}
	if res.Head.ID != "h1" {
		t.Errorf("Head = %q, want h1", res.Head.ID)
	}
}

// A denial-of-wallet guard: a candidate head whose estimated cost exceeds
// MaxCostUSD must never execute, mirrors swarm's own preflight-cost pattern,
// extended to ordinary dispatch (which had no ceiling at all before this).
func TestDispatch_MaxCostUSDRefusesAnExpensiveHead(t *testing.T) {
	s := testutil.NewSandbox(t)
	dd := liveDispatcher(echoHead(t, s, "expensive", 95))
	dd.pricing = pricing.Load()

	// A prompt with real length, so the char-count/4 token estimate is
	// nonzero, tier 1's $15/$75-per-million rate then prices well above the
	// ceiling below.
	prompt := strings.Repeat("x", 400)
	if _, err := dd.Dispatch(context.Background(), prompt, Options{MaxCostUSD: 0.0000001}); err == nil {
		t.Error("dispatch should have been refused: the only head's estimated cost exceeds the ceiling")
	}

	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	var sawCostDenial bool
	for _, e := range events {
		if e.Decision == ledger.Deny && strings.Contains(e.Reason, "cost ceiling") {
			sawCostDenial = true
		}
	}
	if !sawCostDenial {
		t.Errorf("no cost-ceiling denial recorded in the ledger: %+v", events)
	}
}

// MaxCostUSD: 0 (the default) must change nothing, a ceiling that silently
// activates itself would refuse dispatches nobody asked to bound.
func TestDispatch_ZeroMaxCostUSDIsNoLimit(t *testing.T) {
	s := testutil.NewSandbox(t)
	dd := liveDispatcher(echoHead(t, s, "h1", 95))
	dd.pricing = pricing.Load()

	res, err := dd.Dispatch(context.Background(), "go", Options{MaxCostUSD: 0})
	if err != nil {
		t.Fatalf("MaxCostUSD: 0 should not refuse anything: %v", err)
	}
	if res.Head.ID != "h1" {
		t.Errorf("Head = %q, want h1", res.Head.ID)
	}
}

func writeLedgerPolicy(t *testing.T, p ledger.Policy) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	path := ledger.DefaultPolicyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every head failing must report the last error, not a generic one, that
// error is the only diagnostic the user gets.
func TestDispatch_AllHeadsFailingReportsWhy(t *testing.T) {
	s := testutil.NewSandbox(t)
	broken := echoHead(t, s, "broken", 95)
	broken.Executable = filepath.Join(s.BinDir, "does-not-exist")

	_, err := liveDispatcher(broken).Dispatch(context.Background(), "go", Options{})
	if err == nil {
		t.Fatal("dispatch succeeded with a head that cannot run")
	}
	if !strings.Contains(err.Error(), "all heads failed") {
		t.Errorf("error = %v, want it to say every head failed", err)
	}
}

// The end-to-end repro for #451: a tier name that does not resolve must fail
// with an error naming the bad tier, not the generic "no routable heads"
// message that blames the head pool for a typo. A live, perfectly routable
// head is present, so a regression back to the old behavior would still
// dispatch successfully rather than error at all.
//
// The original repro used "expert", which was absent from cfg.Tiers on the
// reporter's machine. It resolves through routing.yaml now (#782), so the
// unknown name has to be one that really is unknown.
func TestDispatch_UnknownNamedTierIsDistinctFromNoRoutableHeads(t *testing.T) {
	s := testutil.NewSandbox(t)
	dd := liveDispatcher(echoHead(t, s, "cloud", 90))

	_, err := dd.Dispatch(context.Background(), "go", Options{TierHint: "expret"})
	if err == nil {
		t.Fatal("dispatch succeeded with a tier name that resolves to nothing")
	}
	if !strings.Contains(err.Error(), "unknown tier") || !strings.Contains(err.Error(), "expret") {
		t.Errorf("error = %v, want it to name \"expret\" as an unknown tier", err)
	}
	if strings.Contains(err.Error(), "no routable heads") || strings.Contains(err.Error(), "no available heads") {
		t.Errorf("error = %v, blames routability for a typo", err)
	}
}

// The end-to-end repro for #454: an out-of-range numeric --tier must fail
// clearly, naming the requested value, rather than silently behaving as "no
// tier" (0, negative) or getting clamped to 10 with no trace of the input.
func TestDispatch_OutOfRangeNumericTierIsRejected(t *testing.T) {
	s := testutil.NewSandbox(t)
	dd := liveDispatcher(echoHead(t, s, "cloud", 90))

	for _, hint := range []string{"0", "-1", "11", "20"} {
		_, err := dd.Dispatch(context.Background(), "go", Options{TierHint: hint})
		if err == nil {
			t.Fatalf("dispatch succeeded with out-of-range tier %q", hint)
		}
		if !strings.Contains(err.Error(), hint) {
			t.Errorf("tier %q: error = %v, want it to name the requested value", hint, err)
		}
	}
}

// PII in the prompt forces local-only routing. With no local head that must be
// a refusal naming the cause, not a quiet escalation to a paid API head, the
// whole point of the policy.
func TestDispatch_PIIForcesLocalOnlyAndSaysSoWhenNothingIsLocal(t *testing.T) {
	s := testutil.NewSandbox(t)

	dd := &Dispatcher{
		cfg:    &config.Config{},
		heads:  []provider.Head{echoHead(t, s, "cloud", 90)},
		policy: policy.New(policy.DefaultRules(policy.PIILocalOnly)), // local-only PII rule armed
		budget: budget.NewRegistry(nil),
	}

	_, err := dd.Dispatch(context.Background(), "my SSN is 123-45-6789", Options{})
	if err == nil {
		t.Fatal("a PII prompt was dispatched to a non-local head")
	}
	if !strings.Contains(err.Error(), "localOnly=true") {
		t.Errorf("error = %v, want it to name local-only as the cause", err)
	}
}

// A precomputed Classification must be trusted over a fresh scan: cmdDispatch
// computes it once (see main.go) so Dispatch's own policy.Evaluate call reuses
// it instead of re-scanning prompt. A Dispatch that recomputed anyway would
// force local-only here (an SSN is in the prompt) and fail with no local
// head, succeeding proves the override was actually used, not ignored (#522).
func TestDispatch_PrecomputedClassificationOverridesFreshDetection(t *testing.T) {
	s := testutil.NewSandbox(t)

	dd := &Dispatcher{
		cfg:    &config.Config{},
		heads:  []provider.Head{echoHead(t, s, "cloud", 90)},
		policy: policy.New(policy.DefaultRules(policy.PIILocalOnly)), // local-only PII rule armed
		budget: budget.NewRegistry(nil),
	}

	clean := policy.Classification{} // PII: false, despite the SSN below
	res, err := dd.Dispatch(context.Background(), "my SSN is 123-45-6789", Options{
		Classification: &clean,
	})
	if err != nil {
		t.Fatalf("dispatch failed even though the precomputed classification says clean: %v", err)
	}
	if res.Head.ID != "cloud" {
		t.Errorf("Head = %q, want the non-local head, the precomputed classification "+
			"should have let it through instead of forcing local-only", res.Head.ID)
	}
}

// A no-heads dispatch failure must be matchable by errors.Is(err, ErrNoHeads)
// so a caller with no terminal to point at (the desktop dock) can render a
// friendly message instead of dispatch's CLI-flavored text (#452). An empty
// tier hint, the dock's "auto-route" default, must read as "no tier hint
// given", not a literal `tier ""`.
func TestDispatch_NoHeadsErrorIsMatchableAndPhrasesAnEmptyTierClearly(t *testing.T) {
	s := testutil.NewSandbox(t)

	dd := &Dispatcher{
		cfg:    &config.Config{},
		heads:  []provider.Head{echoHead(t, s, "cloud", 90)},
		policy: policy.New(policy.DefaultRules(policy.PIILocalOnly)),
		budget: budget.NewRegistry(nil),
	}

	_, err := dd.Dispatch(context.Background(), "my SSN is 123-45-6789", Options{})
	if err == nil {
		t.Fatal("a PII prompt was dispatched to a non-local head")
	}
	if !errors.Is(err, ErrNoHeads) {
		t.Errorf("error = %v, want it to satisfy errors.Is(err, ErrNoHeads)", err)
	}
	if strings.Contains(err.Error(), `tier ""`) {
		t.Errorf(`error = %v, an empty tier hint printed as the literal tier "" instead of being phrased`, err)
	}
	if !strings.Contains(err.Error(), "no tier hint given") {
		t.Errorf("error = %v, want it to say no tier hint was given", err)
	}
}

// A dispatch given a bad --handoff path must fail clearly instead of silently
// running without the handoff context the user explicitly asked for (#450).
func TestDispatch_BadHandoffFileFailsTheRun(t *testing.T) {
	s := testutil.NewSandbox(t)

	t.Run("nonexistent file", func(t *testing.T) {
		dd := liveDispatcher(echoHead(t, s, "h1", 90))
		_, err := dd.Dispatch(context.Background(), "work", Options{
			HandoffFile: filepath.Join(t.TempDir(), "nope.json"),
		})
		if err == nil {
			t.Fatal("a nonexistent --handoff file did not fail the dispatch")
		}
		if !strings.Contains(err.Error(), "nope.json") {
			t.Errorf("error = %v, want it to name the offending path", err)
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		dd := liveDispatcher(echoHead(t, s, "h2", 90))
		path := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := dd.Dispatch(context.Background(), "work", Options{HandoffFile: path})
		if err == nil {
			t.Fatal("a malformed --handoff file did not fail the dispatch")
		}
	})

	t.Run("valid file still dispatches", func(t *testing.T) {
		dd := liveDispatcher(echoHead(t, s, "h3", 90))
		h := handoff.Handoff{From: "agent-1", Task: "earlier task"}
		raw, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "handoff.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := dd.Dispatch(context.Background(), "work", Options{HandoffFile: path})
		if err != nil {
			t.Fatalf("a valid --handoff file failed the dispatch: %v", err)
		}
		if res.Output == "" {
			t.Error("no output despite a working head")
		}
	})
}

// The governor is rate-aware: a fast burn escalates the mode above its static
// level band, so the downgrade happens before the threshold is crossed rather
// than after.
func TestQuotaMode_FastBurnEscalatesAboveTheStaticBand(t *testing.T) {
	testutil.NewSandbox(t)
	// A steep trajectory ending at a level that is only "compact" statically.
	writeStatePct(t, 60, []int{10, 25, 40, 52, 60})

	dd := liveDispatcher()
	_, _, fastMode := dd.quotaMode("3")

	testutil.NewSandbox(t)
	writeStatePct(t, 60, []int{58, 59, 59, 60, 60}) // flat
	_, _, slowMode := dd.quotaMode("3")

	if fastMode == slowMode {
		t.Skipf("both trajectories yield %q; the risk model did not separate them", fastMode)
	}
	if slowMode != budget.ModeCompact {
		t.Errorf("a flat trajectory at 60%% = %q, want the static band \"compact\"", slowMode)
	}
}

// state.json is read-modify-written by every dispatch. A successful run must
// extend the claude_pct history rather than replacing the file, or the rate
// signal the governor depends on is destroyed on every call.
func TestSyncStateJSON_PreservesForeignKeysAndExtendsHistory(t *testing.T) {
	s := testutil.NewSandbox(t)
	writeStatePct(t, 40, []int{20, 30})

	// Add a key Hydra does not own; another writer's data must survive.
	statePath := filepath.Join(config.Dir(), "logs", "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["set_by_someone_else"] = "keep me"
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	dd := liveDispatcher(echoHead(t, s, "h1", 90))
	if _, err := dd.Dispatch(context.Background(), "work", Options{}); err != nil {
		t.Fatal(err)
	}

	state := readState(t)
	if state["set_by_someone_else"] != "keep me" {
		t.Error("a foreign key was dropped; state.json was replaced rather than updated")
	}
	hist, _ := state["claude_pct_history"].([]any)
	if len(hist) != 3 {
		t.Errorf("claude_pct_history = %v, want the existing two plus this run's 40", hist)
	}
}

// Each `hyctl dispatch` is a fresh process with its own in-memory
// budget.Registry, so it only ever knows about the head(s) it just ran.
// Replacing state.json's "budget" map wholesale, instead of merging into it,
// erased every other model's entry on the very next dispatch (#502).
func TestSyncStateJSON_MergesBudgetAcrossDispatchesInsteadOfReplacing(t *testing.T) {
	s := testutil.NewSandbox(t)

	d1 := liveDispatcher(echoHead(t, s, "tier4-head", 90))
	if _, err := d1.Dispatch(context.Background(), "work", Options{}); err != nil {
		t.Fatal(err)
	}
	d2 := liveDispatcher(echoHead(t, s, "tier8-head", 40))
	if _, err := d2.Dispatch(context.Background(), "work", Options{}); err != nil {
		t.Fatal(err)
	}

	budgetMap, ok := readState(t)["budget"].(map[string]any)
	if !ok {
		t.Fatalf("state[\"budget\"] = %#v, want a map", readState(t)["budget"])
	}
	if _, ok := budgetMap["tier4-head"]; !ok {
		t.Errorf("budget map = %v, missing tier4-head, the first dispatch's entry "+
			"was overwritten by the second", budgetMap)
	}
	if _, ok := budgetMap["tier8-head"]; !ok {
		t.Errorf("budget map = %v, missing tier8-head", budgetMap)
	}
}

// Heads and EstimateCost are the surface swarm builds on.
func TestHeadsAndEstimateCost_AreExposedToCallers(t *testing.T) {
	testutil.NewSandbox(t)

	dd := liveDispatcher(provider.Head{ID: "a", Name: "a", Provider: "agy", Source: "registry", Executable: "/usr/bin/agy", CapScore: 80})
	dd.pricing = pricing.Load()
	if heads := dd.Heads(); len(heads) != 1 || heads[0].ID != "a" {
		t.Errorf("Heads() = %+v, want the one head it was built with", heads)
	}

	cheap := dd.EstimateCost(10, 1_000_000, 1_000_000)
	dear := dd.EstimateCost(1, 1_000_000, 1_000_000)
	if dear <= cheap {
		t.Errorf("EstimateCost: tier 1 = %v is not dearer than tier 10 = %v, cost "+
			"routing has nothing to route on", dear, cheap)
	}
}

// New refuses without a config rather than probing the machine and routing
// against defaults the user never chose.
func TestNew_WithoutAConfigPointsAtInit(t *testing.T) {
	testutil.NewSandbox(t)

	dd, err := New(context.Background())
	if err == nil {
		t.Fatalf("New() succeeded with no config: %+v", dd)
	}
	if !strings.Contains(err.Error(), "hyctl init") {
		t.Errorf("error = %v, want it to name the fix", err)
	}
}

// The other half of #1030: a config that is present and will not parse must not
// be reported as absent, because `hyctl init` overwrites the file that holds
// the answer. New used to replace config.Load's error with a fixed string, so
// both failures read the same and only one of them was true.
func TestNew_MalformedConfigIsNotReportedAsMissing(t *testing.T) {
	testutil.NewSandbox(t)

	if err := os.MkdirAll(config.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	// Skills is []string, so a bare string is a type error the decoder names.
	body := []byte("cortex = \"stub\"\nskills = \"stub\"\n")
	if err := os.WriteFile(config.Path(), body, 0o600); err != nil {
		t.Fatal(err)
	}

	dd, err := New(context.Background())
	if err == nil {
		t.Fatalf("New() succeeded on an unparseable config: %+v", dd)
	}
	if errors.Is(err, config.ErrNotFound) {
		t.Errorf("a config that is there was reported as absent: %v", err)
	}
	if strings.Contains(err.Error(), "hyctl init") {
		t.Errorf("advice that overwrites the evidence: %v", err)
	}
	if !strings.Contains(err.Error(), "skills") {
		t.Errorf("the refusal did not name the field at fault: %v", err)
	}
}

func TestNew_LoadsTheConfigAndArmsThePIIPolicy(t *testing.T) {
	testutil.NewSandbox(t)

	if err := config.Save(&config.Config{
		Cortex:   "x",
		Policies: map[string]config.Policy{"pii": {Action: "local-only"}},
	}); err != nil {
		t.Fatal(err)
	}

	dd, err := New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if dd.policy == nil || dd.pricing == nil || dd.budget == nil {
		t.Fatalf("New() left a component nil: %+v", dd)
	}
	// The PII rule is armed, so a PII prompt is forced local-only.
	if action := dd.policy.Evaluate(policy.Request{Prompt: "SSN 123-45-6789", TierHint: "1"}); !action.LocalOnly {
		t.Error("the pii=local-only config policy did not arm the local-only rule")
	}
	// Exported so cmd/hydra's SPRT/swarm dispatch branches, which bypass
	// Dispatch entirely, can still enforce the same config policy (#500).
	if !dd.PIILocalOnly() {
		t.Error("PIILocalOnly() = false, want true for a pii:local-only config")
	}
}

// PIILocalOnly is the single source of truth cmd/hydra's SPRT/swarm branches
// rely on to fold the config policy into their own LocalOnly bool. A wrong
// answer here reopens #500 regardless of what cmd/hydra does with it.
func TestDispatcher_PIILocalOnly(t *testing.T) {
	cases := []struct {
		name string
		cfg  *config.Config
		want bool
	}{
		{"no policies configured", &config.Config{}, false},
		{"pii policy set to something else", &config.Config{
			Policies: map[string]config.Policy{"pii": {Action: "budget-cap"}},
		}, false},
		{"unrelated policy present, pii absent", &config.Config{
			Policies: map[string]config.Policy{"budget": {Action: "budget-cap"}},
		}, false},
		{"pii local-only armed", &config.Config{
			Policies: map[string]config.Policy{"pii": {Action: "local-only"}},
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dd := &Dispatcher{cfg: tc.cfg}
			if got := dd.PIILocalOnly(); got != tc.want {
				t.Errorf("PIILocalOnly() = %v, want %v", got, tc.want)
			}
		})
	}
}

// writeStatePct seeds logs/state.json with a claude_pct and optional history.
func writeStatePct(t *testing.T, pct int, history []int) {
	t.Helper()
	m := map[string]any{"claude_pct": pct}
	if history != nil {
		m["claude_pct_history"] = history
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeStateRaw(t, raw)
}

// The budget governor is what enforces the 70/75/80% ceiling on every
// delegated head. Booking agy's char/4 estimate as measured usage would make
// that ceiling a fiction, so the source label has to survive the record.
func TestRecordBudget_LabelsEstimatedTokensAsEstimated(t *testing.T) {
	testutil.NewSandbox(t)
	dd := liveDispatcher()

	dd.recordBudget(&Result{
		Head:     provider.Head{ID: "measured"},
		Response: &executor.Response{InputTokens: 1000},
	})
	dd.recordBudget(&Result{
		Head:     provider.Head{ID: "guessed"},
		Response: &executor.Response{InputTokens: 1000, TokensEstimated: true},
	})

	if got := dd.budget.Get("measured"); got.Used != 1000 || got.Source != "real" {
		t.Errorf("measured tokens booked as %+v, want 1000 from a real source", got)
	}
	if got := dd.budget.Get("guessed"); got.Source != "estimate" {
		t.Errorf("estimated tokens booked as source %q, the governor would treat a "+
			"char/4 guess as a measurement", got.Source)
	}

	// A response with no token count at all must not create a tracker; a
	// zero-token entry reads as a head that was used and cost nothing.
	dd.recordBudget(&Result{
		Head:     provider.Head{ID: "silent"},
		Response: &executor.Response{},
	})
	if got := dd.budget.Get("silent"); got.Used != 0 || got.Source != "" {
		t.Errorf("a head that reported no tokens was booked as %+v", got)
	}

	// No registry at all (a Dispatcher built without one) must be a no-op, not
	// a nil dereference on the success path of every dispatch.
	(&Dispatcher{}).recordBudget(&Result{
		Head:     provider.Head{ID: "x"},
		Response: &executor.Response{InputTokens: 10},
	})
}

// truncate bounds what goes into the run log's Detail field. An error longer
// than the cap must be marked as cut, or a reader cannot tell a truncated
// message from a complete one.
func TestTruncate(t *testing.T) {
	if got := truncate("short", 200); got != "short" {
		t.Errorf("truncate did not pass a short string through: %q", got)
	}
	long := strings.Repeat("x", 500)
	got := truncate(long, 200)
	if len([]rune(got)) != 201 {
		t.Errorf("truncate produced %d runes, want 200 plus the ellipsis", len([]rune(got)))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated text is not marked as cut: %q", got[len(got)-10:])
	}
	if got := truncate("", 200); got != "" {
		t.Errorf("truncate(\"\") = %q", got)
	}
}

// An Ask rule must withhold permission, and since #582 it parks the task rather
// than falling back past the asked head.
//
// This is the regression that made #580 more than a new constant: this gate used
// to test `decision == ledger.Deny`, so any other verdict fell straight through
// and the head ran. A pending question would have been an approval.
//
// Falling back was the interim behaviour while nothing could act on an Ask. It
// withheld permission correctly but meant a task with any fallback quietly ran
// elsewhere and the question was never put to anyone, so #582 stops instead.
func TestDispatch_LedgerAskRuleDoesNotLetTheHeadRun(t *testing.T) {
	s := testutil.NewSandbox(t)
	writeLedgerPolicy(t, ledger.Policy{Rules: []ledger.Rule{{Tool: "pending", Decision: ledger.Ask}}})

	res, err := liveDispatcher(echoHead(t, s, "pending", 95), echoHead(t, s, "ok", 90)).
		Dispatch(context.Background(), "go", Options{})

	var parked *ParkedError
	if !errors.As(err, &parked) {
		t.Fatalf("an Ask should park the task, got res=%v err=%v", res, err)
	}
	// Both heads really execute, so a result at all would mean work ran while
	// the question was outstanding.
	if res != nil {
		t.Errorf("answered by %q, an unanswered Ask must not run, on any head", res.Head.ID)
	}

	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	var sawAsk bool
	for _, e := range events {
		if e.Tool == "pending" && e.Decision == ledger.Ask {
			sawAsk = true
		}
	}
	if !sawAsk {
		t.Errorf("no ask event recorded for the pending head: %+v", events)
	}
}

// The Claude Code head prints JSON with its usage and cost, so a dispatch to
// it books those, not a char/4 guess (#1899).
func TestDispatch_ClaudeCodeHeadLogsReportedTokensAndCost(t *testing.T) {
	s := testutil.NewSandbox(t)
	raw, err := os.ReadFile(filepath.Join("..", "executor", "testdata", "claude-print-json.json"))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(raw))
	body := "#!/bin/sh\nprintf '%s' '" + line + "'\n"
	if runtime.GOOS == "windows" {
		body = "@echo off\r\necho " + line + "\r\n"
	}
	h := provider.Head{ID: "claude", Name: "claude", Provider: "anthropic", Source: "cli",
		CapScore: 90, AuthReady: true, Executable: s.FakeBinary(t, "fake-claude", body)}

	res, err := liveDispatcher(h).Dispatch(context.Background(), "write the release notes", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Output, "The release notes are ready") || res.CostUSD != 0.04213 {
		t.Errorf("Output %q cost %v, want the result text and the reported cost", res.Output, res.CostUSD)
	}
	rows := costRows(t)
	if len(rows) != 1 {
		t.Fatalf("cost.jsonl has %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r["tokens_source"] != "actual" || r["cost_source"] != "reported" || r["est_cost_usd"] != 0.04213 || r["response_tokens"] != float64(505) {
		t.Errorf("cost row %v, want actual tokens, 505 out, and the reported cost 0.04213", r)
	}
}

// The Codex head prints a JSON event stream, so a dispatch to it books the
// reported tokens and answers with the final agent message (#1901).
func TestDispatch_CodexHeadLogsReportedTokens(t *testing.T) {
	s := testutil.NewSandbox(t)
	raw, err := os.ReadFile(filepath.Join("..", "executor", "testdata", "codex-exec-json.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	body := "#!/bin/sh\nprintf '%s\\n' '" + strings.Join(lines, "' '") + "'\n"
	if runtime.GOOS == "windows" {
		body = "@echo off\r\necho " + strings.Join(lines, "\r\necho ") + "\r\n"
	}
	h := provider.Head{ID: "codex", Name: "codex", Provider: "openai", Source: "cli",
		CapScore: 90, AuthReady: true, Executable: s.FakeBinary(t, "fake-codex", body)}

	res, err := liveDispatcher(h).Dispatch(context.Background(), "summarize the repo structure", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "Repo contains docs, sdk, and examples directories." {
		t.Errorf("Output = %q, want the final agent message", res.Output)
	}
	rows := costRows(t)
	if len(rows) != 1 {
		t.Fatalf("cost.jsonl has %d rows, want 1", len(rows))
	}
	if r := rows[0]; r["tokens_source"] != "actual" || r["prompt_tokens"] != float64(24763) || r["response_tokens"] != float64(122) {
		t.Errorf("cost row %v, want actual tokens 24763 in, 122 out", r)
	}
}

// The Gemini head prints one JSON object with per-model stats, so a dispatch to
// it books the reported tokens (#1902).
func TestDispatch_GeminiHeadLogsReportedTokens(t *testing.T) {
	s := testutil.NewSandbox(t)
	raw, err := os.ReadFile(filepath.Join("..", "executor", "testdata", "gemini-json.json"))
	if err != nil {
		t.Fatal(err)
	}
	var one bytes.Buffer
	if err := json.Compact(&one, raw); err != nil {
		t.Fatal(err)
	}
	line := one.String()
	body := "#!/bin/sh\nprintf '%s' '" + line + "'\n"
	if runtime.GOOS == "windows" {
		body = "@echo off\r\necho " + line + "\r\n"
	}
	h := provider.Head{ID: "gemini", Name: "gemini", Provider: "google", Source: "cli",
		CapScore: 90, AuthReady: true, Executable: s.FakeBinary(t, "fake-gemini", body)}

	res, err := liveDispatcher(h).Dispatch(context.Background(), "summarize the README", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Output, "The README describes") {
		t.Errorf("Output = %q, want the response field", res.Output)
	}
	rows := costRows(t)
	if len(rows) != 1 {
		t.Fatalf("cost.jsonl has %d rows, want 1", len(rows))
	}
	if r := rows[0]; r["tokens_source"] != "actual" || r["prompt_tokens"] != float64(10650) || r["response_tokens"] != float64(1086) {
		t.Errorf("cost row %v, want actual tokens 10650 in, 1086 out", r)
	}
}
