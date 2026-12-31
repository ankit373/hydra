// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/capabilities"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/provider"
	_ "github.com/ankit373/hydra/internal/provider/env"
	"github.com/ankit373/hydra/internal/testutil"
)

// longPrompt is about 2000 tokens, more than a head from window(h, 1000) reads.
var longPrompt = strings.Repeat("word ", 1600)

func window(h provider.Head, tokens string) provider.Head {
	h.Meta = map[string]string{"model_ctx": tokens}
	return h
}

func headIDs(heads []provider.Head) []string {
	var ids []string
	for _, h := range heads {
		ids = append(ids, h.ID)
	}
	slices.Sort(ids)
	return ids
}

// One request through a plain dispatch and through swarm reaches the same models (#2461).
func TestPlan_DropsTheHeadsDispatchDrops(t *testing.T) {
	s := testutil.NewSandbox(t)
	for _, key := range []string{"OPENAI_API_KEY", "GROQ_API_KEY", "MISTRAL_API_KEY"} {
		s.SetKey(t, key, "test")
	}
	if err := config.Save(&config.Config{Cortex: "h1"}); err != nil {
		t.Fatal(err)
	}
	newDispatcher := func() *dispatch.Dispatcher {
		d, err := dispatch.New(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	var small string
	for _, h := range newDispatcher().Heads() {
		if h.Provider == "groq" {
			small = h.ID
		}
	}
	if err := capabilities.SaveOverlay(capabilities.DefaultOverlayPath(), []capabilities.Entry{
		{ID: small, Name: small, Provider: "groq", CapScore: 90, EffectiveContext: 1000},
	}); err != nil {
		t.Fatal(err)
	}
	d := newDispatcher()

	for _, tc := range []struct {
		name, prompt, tier string
		dropped            bool
	}{
		{"too long", longPrompt, "", true},
		{"too long, with a tier", longPrompt, "1", true},
		{"short", "hi", "", false},
	} {
		single, err := d.Dispatch(context.Background(), tc.prompt, dispatch.Options{TierHint: tc.tier, DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		want := headIDs(append([]provider.Head{single.Head}, single.Fallbacks...))
		planned, _, err := New(d, d.Heads(), nil).Plan(tc.prompt, Options{TierHint: tc.tier, MaxHeads: 100})
		if err != nil {
			t.Fatal(err)
		}
		if got := headIDs(planned); !slices.Equal(got, want) || slices.Contains(got, small) == tc.dropped {
			t.Errorf("%s: swarm asks %v, dispatch %v; small is %s", tc.name, got, want, small)
		}
	}
}

// Both ways of fanning out, and the place of a dropped head goes to the next one.
func TestFanOut_NeverAsksAHeadThePromptDoesNotFit(t *testing.T) {
	policyConfig(t, "")
	withStubExecutor(t, &echoingExecutor{reply: "ok"})
	seedCalibration(t, "default", "small", "big")
	small, big := window(registryHead("small", "Small", 90), "1000"), registryHead("big", "Big", 50)
	for mode, run := range runs(newSwarm(t, small, big), longPrompt, Options{MaxHeads: 1}) {
		attempts, err := run()
		if err != nil || len(attempts) != 1 || attempts[0].Head.ID != "big" {
			t.Errorf("%s: attempts %+v, err %v; want big alone", mode, attempts, err)
		}
	}
}

// As in dispatch, a tier whose models are all too small is an error, not a
// quiet climb to a dearer one, and a model named by the user is asked anyway.
func TestPlan_NoHeadFits(t *testing.T) {
	policyConfig(t, "")
	small, big := window(registryHead("small", "Small", 20), "1000"), registryHead("big", "Big", 99)

	_, _, err := newSwarm(t, small, big).Plan(longPrompt, Options{TierHint: "9"})
	if !errors.Is(err, dispatch.ErrNoHeads) || !strings.Contains(err.Error(), "small: the prompt is about") {
		t.Errorf("err = %v, want it to name small and say why", err)
	}
	planned, _, err := newSwarm(t, small, big).Plan(longPrompt, Options{HeadIDs: []string{"small"}})
	if err != nil || len(planned) != 1 {
		t.Errorf("planned %v, err %v; want the named head", headIDs(planned), err)
	}
}

// A secret no local model can read is refused, or leaves only when the user has
// turned strict egress off.
func TestPlan_SecretThatFitsNoLocalHead(t *testing.T) {
	for _, strict := range []bool{true, false} {
		testutil.NewSandbox(t)
		cfg := &config.Config{Cortex: "h1"}
		cfg.Egress.Strict = &strict
		if err := config.Save(cfg); err != nil {
			t.Fatal(err)
		}
		home := window(registryHead("home", "Home", 50), "1000")
		home.LocalOnly = true
		planned, _, err := newSwarm(t, home, registryHead("away", "Away", 90)).
			Plan(longPrompt, Options{Resource: "deploy/.env"})
		if strict && (err == nil || !strings.Contains(err.Error(), "classified secret")) {
			t.Errorf("strict: planned %v, err %v; want a refusal", headIDs(planned), err)
		}
		if !strict && !slices.Equal(headIDs(planned), []string{"away"}) {
			t.Errorf("not strict: planned %v, err %v; want away", headIDs(planned), err)
		}
	}
}
