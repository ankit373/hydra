// SPDX-License-Identifier: MIT

package api

import (
	"errors"
	"testing"

	"github.com/ankit373/hydra/internal/runlog"
)

// A run ID from the view must not reach a path outside the runs directory
// (#2312). The planted log sits one level up, where "../planted" points.
func TestRunIDOutsideTheRunsDirIsRefused(t *testing.T) {
	sandbox(t)
	if err := runlog.New("../planted").Append(runlog.Event{Kind: runlog.KindRunStarted, Detail: "planted"}); err != nil {
		t.Fatal(err)
	}
	a := New()

	s, err := a.GetSession("../planted")
	if err != nil {
		t.Fatal(err)
	}
	if s.Found || s.Error == "" {
		t.Errorf("GetSession(../planted) = Found %v, Error %q; want refused", s.Found, s.Error)
	}
	if _, err := a.GetEdits("../planted"); !errors.Is(err, errInvalidRunID) {
		t.Errorf("GetEdits(../planted) err = %v, want errInvalidRunID", err)
	}
	if d, _ := a.GetDiff("../planted", "r1", "a.go"); d.Reason != errInvalidRunID.Error() {
		t.Errorf("GetDiff(../planted) reason = %q, want the invalid run id refusal", d.Reason)
	}
}
