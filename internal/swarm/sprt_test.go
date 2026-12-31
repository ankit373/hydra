// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
	"github.com/ankit373/hydra/internal/trust"
)

func TestParseYesNo(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"YES", true},
		{"yes", true},
		{"Yes, they are equivalent.", true},
		{"NO", false},
		{"no, different behavior", false},
		{"  yes\n", true},
		{"They are equivalent, yes", true}, // first decisive token wins
		{"maybe, but leaning yes", true},   // skips non-decisive words
		{"", false},                        // empty → conservative NO
		{"I cannot determine", false},      // ambiguous → conservative NO
		{"nope", false},                    // "no" prefix
	}
	for _, c := range cases {
		if got := parseYesNo(c.in); got != c.want {
			t.Errorf("parseYesNo(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestBuildEquivalencePrompt(t *testing.T) {
	p := buildEquivalencePrompt("write add", "return a+b", "return b+a")
	for _, want := range []string{"write add", "return a+b", "return b+a", "YES or NO", "EQUIVALENT"} {
		if !strings.Contains(p, want) {
			t.Errorf("equivalence prompt missing %q", want)
		}
	}
}

// sameModel answers for one model behind every source: all of them give the same
// answer, right with chance p.
type sameModel struct{ right bool }

func (m sameModel) Execute(context.Context, trust.Source, trust.Task) (trust.Answer, error) {
	if m.right {
		return trust.Answer{Text: "right"}, nil
	}
	return trust.Answer{Text: "wrong"}, nil
}

// Each source alone is worth P(correct) 0.86, and the model behind both is right that
// often. Counted twice it reads 0.97, which would accept every answer at a 0.95 target.
func TestSources_OneModelThroughTwoProvidersCountsOnce(t *testing.T) {
	testutil.NewSandbox(t)
	const answers, right, target = 2000, 6.0 / 7, 0.95
	cal := newTestCalibrator(t)
	hs := []provider.Head{
		{ID: "openrouter/vendor/one", Provider: "openrouter", Meta: map[string]string{"model": "vendor/one"}},
		{ID: "litellm/prod", Provider: "litellm", Meta: map[string]string{"model": "prod", "litellm_upstream": "vendor", "litellm_upstream_model": "vendor/one"}},
	}
	for _, h := range hs { // se = sp = 6/7 after the prior
		for i := range 40 {
			_ = cal.Update(h.ID, testDomain, i%20 < 17+i/20, trust.OutcomeCorrect)
			_ = cal.Update(h.ID, testDomain, i%20 >= 17+i/20, trust.OutcomeIncorrect)
		}
	}
	sources := (&Swarm{}).Sources("prompt", hs)
	run := func(sources []trust.Source) (accepted, wrong float64) {
		rng := rand.New(rand.NewPCG(2366, 1))
		for range answers {
			m := sameModel{right: rng.Float64() < right}
			res, err := trust.Run(context.Background(), trust.Task{Domain: testDomain}, sources, m, cal,
				trust.Target{Confidence: target}, trust.WithCoAgreement(&trust.CoAgreement{}))
			if err != nil {
				t.Fatal(err)
			}
			if res.Decision == trust.DecisionAccept {
				accepted++
				if !m.right {
					wrong++
				}
			}
		}
		return accepted, wrong
	}
	byProvider := []trust.Source{{ID: hs[0].ID, Family: hs[0].Provider}, {ID: hs[1].ID, Family: hs[1].Provider}}
	oldAccepted, oldWrong := run(byProvider)
	accepted, wrong := run(sources)
	t.Logf("target %.2f: keyed by provider accepts %.0f of %d, %.1f%% wrong; keyed by model accepts %.0f",
		target, oldAccepted, answers, 100*oldWrong/oldAccepted, accepted)
	if oldWrong/oldAccepted < 0.10 {
		t.Errorf("the simulation no longer shows the error it guards against")
	}
	if wrong > (1-target)*max(accepted, 1) {
		t.Errorf("%.0f of %.0f accepted answers were wrong at a target of %.2f", wrong, accepted, target)
	}
}
