// SPDX-License-Identifier: MIT

package idle

import (
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/testutil"
)

// Two `hyctl serve` count, spend and number their packs in one directory (#2543).
func TestIdleStateOfOtherProcessesIsKept(t *testing.T) {
	const procs, rounds = 4, 25
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	scheduler := func() *Scheduler { return NewScheduler(Env{Dir: config.Dir(), MaxNight: time.Hour}) }
	if testutil.Contend(t, procs, nil, func(who int) {
		s := scheduler()
		for range rounds {
			if err := MarkUsed(config.Dir(), "c", 1, now); err != nil {
				t.Fatal(err)
			}
			s.addSpent(now, time.Second)
			s.reject(Job{Conv: "c"}, Result{}, Pack{}, Verdict{}, now)
		}
	}) {
		return
	}
	if got := readUsed(config.Dir(), "c")["1"].Count; got != procs*rounds {
		t.Errorf("%d of %d uses counted", got, procs*rounds)
	}
	if got := time.Hour - scheduler().nightLeft(now); got != procs*rounds*time.Second {
		t.Errorf("%v of %ds counted against the night's cap", got, procs*rounds)
	}
	if got, err := packNumbers(config.Dir(), "c", true); err != nil || len(got) != procs*rounds {
		t.Errorf("%d of %d packs left, err=%v", len(got), procs*rounds, err)
	}
}
