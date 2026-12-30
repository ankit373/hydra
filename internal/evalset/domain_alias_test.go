// SPDX-License-Identifier: MIT

package evalset

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A corpus row filed under "go" before #1512 and a new code.go row are one
// kind of work in every stat, and re-adding the old row does not duplicate it.
func TestEvalStats_CountsOldAndNewCodeKeysTogether(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	old := ex("go", "package old", true)
	old.V = SchemaVersion
	old.CandidateHash = Hash(old.Candidate)
	old.TaskHash = taskHashFallback("go", old.Source)
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(p, ex("code.go", "package new", false)); err != nil {
		t.Fatal(err)
	}
	if added, err := Add(p, ex("code.go", "package old", true)); err != nil || added {
		t.Fatalf("re-adding the old row: added=%v err=%v, want a duplicate", added, err)
	}
	all, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	stats := Stats(all)
	if len(stats) != 1 || stats[0].Domain != "code.go" || stats[0].Total != 2 || stats[0].Passed != 1 {
		t.Fatalf("Stats = %+v, want one code.go row with 2 examples, 1 passed", stats)
	}
}
