// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/testutil"
)

func TestOutcomeOf(t *testing.T) {
	live, gone := context.Background(), cancelledContext()
	for name, tc := range map[string]struct {
		ctx  context.Context
		resp *executor.Response
		err  error
		want Outcome
	}{
		"an answer":                             {ctx: live, resp: &executor.Response{}, want: Complete},
		"an answer as the caller left":          {ctx: gone, resp: &executor.Response{}, want: Complete},
		"an answer at its length limit":         {ctx: live, resp: &executor.Response{Truncated: true}, want: CutOff},
		"the caller left":                       {ctx: gone, err: context.Canceled, want: Cancelled},
		"the caller left, whatever the error":   {ctx: gone, err: &executor.StatusError{Code: 400}, want: Cancelled},
		"a limit of ours, with the caller here": {ctx: live, err: context.DeadlineExceeded, want: ModelFailed},
		"no model can be asked":                 {ctx: gone, err: fmt.Errorf("x: %w", executor.ErrUnaskable), want: RequestRefused},
		"too long for this model":               {ctx: live, err: &executor.StatusError{Code: 413}, want: RequestRefused},
		"a stream that stopped partway":         {ctx: live, err: executor.ErrIncomplete, want: ModelFailed},
		"busy":                                  {ctx: live, err: &executor.StatusError{Code: 429}, want: ModelFailed},
		"anything else":                         {ctx: live, err: errors.New("connection refused"), want: ModelFailed},
	} {
		if got := outcomeOf(tc.ctx, tc.resp, tc.err); got != tc.want {
			t.Errorf("%s: outcome %d, want %d", name, got, tc.want)
		}
	}
}

func cancelledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// The gates cleared the Guard's text, so that is the only text a head is sent.
func TestAttempt_SendsOnlyWhatTheGatesCleared(t *testing.T) {
	testutil.NewSandbox(t)
	head, rec := recordingHead(t, "h", "ok")
	call := Call{Request: executor.Request{Prompt: "never checked"}}
	if a := (*Guard)(nil).Attempt(context.Background(), head, call); a.Outcome != Withheld || a.Err == nil || rec.sent() != "" {
		t.Errorf("without a guard: outcome %d, err %v, sent %q; want it withheld", a.Outcome, a.Err, rec.sent())
	}
	g, err := liveDispatcher(head).Guard(context.Background(), "test", "checked", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if a := g.Attempt(context.Background(), head, call); a.Outcome != Complete || rec.sent() != "checked" {
		t.Errorf("outcome %d and sent %q, want the guard's prompt", a.Outcome, rec.sent())
	}
}
