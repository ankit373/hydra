// SPDX-License-Identifier: MIT

package security

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

func TestScoreHistory_FirstRunHasNoTrend(t *testing.T) {
	s := testutil.NewSandbox(t)
	path := filepath.Join(s.HydraHome, "security_score.jsonl")

	prior := loadScoreHistory(path)
	if len(prior) != 0 {
		t.Fatalf("a fresh sandbox already has history: %+v", prior)
	}
	trend := buildTrend(prior, Coverage{PercentCovered: 50})
	if trend.Available {
		t.Error("Trend.Available = true on the very first run, want false")
	}
}

func TestScoreHistory_RoundTripsAndComputesADelta(t *testing.T) {
	s := testutil.NewSandbox(t)
	path := filepath.Join(s.HydraHome, "security_score.jsonl")

	if err := recordScore(path, Coverage{PercentCovered: 25, Applicable: 8, Covered: 2,
		Categories: []Category{{ID: "LLM03", Status: Gap}}}, time.Now()); err != nil {
		t.Fatal(err)
	}

	prior := loadScoreHistory(path)
	if len(prior) != 1 || prior[0].PercentCovered != 25 {
		t.Fatalf("loadScoreHistory = %+v, want one entry at 25%%", prior)
	}

	trend := buildTrend(prior, Coverage{PercentCovered: 75})
	if !trend.Available {
		t.Fatal("Trend.Available = false with prior history present")
	}
	if trend.DeltaPct != 50 {
		t.Errorf("DeltaPct = %v, want 50 (75 - 25)", trend.DeltaPct)
	}
	if trend.FirstPct != 25 {
		t.Errorf("FirstPct = %v, want 25", trend.FirstPct)
	}
}

// A corrupt history file must degrade to "no trend", never fail the report.
func TestScoreHistory_UnparseableLinesAreSkippedNotFatal(t *testing.T) {
	s := testutil.NewSandbox(t)
	path := filepath.Join(s.HydraHome, "security_score.jsonl")
	writeRaw(t, path, "not json\n{\"ts\":\"2026-01-01T00:00:00Z\",\"percentCovered\":40}\n")

	got := loadScoreHistory(path)
	if len(got) != 1 || got[0].PercentCovered != 40 {
		t.Errorf("loadScoreHistory = %+v, want the one valid line", got)
	}
}

func TestToHistoryPoints_StripsToTSAndPercent(t *testing.T) {
	entries := []scoreEntry{
		{TS: "2026-01-01T00:00:00Z", PercentCovered: 25, Applicable: 8, Covered: 2, Gaps: []string{"LLM03"}},
	}
	got := toHistoryPoints(entries)
	if len(got) != 1 || got[0].TS != "2026-01-01T00:00:00Z" || got[0].PercentCovered != 25 {
		t.Errorf("toHistoryPoints = %+v, want one point stripped to TS/PercentCovered", got)
	}
}

// The desktop view used to add a row every five seconds. The rows that say
// nothing new go, and every change keeps its first and last date.
func TestRecordScore_FoldsRepeatsAndKeepsEveryChange(t *testing.T) {
	s := testutil.NewSandbox(t)
	path := filepath.Join(s.HydraHome, "security_score.jsonl")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	raw := ""
	for i, pct := range []string{"40", "40", "40", "40", "50", "40", "40"} {
		raw += `{"ts":"` + start.Add(time.Duration(i)*time.Hour).Format(time.RFC3339) + `","percentCovered":` + pct + `,"gaps":["LLM03"],"edition":"2026"}` + "\n"
	}
	writeRaw(t, path, raw)
	if err := recordScore(path, Coverage{PercentCovered: 40, Categories: []Category{{ID: "LLM03", Status: Gap}}}, start.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var hours []int
	for _, e := range loadScoreHistory(path) {
		ts, err := time.Parse(time.RFC3339, e.TS)
		if err != nil {
			t.Fatal(err)
		}
		hours = append(hours, int(ts.Sub(start).Hours()))
	}
	if want := []int{0, 3, 4, 5, 7}; !slices.Equal(hours, want) {
		t.Errorf("rows kept at hours %v, want %v", hours, want)
	}
	left, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp"))
	if err != nil || len(left) != 0 {
		t.Errorf("temporary files left: %v, %v", left, err)
	}
}

func writeRaw(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
