// SPDX-License-Identifier: MIT

package entity

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/testutil"
)

func TestReportsSavedByOtherProcessesAreKept(t *testing.T) {
	const procs, rounds = 4, 25
	path := func() string { return filepath.Join(config.Dir(), "ner.json") }
	if testutil.Contend(t, procs, nil, func(who int) {
		for i := range rounds {
			if err := SaveReport(path(), fmt.Sprintf("%d-%d", who, i), Report{}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}) {
		return
	}
	if got, err := LoadReports(path()); err != nil || len(got) != procs*rounds {
		t.Errorf("%d of %d reports left, err=%v", len(got), procs*rounds, err)
	}
}
