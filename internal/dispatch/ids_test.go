// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/cost"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/testutil"
)

// A caller that passes no ids still gets one id per dispatch, so its cost row
// leads to its run and its ledger entry does too.
func TestDispatch_WithNoIDsEveryLogAgreesOnOne(t *testing.T) {
	testutil.NewSandbox(t)
	t.Setenv(runid.EnvRunID, "")
	t.Setenv(runid.EnvTaskID, "")
	head, _ := recordingHead(t, "h1", "done")
	if _, err := liveDispatcher(head).Dispatch(context.Background(), "summarise the minutes", Options{}); err != nil {
		t.Fatal(err)
	}

	rows, err := cost.LoadRows(filepath.Join(config.Dir(), "logs", "cost.jsonl"))
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d cost rows, err %v; want 1", len(rows), err)
	}
	events, err := runlog.Load(rows[0].RunID)
	if err != nil || len(events) == 0 {
		t.Fatalf("the cost row's run %q has %d events, err %v", rows[0].RunID, len(events), err)
	}
	for _, e := range events {
		if e.TaskID != rows[0].TaskID {
			t.Errorf("%s event is on task %q, the cost row on %q", e.Kind, e.TaskID, rows[0].TaskID)
		}
	}
	ledgered, err := ledger.Load(ledger.DefaultPath())
	if err != nil || len(ledgered) == 0 || ledgered[0].Provenance == nil || ledgered[0].Provenance.RunID != rows[0].RunID {
		t.Errorf("the ledger entry does not name run %q: %+v, %v", rows[0].RunID, ledgered, err)
	}
}
