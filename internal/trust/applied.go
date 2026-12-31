// SPDX-License-Identifier: MIT

package trust

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/config"
)

// applied records which ensemble runs have already had their ledger replayed
// into calibration. One ledger is one body of evidence however many verdicts
// later land on its span, so replaying it twice counts every vote twice.
type applied struct {
	SpanID string `json:"span_id"`
	TS     string `json:"ts"`
	// Outcome is what the verdict said; 0 on a row from before it was kept.
	Outcome Outcome `json:"outcome,omitempty"`
}

// AppliedPath is where replayed spans are recorded (~/.hydra/trust_applied.jsonl).
func AppliedPath() string {
	return filepath.Join(config.Dir(), "trust_applied.jsonl")
}

// IsApplied reports whether this span's ledger has already been replayed. A
// missing file means nothing has, which is the state of every install.
func IsApplied(path, spanID string) (bool, error) {
	if spanID == "" {
		return false, nil
	}
	spans, err := appliedOutcomes(path)
	_, ok := spans[spanID]
	return ok, err
}

// appliedOutcomes is every replayed span and its outcome. A missing file has none.
func appliedOutcomes(path string) (map[string]Outcome, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	out := map[string]Outcome{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var a applied
		if err := json.Unmarshal([]byte(line), &a); err != nil {
			continue
		}
		out[a.SpanID] = a.Outcome
	}
	return out, sc.Err()
}

// MarkApplied records that this span's ledger has been replayed, and the outcome.
func MarkApplied(path, spanID string, outcome Outcome) error {
	if spanID == "" {
		return fmt.Errorf("trust: cannot mark an empty span as applied")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := json.Marshal(applied{SpanID: spanID, TS: time.Now().UTC().Format(time.RFC3339), Outcome: outcome})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, string(raw))
	return err
}
