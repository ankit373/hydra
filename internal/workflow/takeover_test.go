// SPDX-License-Identifier: MIT

package workflow

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

// age makes the beat file look like its writer has been paused past the timeout.
func age(t *testing.T, id string) {
	t.Helper()
	path, err := beatPath(id)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-beatTimeout - time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// A laptop sleeps through a step, a second process resumes the workflow, and
// the first wakes up. It ran the remaining steps again and then removed the
// second one's heartbeat, which let a third start them once more (#2479).
func TestRun_ARunnerThatWakesAfterATakeoverStops(t *testing.T) {
	testutil.NewSandbox(t)
	w := saved(t, "wf-slept", []Step{{Prompt: "a"}, {Prompt: "b"}})

	type outcome struct {
		w   Workflow
		err error
	}
	midStep, release, ended := make(chan struct{}), make(chan struct{}), make(chan outcome, 1)
	second := &stubRouter{answer: func(n int, _, _ string) (StepResult, error) {
		if n == 1 {
			close(midStep)
			<-release
		}
		return StepResult{Output: "second", Head: "stub"}, nil
	}}
	first := &stubRouter{answer: func(n int, _, _ string) (StepResult, error) {
		if n == 1 {
			age(t, w.ID)
			go func() {
				got, err := Run(context.Background(), w, second, Save)
				ended <- outcome{got, err}
			}()
			select {
			case <-midStep:
			case o := <-ended:
				ended <- o
				t.Errorf("the second runner did not take over: %v", o.err)
			}
		}
		return StepResult{Output: "first", Head: "stub"}, nil
	}}

	_, err := Run(context.Background(), w, first, Save)
	if !errors.Is(err, ErrTakenOver) || !strings.Contains(err.Error(), w.ID) {
		t.Errorf("the first runner returned %v, want %v naming %s", err, ErrTakenOver, w.ID)
	}
	if len(first.calls) != 1 {
		t.Errorf("the first runner made %d calls, want 1: the rest belong to the second", len(first.calls))
	}
	if !alive(w.ID) {
		t.Error("the second runner's heartbeat is gone, so its live run reads as interrupted")
	}
	third := &stubRouter{}
	if _, err := Run(context.Background(), w, third, func(Workflow) error { return nil }); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("a third runner returned %v, want %v", err, ErrAlreadyRunning)
	}
	if len(third.calls) != 0 {
		t.Errorf("a third runner made %d calls, want 0", len(third.calls))
	}

	close(release)
	if o := <-ended; o.err != nil || o.w.Status != Done {
		t.Errorf("the second runner ended %q, %v, want done", o.w.Status, o.err)
	}
}

// The new runner may be finished by the time the old one wakes. Its record is
// the result, and nothing is running any more.
func TestRun_ARunnerThatWakesAfterTheOtherFinishedLeavesTheRecord(t *testing.T) {
	testutil.NewSandbox(t)
	w := saved(t, "wf-late", []Step{{Prompt: "a"}, {Prompt: "b"}})

	second := &stubRouter{answer: func(int, string, string) (StepResult, error) {
		return StepResult{Output: "second", Head: "stub"}, nil
	}}
	first := &stubRouter{answer: func(n int, _, _ string) (StepResult, error) {
		if n == 1 {
			age(t, w.ID)
			if _, err := Run(context.Background(), w, second, Save); err != nil {
				t.Errorf("the second runner failed: %v", err)
			}
		}
		return StepResult{Output: "first", Head: "stub"}, nil
	}}

	if _, err := Run(context.Background(), w, first, Save); !errors.Is(err, ErrTakenOver) {
		t.Errorf("the first runner returned %v, want %v", err, ErrTakenOver)
	}
	if len(first.calls) != 1 {
		t.Errorf("the first runner made %d calls, want 1", len(first.calls))
	}
	got, err := Load(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != Done || got.Steps[0].Output != "second" {
		t.Errorf("record is %q with step 1 output %q, want the second runner's finished one", got.Status, got.Steps[0].Output)
	}
	if alive(w.ID) {
		t.Error("a finished workflow reads as running")
	}
}

// What the old runner's timer and its stop do once the file is another's.
func TestBeat_AnOldOwnerLeavesTheFileAlone(t *testing.T) {
	testutil.NewSandbox(t)
	w := saved(t, "wf-beat", []Step{{Prompt: "a"}})
	path, err := beatPath(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	old, err := heartbeat(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	age(t, w.ID)
	if err := old.renew(); err != nil || !alive(w.ID) {
		t.Fatalf("a runner that woke before anyone took over: %v, alive %v; want its beat back", err, alive(w.ID))
	}

	age(t, w.ID)
	if _, err := takeBeat(path); err != nil {
		t.Fatal(err)
	}
	age(t, w.ID)
	if err := old.renew(); !errors.Is(err, ErrTakenOver) {
		t.Errorf("renew() = %v, want %v", err, ErrTakenOver)
	}
	if alive(w.ID) {
		t.Error("the old runner touched the new one's heartbeat")
	}
	old.stop()
	old.stop()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the old runner removed the new one's heartbeat: %v", err)
	}
}

// A store that cannot be written must not stop the work, then or later.
func TestBeat_AnUnwrittenClaimIsTriedAgain(t *testing.T) {
	testutil.NewSandbox(t)
	w := saved(t, "wf-full", []Step{{Prompt: "a"}})
	path, err := beatPath(w.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A full disk creates the file and writes nothing into it.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b := &beat{path: path, token: "mine"}
	if err := b.renew(); err != nil {
		t.Fatalf("renew() = %v, want the claim written", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "mine" {
		t.Errorf("file holds %q, %v, want the claim", raw, err)
	}
}
