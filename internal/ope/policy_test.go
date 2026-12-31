// SPDX-License-Identifier: MIT

package ope

import "testing"

func TestParsePolicy_KnownNames(t *testing.T) {
	cases := []struct{ spec, name string }{
		{"local", "local heads only"},
		{"tier:4", "always tier 4"},
		{"model:qwen3", "always qwen3"},
		{"  LOCAL  ", "local heads only"},
	}
	for _, c := range cases {
		p, err := ParsePolicy(c.spec, Env{})
		if err != nil {
			t.Errorf("ParsePolicy(%q): %v", c.spec, err)
			continue
		}
		if p.Name() != c.name {
			t.Errorf("ParsePolicy(%q).Name() = %q, want %q", c.spec, p.Name(), c.name)
		}
	}
}

// An unknown name must list what is accepted. "unknown policy" alone leaves
// someone guessing at a closed set.
func TestParsePolicy_UnknownNameListsTheAlternatives(t *testing.T) {
	_, err := ParsePolicy("wishful", Env{})
	if err == nil {
		t.Fatal("ParsePolicy accepted an unknown policy")
	}
	for _, want := range PolicyNames() {
		if !contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestParsePolicy_MalformedTierAndModel(t *testing.T) {
	for _, spec := range []string{"tier:", "tier:abc", "model:"} {
		if _, err := ParsePolicy(spec, Env{}); err == nil {
			t.Errorf("ParsePolicy(%q) returned no error", spec)
		}
	}
}

// A shift is from the tier the router would have picked, which no row logs. The old
// names must say so, not read as a typo.
func TestParsePolicy_ShiftsAreRefusedWithTheReason(t *testing.T) {
	for _, spec := range []string{"cheaper", "cheaper-by-2", "stronger"} {
		_, err := ParsePolicy(spec, Env{})
		if err == nil {
			t.Fatalf("ParsePolicy(%q) was accepted", spec)
		}
		if !contains(err.Error(), "no row logs the tier") || !contains(err.Error(), "tier:<n>") {
			t.Errorf("ParsePolicy(%q) = %v, want the reason and what to use instead", spec, err)
		}
	}
	if _, err := ParsePolicy("", Env{}); err == nil || !contains(err.Error(), "constraint") {
		t.Errorf("no policy = %v, want an error listing them", err)
	}
}

// Two models share tier 8. The policy names neither, so each counts half: a full
// weight each would add up to twice the rows.
func TestScore_SplitsATierOverItsHeads(t *testing.T) {
	ds := []Decision{{Head: "a", Tier: 8}, {Head: "b", Tier: 8}, {Head: "c", Tier: 3}, {Tier: 8}}
	probs, known, heads := Score(PinnedTier{Tier: 8}, ds)
	if heads != 2 {
		t.Errorf("heads = %d, want 2; a row naming none is not a third", heads)
	}
	for i, want := range []float64{0.5, 0.5, 0, 0.5} {
		if probs[i] != want || !known[i] {
			t.Errorf("row %d = %v (known %v), want %v", i, probs[i], known[i], want)
		}
	}
	// The constraint picks one head per domain, so two domains are not two heads.
	byDomain := Constraint{Chosen: func(domain string) (string, bool) { return domain, domain != "z" }}
	probs, known, heads = Score(byDomain, []Decision{{Head: "a", Domain: "a"}, {Head: "b", Domain: "b"}, {Head: "a", Domain: "z"}})
	if heads != 1 || probs[0] != 1 || probs[1] != 1 || known[2] {
		t.Errorf("constraint scored %v, known %v, heads %d", probs, known, heads)
	}
}

func TestPinnedTierAndModel(t *testing.T) {
	if got, _ := (PinnedTier{Tier: 8}).Would(Decision{Tier: 8}); !got {
		t.Errorf("PinnedTier(8).Would(tier 8) = %v, want true", got)
	}
	if got, _ := (PinnedTier{Tier: 8}).Would(Decision{Tier: 3}); got {
		t.Errorf("PinnedTier(8).Would(tier 3) = %v, want false", got)
	}
	// Model names arrive from a lowercased command line, so matching has to be
	// case-insensitive or `model:Claude-Sonnet-5` silently matches nothing.
	if got, _ := (PinnedModel{Model: "claude-sonnet-5"}).Would(Decision{Model: "Claude-Sonnet-5"}); !got {
		t.Errorf("model matching is case-sensitive, so a capitalised log entry never matches")
	}
}

func TestLocalOnly_RecognisesLocalRowsByExecutorOrPool(t *testing.T) {
	p := LocalOnly{}
	if got, _ := p.Would(Decision{Executor: "ollama"}); !got {
		t.Errorf("ollama executor = %v, want true", got)
	}
	if got, _ := p.Would(Decision{Pool: "local"}); !got {
		t.Errorf("local pool = %v, want true", got)
	}
	if got, _ := p.Would(Decision{Executor: "http", Pool: "api"}); got {
		t.Errorf("an API row = %v, want false", got)
	}
}

func TestSortedTiers(t *testing.T) {
	got := SortedTiers(TiersIn([]int{8, 1, 4, 1}))
	want := []int{1, 4, 8}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// The constraint policy needs the machine, not just the log. Refusing without
// it beats scoring every row 0, which reads as "the policy would never do
// this" rather than "nothing here could answer".
func TestParsePolicy_ConstraintNeedsTheMachine(t *testing.T) {
	if _, err := ParsePolicy("constraint", Env{}); err == nil {
		t.Error("the constraint policy was accepted with no way to say what it would choose")
	}
	chosen := func(string) (string, bool) { return "local", true }
	p, err := ParsePolicy("constraint", Env{Chosen: chosen})
	if err != nil {
		t.Fatalf("ParsePolicy(constraint): %v", err)
	}
	if _, ok := p.(Constraint); !ok {
		t.Errorf("ParsePolicy(constraint) returned %T", p)
	}
}

// A row that predates domain logging cannot say what the constraint would have
// done with it. Abstaining drops it from the estimate; scoring it 0 would
// assert the policy routed elsewhere, which is a claim nobody can support.
func TestConstraint_AbstainsOnRowsThatCannotAnswer(t *testing.T) {
	asked := 0
	p := Constraint{Chosen: func(string) (string, bool) { asked++; return "local", true }}

	for _, d := range []Decision{
		{Head: "local"}, // no domain
		{Domain: "go"},  // no head
		{},              // neither
	} {
		if picks, known := p.Would(d); picks || known {
			t.Errorf("%+v scored %v, known %v, want neither", d, picks, known)
		}
	}
	if asked != 0 {
		t.Errorf("asked the machine %d times about rows that carry no context", asked)
	}
}

// The policy agrees with the row exactly when the head it would choose is the
// head that ran, and head ids are compared without regard to case because the
// log and the probe do not always agree on it.
func TestConstraint_MatchesTheHeadItWouldChoose(t *testing.T) {
	p := Constraint{Chosen: func(domain string) (string, bool) {
		if domain != "go" {
			return "", false
		}
		return "ollama/qwen3:4b", true
	}}

	if got, _ := p.Would(Decision{Domain: "go", Head: "Ollama/Qwen3:4b"}); !got {
		t.Errorf("the head it would choose scored %v, want true", got)
	}
	if got, _ := p.Would(Decision{Domain: "go", Head: "anthropic/claude"}); got {
		t.Errorf("a head it would not choose scored %v, want false", got)
	}
	// A domain the machine cannot route for is not a disagreement.
	if got, _ := p.Would(Decision{Domain: "cobol", Head: "ollama/qwen3:4b"}); got {
		t.Errorf("an unroutable domain scored %v, want false", got)
	}
}

// A policy that cannot be listed cannot be asked for.
func TestPolicyNames_ListsTheConstraint(t *testing.T) {
	for _, n := range PolicyNames() {
		if n == "constraint" {
			return
		}
	}
	t.Errorf("PolicyNames() = %v, missing the constraint policy", PolicyNames())
}
