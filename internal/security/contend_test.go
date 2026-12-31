// SPDX-License-Identifier: MIT

package security

import (
	"fmt"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

func model(who, i int, digest string) provider.Head {
	return provider.Head{ID: fmt.Sprintf("%d-%d", who, i), Meta: map[string]string{"model_digest": digest}}
}

// Two processes record new models while two others accept changed ones (#2543).
func TestFingerprintsSavedByOtherProcessesAreKept(t *testing.T) {
	const procs, rounds = 4, 25
	if testutil.Contend(t, procs, func() {
		var heads []provider.Head
		for i := range rounds {
			heads = append(heads, model(2, i, "old"), model(3, i, "old"))
		}
		if _, err := RecordHeads(heads); err != nil {
			t.Fatal(err)
		}
	}, func(who int) {
		for i := range rounds {
			h := []provider.Head{model(who, i, "new")}
			var err error
			if who < 2 {
				_, err = RecordHeads(h)
			} else {
				_, err = AcceptHead(h, h[0].ID)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}) {
		return
	}
	left := 0
	for _, rec := range loadBinaryStore(binaryStorePath()) {
		if rec.SHA256 == "new" {
			left++
		}
	}
	if left != procs*rounds {
		t.Errorf("%d of %d recorded or accepted fingerprints left", left, procs*rounds)
	}
}

func TestScoresRecordedByOtherProcessesAreKept(t *testing.T) {
	const procs, rounds = 4, 25
	if testutil.Contend(t, procs, nil, func(who int) {
		for i := range rounds {
			cov := Coverage{PercentCovered: float64(who*rounds + i)}
			if err := recordScore(DefaultScoreHistoryPath(), cov, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}) {
		return
	}
	if got := loadScoreHistory(DefaultScoreHistoryPath()); len(got) != procs*rounds {
		t.Errorf("%d of %d scores left", len(got), procs*rounds)
	}
}
