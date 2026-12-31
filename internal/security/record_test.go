// SPDX-License-Identifier: MIT

package security

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// files is every file under dir and what it holds.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		out[p] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuild_WritesNothing(t *testing.T) {
	s := testutil.NewSandbox(t)
	h := fakeHead(t, "claude", "v1")
	if err := ledger.Record(ledger.DefaultPath(), ledger.Event{Agent: "a", Tool: "claude", Decision: ledger.Allow}); err != nil {
		t.Fatal(err)
	}
	before := files(t, s.HydraHome)
	for range 3 {
		if _, err := Build([]provider.Head{h}); err != nil {
			t.Fatal(err)
		}
	}
	if after := files(t, s.HydraHome); !maps.Equal(before, after) {
		t.Errorf("looking at the report changed the state directory:\nbefore %v\nafter  %v", before, after)
	}
}

// idleHistory is what a view left open on a new install wrote before #2361.
func idleHistory(t *testing.T, days int) {
	t.Helper()
	writeRaw(t, DefaultScoreHistoryPath(), `{"ts":"`+time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)+
		`","percentCovered":40,"gaps":["LLM03","LLM04","LLM06","LLM07"],"edition":"2026"}`+"\n")
}

func TestBuild_UnusedInstallIsNeverOverdue(t *testing.T) {
	testutil.NewSandbox(t)
	idleHistory(t, 400)
	r, err := Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Posture.Verdict == VerdictActNow || r.Register.Breached != 0 {
		t.Errorf("verdict %q (%v), %d breached on an install nobody used", r.Posture.Verdict, r.Posture.Because, r.Register.Breached)
	}
}

// A gap that was already there starts its clock at the first event, not at install.
func TestBuild_GapClockStartsAtFirstUse(t *testing.T) {
	testutil.NewSandbox(t)
	idleHistory(t, 400)
	record := func(daysAgo int) {
		e := ledger.Event{Agent: "a", Tool: "h1", Decision: ledger.Allow, TS: time.Now().UTC().AddDate(0, 0, -daysAgo).Format(time.RFC3339)}
		if err := ledger.Record(ledger.DefaultPath(), e); err != nil {
			t.Fatal(err)
		}
	}
	record(40)
	record(1)
	r, err := Build(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Coverage.Categories {
		switch {
		case c.ID == "LLM03" && (c.Status != Gap || c.GapAgeDays != 40):
			t.Errorf("LLM03 = %+v, want a gap 40 days old, a real one", c)
		case c.ID != "LLM03" && c.Status == Gap:
			t.Errorf("%s = %+v, a feature nobody used is a gap", c.ID, c)
		}
	}
	if r.Posture.Verdict != VerdictActNow {
		t.Errorf("verdict = %q, a gap past its window on a used install must still alarm", r.Posture.Verdict)
	}
}
