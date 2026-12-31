// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/health"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// Made-up values only.
const (
	gateEmail  = "sam.lee@example.com"
	gatePrompt = "reply to " + gateEmail + " about the refund"
)

// echoingExecutor keeps what each head was sent and answers with reply.
type echoingExecutor struct {
	capturingExecutor
	reply string
}

func (e *echoingExecutor) Execute(ctx context.Context, req executor.Request) (*executor.Response, error) {
	_, _ = e.capturingExecutor.Execute(ctx, req)
	return &executor.Response{Output: e.reply}, nil
}

// runs is one prompt through each way of fanning out.
func runs(sw *Swarm, prompt string, opts Options) map[string]func() ([]Attempt, error) {
	return map[string]func() ([]Attempt, error){
		"swarm": func() ([]Attempt, error) {
			o := opts
			o.Mode = ModeAll
			res, err := sw.Run(context.Background(), prompt, o)
			if err != nil {
				return nil, err
			}
			return res.Attempts, nil
		},
		"confidence": func() ([]Attempt, error) {
			o := opts
			o.Confidence = 0.5
			res, err := sw.RunSPRT(context.Background(), prompt, o)
			if err != nil {
				return nil, err
			}
			return res.Attempts, nil
		},
	}
}

func policyConfig(t *testing.T, action string) {
	t.Helper()
	testutil.NewSandbox(t)
	if err := config.Save(&config.Config{Cortex: "h1",
		Policies: map[string]config.Policy{"pii": {Action: action}}}); err != nil {
		t.Fatal(err)
	}
}

func TestFanOut_RedactPolicySendsPlaceholders(t *testing.T) {
	policyConfig(t, policy.PIIRedact)
	ex := &echoingExecutor{reply: "Sent to <<EMAIL_1>>."}
	withStubExecutor(t, ex)
	local := registryHead("home", "Home", 80)
	local.LocalOnly = true

	sw := newSwarm(t, registryHead("away", "Away", 90))
	attempts, err := runs(sw, gatePrompt, Options{})["swarm"]()
	if err != nil {
		t.Fatal(err)
	}
	if got := ex.seen(); len(got) != 1 || strings.Contains(got[0], gateEmail) || !strings.Contains(got[0], "<<EMAIL_1>>") {
		t.Errorf("the hosted head was sent %q, want the email as a placeholder", got)
	}
	if got := attempts[0].Output; got != "Sent to "+gateEmail+"." {
		t.Errorf("answer = %q, want the email put back", got)
	}

	if _, err := runs(newSwarm(t, local), gatePrompt, Options{})["swarm"](); err != nil {
		t.Fatal(err)
	}
	if got := ex.seen(); got[1] != gatePrompt {
		t.Errorf("the local head was sent %q, want the original", got[1])
	}
}

func TestFanOut_HeldBackPromptReachesNoHostedHead(t *testing.T) {
	for name, tc := range map[string]struct {
		prompt string
		opts   Options
	}{
		"pii under local-only": {gatePrompt, Options{}},
		"a secret file":        {"what does this set?", Options{Resource: "deploy/.env"}},
	} {
		policyConfig(t, policy.PIILocalOnly)
		ex := &echoingExecutor{reply: "ok"}
		withStubExecutor(t, ex)
		away, home := registryHead("away", "Away", 90), registryHead("home", "Home", 50)
		home.LocalOnly = true

		for mode, run := range runs(newSwarm(t, away), tc.prompt, tc.opts) {
			if _, err := run(); err == nil || len(ex.seen()) != 0 {
				t.Errorf("%s, %s: err = %v and %d heads ran, want a refusal", name, mode, err, len(ex.seen()))
			}
		}
		attempts, err := runs(newSwarm(t, away, home), tc.prompt, tc.opts)["swarm"]()
		if err != nil || len(attempts) != 1 || attempts[0].Head.ID != "home" {
			t.Errorf("%s: attempts %+v, err %v; want the local head alone", name, attempts, err)
		}
	}
}

// failing always fails, as a head that is down does.
type failing struct{}

func (failing) Execute(context.Context, executor.Request) (*executor.Response, error) {
	return nil, errors.New("connection refused")
}

func TestFanOut_UsesTheBreaker(t *testing.T) {
	policyConfig(t, "")
	down, up := registryHead("down", "Down", 90), registryHead("up", "Up", 80)
	orig := executorFor
	t.Cleanup(func() { executorFor = orig })
	executorFor = func(h provider.Head) executor.Executor {
		if h.ID == "down" {
			return failing{}
		}
		return &echoingExecutor{reply: "ok"}
	}

	for range 2 {
		if _, err := runs(newSwarm(t, down, up), "q", Options{})["swarm"](); err != nil {
			t.Fatal(err)
		}
	}
	attempts, err := runs(newSwarm(t, down, up), "q", Options{})["swarm"]()
	if err != nil || len(attempts) != 1 || attempts[0].Head.ID != "up" {
		t.Errorf("attempts %+v, err %v; want the head that failed twice left out", attempts, err)
	}
	_, err = runs(newSwarm(t, down), "q", Options{HeadIDs: []string{"down"}})["swarm"]()
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("err = %v, want it to say why the named head is parked", err)
	}
}

// The head that loses a race is cancelled, not broken.
func TestRace_DoesNotParkTheLosers(t *testing.T) {
	policyConfig(t, "")
	orig := executorFor
	t.Cleanup(func() { executorFor = orig })
	executorFor = func(h provider.Head) executor.Executor {
		if h.ID == "slow" {
			return hangingExecutor{}
		}
		return &echoingExecutor{reply: "ok"}
	}
	for range 3 {
		sw := newSwarm(t, registryHead("quick", "Quick", 80), registryHead("slow", "Slow", 90))
		res, err := sw.Run(context.Background(), "q", Options{Mode: ModeRace})
		if err != nil || len(res.Attempts) != 2 {
			t.Fatalf("res %+v, err %v; want both heads racing", res, err)
		}
	}
	if why, parked := health.Open(health.DefaultPath()).Blocked("slow", time.Now()); parked {
		t.Errorf("the losing head was parked: %s", why)
	}
}

// Without a decision there is nothing to say the prompt may leave.
func TestExecuteHead_RefusesWithoutAGuard(t *testing.T) {
	testutil.NewSandbox(t)
	calls := 0
	withStubExecutor(t, countingExecutor{&calls})
	if a := executeHead(context.Background(), registryHead("h1", "H1", 90), Options{}, nil); a.Status != StatusFailed || calls != 0 {
		t.Errorf("status %q after %d calls, want a refusal", a.Status, calls)
	}
}

// replying answers every call with the same result.
type replying struct {
	resp *executor.Response
	err  error
}

func (r replying) Execute(context.Context, executor.Request) (*executor.Response, error) {
	return r.resp, r.err
}

// Only a model's own failure is counted: twice is what parks it.
func TestFanOut_OnlyAModelFailureIsCounted(t *testing.T) {
	refused := &executor.StatusError{HeadID: "h", Code: http.StatusBadRequest}
	for name, tc := range map[string]struct {
		exec   executor.Executor
		opts   Options
		status HeadStatus
		parked bool
	}{
		"complete":                {exec: replying{resp: &executor.Response{Output: "ok"}}, status: StatusOK},
		"cut off":                 {exec: replying{resp: &executor.Response{Output: "o", Truncated: true}}, status: StatusOK},
		"refused for every model": {exec: replying{err: executor.ErrUnaskable}, status: StatusFailed},
		"refused by this model":   {exec: replying{err: refused}, status: StatusFailed},
		"model failed":            {exec: failing{}, status: StatusFailed, parked: true},
		"timed out": {
			exec: hangingExecutor{}, opts: Options{PerHeadTimeout: 20 * time.Millisecond},
			status: StatusTimeout, parked: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			policyConfig(t, "")
			withStubExecutor(t, tc.exec)
			for range 2 {
				attempts, err := runs(newSwarm(t, registryHead("h", "H", 90)), "q", tc.opts)["swarm"]()
				if err != nil || attempts[0].Status != tc.status {
					t.Errorf("attempts %+v, err %v; want status %q", attempts, err, tc.status)
				}
			}
			if _, parked := health.Open(health.DefaultPath()).Blocked("h", time.Now()); parked != tc.parked {
				t.Errorf("parked = %v, want %v", parked, tc.parked)
			}
		})
	}
}
