// SPDX-License-Identifier: MIT

package trust

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// A store written before #1512 files Go work under the bare "go". It has to
// count toward code.go, in one cell, or every install loses its record.
func TestDomainAlias_MergesOldExtensionCell(t *testing.T) {
	path := filepath.Join(t.TempDir(), "calibration.jsonl")
	old := fmt.Sprintf(`{"ts":"2026-11-01T00:00:00Z","source":"h","domain":"go","said_correct":true,"outcome":%d}`+"\n", int(OutcomeCorrect))
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cal, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cal.Update("h", DomainForFile("main.go"), true, OutcomeCorrect); err != nil {
		t.Fatal(err)
	}
	var cells []Stat
	for _, s := range cal.Report() {
		if s.Source == "h" {
			cells = append(cells, s)
		}
	}
	if len(cells) != 1 || cells[0].Domain != "code.go" || cells[0].N != 2 {
		t.Fatalf("cells = %+v, want one code.go cell holding both rows", cells)
	}
	if c, n := cal.CommitmentsIn("h", "go"); c != 2 || n != 2 {
		t.Errorf("CommitmentsIn(h, go) = %d/%d, want the merged 2/2", c, n)
	}
}

func TestDomain_OnlyExtensionsBecomeCode(t *testing.T) {
	for in, want := range map[string]string{
		"go": "code.go", "py": "code.py", "code.go": "code.go",
		"default": "default", "": "default", "billing": "billing",
		"summary.general": "summary.general", "bench": "bench",
	} {
		if got := Domain(in); got != want {
			t.Errorf("Domain(%q) = %q, want %q", in, got, want)
		}
	}
}
