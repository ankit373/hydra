// SPDX-License-Identifier: MIT

//go:build !windows

package parallel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

// A validator killed mid-run exits non-zero exactly like a validator that
// rejected the edit. Reporting the first as the second tells the operator the
// model wrote bad code when the run was simply interrupted, the same
// distinction the dispatch above it already draws for a deadline (#424).
func TestEdit_CancelledValidatorIsNotAValidationFailure(t *testing.T) {
	repo := editSandbox(t, marked("package main\n\nfunc main() {}\n", "package main\n\nfunc main() {}\n"))
	tmpl, fifo := testutil.HangingValidator(t)
	writeWorkspaceYAML(t, repo, tmpl)
	stalled := testutil.HeadAnswered(t, "cody")

	file := filepath.Join(repo, "a.go")
	original := "package main\n\nfunc main() {}\n"
	if err := os.WriteFile(file, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	// The fifo is the synchronisation point: the validator blocks handing over
	// its child's pid until the test reads it, however long the head took.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan batchOutcome, 1)
	go func() {
		results, _ := Run(ctx, []Task{{Label: "cancel", Enum: "MODERATE", File: file, Prompt: "x"}}, Options{})
		done <- results
	}()

	helper := testutil.AwaitValidator(t, fifo, done, stalled)
	cancel()

	var results batchOutcome
	select {
	case results = <-done:
	case <-time.After(testutil.CancelBudget):
		_ = syscall.Kill(helper, syscall.SIGKILL)
		const why = "the kill never reached the validator's process group"
		t.Fatalf("the batch did not return within %v of cancellation: %s", testutil.CancelBudget, why)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	var got EditResult
	if err := json.Unmarshal(results[0].raw, &got); err != nil {
		t.Fatalf("result is not an EditResult: %v\n%s", err, results[0].raw)
	}

	if got.Error == "validation_failed" {
		t.Fatalf("a cancelled validator was reported as a rejected edit: %+v", got)
	}
	if !strings.Contains(got.Error, "validator_cancelled") {
		t.Fatalf("Error = %q, want it to name the cancellation", got.Error)
	}
	if !got.RolledBack {
		t.Error("RolledBack = false; an unvalidated edit was left on disk")
	}
	if raw, _ := os.ReadFile(file); string(raw) != original {
		t.Errorf("the file was left in its unvalidated state: %q", raw)
	}
	if !testutil.ProcessGone(helper, 5*time.Second) {
		_ = syscall.Kill(helper, syscall.SIGKILL) // never leak it past the test
		t.Errorf("helper %d outlived the validator that spawned it", helper)
	}
}

// batchOutcome prints each result's JSON, which is what names why a batch ended.
type batchOutcome []Result

func (b batchOutcome) String() string {
	parts := make([]string, len(b))
	for i, r := range b {
		parts[i] = string(r.raw)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
