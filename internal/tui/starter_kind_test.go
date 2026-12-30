// SPDX-License-Identifier: MIT

package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/testutil"
)

// Each starter names its kind on the route line and routes on that cell.
func TestStarter_SetsItsKindOfWork(t *testing.T) {
	if len(ckStarterKinds) != len(ckStarters) {
		t.Fatalf("%d starter kinds for %d starters", len(ckStarterKinds), len(ckStarters))
	}
	for i, want := range []string{"summary", "extraction", "writing", "code"} {
		t.Run(want, func(t *testing.T) {
			testutil.NewSandbox(t)
			stubExec(t)
			var routed string
			answer := stubAnswer("done", 0)
			ckDispatchStage = func(ctx context.Context, tk *ckTask, a, b string, s byte, on dispatch.OnStream) (ckStageOut, error) {
				routed = ckTaskDomain(*tk)
				return answer(ctx, tk, a, b, s, on)
			}

			m := chatFixture("ask")
			m = typed(m, string(rune('1'+i)))
			m, cmd := enter(m)
			if m.th().exec == nil || cmd == nil {
				t.Fatal("picking the starter did not start a task")
			}
			joined := stripANSI(strings.Join(m.th().log, "\n"))
			if !strings.Contains(joined, "why "+want+",") {
				t.Errorf("route line does not name %s:\n%s", want, joined)
			}
			runCmds(t, m, cmd)
			if routed != want+".general" {
				t.Errorf("routes on %q, want %s.general", routed, want)
			}
		})
	}
}

// An edited starter is free text: it stays unnamed until a classifier names it.
func TestStarter_EditedIsNotSure(t *testing.T) {
	if got := ckStarterKind(ckStarters[0] + " in Germany"); got != "" {
		t.Errorf("edited starter got kind %q, want none", got)
	}
	if got := ckTaskDomain(ckTask{}); got != "" {
		t.Errorf("unnamed task routes on %q, want the pooled ranking", got)
	}
}
