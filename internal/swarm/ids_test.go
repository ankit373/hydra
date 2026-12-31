// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/cost"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
)

// With no ids passed, a swarm's cost rows and its run log still name one run.
func TestRun_WithNoIDsEveryLogAgreesOnOne(t *testing.T) {
	s := swarmSandbox(t)
	t.Setenv(runid.EnvRunID, "")
	t.Setenv(runid.EnvTaskID, "")
	sw := newSwarm(t, swarmHead(t, s, "a", 90, "one"), swarmHead(t, s, "b", 80, "two"))
	if _, err := sw.Run(context.Background(), "q", Options{Mode: ModeAll}); err != nil {
		t.Fatal(err)
	}
	rows, err := cost.LoadRows(filepath.Join(config.Dir(), "logs", "cost.jsonl"))
	if err != nil || len(rows) != 2 {
		t.Fatalf("%d cost rows, err %v; want 2", len(rows), err)
	}
	if rows[0].RunID == "" || rows[1].RunID != rows[0].RunID || rows[1].TaskID != rows[0].TaskID {
		t.Fatalf("rows name runs %q and %q, tasks %q and %q; want one of each",
			rows[0].RunID, rows[1].RunID, rows[0].TaskID, rows[1].TaskID)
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
}

// Judging is paid for, so it has to be found from the run it was paid for.
func TestJudgeOptions_NameTheRunJudged(t *testing.T) {
	got := judgeOptions(Options{RunID: "run-1", TaskID: "task-1"}, "1", "s")
	if got.RunID != "run-1" {
		t.Errorf("RunID = %q, want the run it judges", got.RunID)
	}
	// Its own task: the answer to "which is better" is not an answer to the request.
	if got.TaskID == "task-1" {
		t.Error("the judge shares the request's task, so its verdict reads as an attempt at it")
	}
}
