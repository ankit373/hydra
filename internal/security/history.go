// SPDX-License-Identifier: MIT

package security

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/config"
)

// LLMEdition is the OWASP LLM Top-10 edition the category IDs in this build
// mean. Only LLM01 and LLM02 are stable across editions, so a bare "LLM06"
// names Excessive Agency in 2025 and something else in 2026. Bumping this is
// what makes gap age restart instead of silently re-dating a different
// category's history (#748).
const LLMEdition = "2026"

// scoreEntry is one line of ~/.hydra/security_score.jsonl, the coverage one
// `hyctl security record` saw.
type scoreEntry struct {
	TS             string   `json:"ts"`
	PercentCovered float64  `json:"percentCovered"`
	Applicable     int      `json:"applicable"`
	Covered        int      `json:"covered"`
	Gaps           []string `json:"gaps"`

	// Edition qualifies Gaps. Absent means 2025: every row written before
	// this field existed was scored against that ordering.
	Edition string `json:"edition,omitempty"`
}

// edition is Edition with the pre-field default applied, so a caller never
// has to remember which absence means what.
func (e scoreEntry) edition() string {
	if e.Edition == "" {
		return "2025"
	}
	return e.Edition
}

// Trend compares the current run's coverage against the very first recorded
// run, "since you started tracking" rather than an arbitrary lookback
// window, so it needs no calendar-boundary logic and is never misleading
// about how far apart the two points actually are.
type Trend struct {
	Available bool    `json:"available"`
	DeltaPct  float64 `json:"deltaPct"`
	FirstPct  float64 `json:"firstPct"`
	FirstTS   string  `json:"firstTs"`
}

// HistoryPoint is one persisted coverage snapshot, exposed raw so a chart can
// show the real series instead of the single collapsed delta Trend reports.
type HistoryPoint struct {
	TS             string  `json:"ts"`
	PercentCovered float64 `json:"percentCovered"`
}

// toHistoryPoints strips scoreEntry down to what a chart needs.
func toHistoryPoints(entries []scoreEntry) []HistoryPoint {
	out := make([]HistoryPoint, 0, len(entries))
	for _, e := range entries {
		out = append(out, HistoryPoint{TS: e.TS, PercentCovered: e.PercentCovered})
	}
	return out
}

// DefaultScoreHistoryPath is where the coverage trend is persisted.
func DefaultScoreHistoryPath() string {
	return filepath.Join(config.Dir(), "security_score.jsonl")
}

// loadScoreHistory reads all entries; a missing file yields none.
// Unparseable lines are skipped, a corrupt trend log must never fail
// `hyctl security` itself.
func loadScoreHistory(path string) []scoreEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []scoreEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e scoreEntry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		out = append(out, e)
	}
	return foldRepeats(out)
}

// recordScore adds this run's coverage to the history. Repeats of one score
// are kept as their first and last row, which loses no change and no date.
func recordScore(path string, cov Coverage, now time.Time) error {
	gaps := make([]string, 0)
	for _, c := range cov.Categories {
		if c.Status == Gap {
			gaps = append(gaps, c.ID)
		}
	}
	rows := append(loadScoreHistory(path), scoreEntry{
		TS:             now.UTC().Format(time.RFC3339),
		PercentCovered: cov.PercentCovered,
		Applicable:     cov.Applicable,
		Covered:        cov.Covered,
		Gaps:           gaps,
		Edition:        LLMEdition,
	})
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, r := range foldRepeats(rows) {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return writeState(path, buf.Bytes())
}

// foldRepeats keeps the first and last row of each run that differs only in time.
func foldRepeats(rows []scoreEntry) []scoreEntry {
	same := func(a, b scoreEntry) bool {
		return a.PercentCovered == b.PercentCovered && a.Applicable == b.Applicable && a.Covered == b.Covered &&
			a.edition() == b.edition() && slices.Equal(a.Gaps, b.Gaps)
	}
	var out []scoreEntry
	for _, r := range rows {
		if n := len(out); n > 1 && same(out[n-2], out[n-1]) && same(out[n-1], r) {
			out[n-1] = r
			continue
		}
		out = append(out, r)
	}
	return out
}

// writeState replaces a state file in one step, so a reader never sees half of it.
func writeState(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// buildTrend compares cov against the earliest entry read *before* this run
// is saved, or the "first" run would compare against itself.
func buildTrend(prior []scoreEntry, cov Coverage) Trend {
	if len(prior) == 0 {
		return Trend{}
	}
	first := prior[0]
	return Trend{
		Available: true,
		DeltaPct:  cov.PercentCovered - first.PercentCovered,
		FirstPct:  first.PercentCovered,
		FirstTS:   first.TS,
	}
}
