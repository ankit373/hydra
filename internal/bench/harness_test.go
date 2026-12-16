// SPDX-License-Identifier: MIT

package bench

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/evalset"
)

// Every arm a config builds is direct with no edit format, and run.json says so (#1897).
func TestArmConfig_HarnessInRunJSON(t *testing.T) {
	c, err := ReadConfig(writeConfig(t, testConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfgs, err := c.ArmConfigs()
	if err != nil {
		t.Fatal(err)
	}
	for name, ac := range cfgs {
		if ac.Harness != evalset.HarnessDirect || ac.EditFormat != "" {
			t.Errorf("arm %s: harness %q, edit format %q; want direct and none", name, ac.Harness, ac.EditFormat)
		}
	}

	r := testRunner(t, 4, newFakeExec(), "frontier", "cheapest")
	r.Run.Arms = map[string]ArmConfig{"frontier": cfgs["frontier"], "cheapest": cfgs["cheapest"]}
	o, err := r.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(o.Dir, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Arms map[string]map[string]any `json:"arms"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for name, arm := range raw.Arms {
		if arm["harness"] != evalset.HarnessDirect {
			t.Errorf("run.json arm %s harness = %v, want direct", name, arm["harness"])
		}
		if _, ok := arm["edit_format"]; ok {
			t.Errorf("run.json arm %s has an edit format: %v", name, arm["edit_format"])
		}
	}
}

// A run started before arms named a harness resumes under the same id, and reads as direct.
func TestArmConfig_RunWithoutHarnessResumes(t *testing.T) {
	old := testRunner(t, 4, newFakeExec(), "frontier")
	old.Run.Arms["frontier"] = ArmConfig{Kind: KindDirect, Models: testArmSpecs["frontier"]}
	first, err := old.Execute(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(first.Dir, "run.json"))
	if strings.Contains(string(b), `"harness":`) {
		t.Fatalf("an old-style arm wrote a harness:\n%s", b)
	}

	now := *old
	now.Run.Arms = map[string]ArmConfig{"frontier": {Kind: KindDirect, Models: testArmSpecs["frontier"],
		Harness: evalset.HarnessDirect}}
	again, err := now.Execute(context.Background())
	if err != nil || again.RunID != first.RunID || again.Written != 0 {
		t.Fatalf("resume = %+v, %v; want %s with nothing new", again, err, first.RunID)
	}
	var run Run
	if err := readJSON(filepath.Join(first.Dir, "run.json"), &run); err != nil {
		t.Fatal(err)
	}
	if got := run.Arms["frontier"].HarnessName(); got != evalset.HarnessDirect {
		t.Fatalf("old arm reads as %q, want direct", got)
	}
}

// The column is there only when some arm is not direct or names an edit format.
func TestTable_HarnessColumnOnlyWhenNeeded(t *testing.T) {
	direct := tableSummary("full", "y")
	direct.Breadcrumb.Arms = map[string]ArmConfig{
		Frontier:    {Kind: KindDirect, Harness: evalset.HarnessDirect},
		"cheapest":  {Kind: KindDirect}, // a run.json from before arms named one
		"static-fb": {Kind: KindDirect, Harness: evalset.HarnessDirect},
	}
	if got := Table([]Summary{direct}); strings.Contains(got, "Harness") {
		t.Fatalf("all-direct table has a harness column:\n%s", got)
	}

	mixed := tableSummary("full", "y")
	mixed.Breadcrumb.Arms = map[string]ArmConfig{
		Frontier:    {Kind: KindDirect, Harness: evalset.HarnessDirect},
		"cheapest":  {Kind: KindDirect, Harness: "opencode", EditFormat: "diff"},
		"static-fb": {Kind: KindDirect},
	}
	got := Table([]Summary{direct, mixed})
	for _, want := range []string{
		"| Suite | Arm | Harness | n |",
		"| banking77 | frontier | direct | 1500 |",
		"| banking77 | cheapest | opencode, diff edits | 1500 |",
		"| banking77 | static-fb | direct | 1500 |",
		"| banking77 | " + OracleArm + " | — | 1500 |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("table is missing %q:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "| banking77 |") && strings.Count(line, "|") != 10 {
			t.Errorf("row has the wrong number of cells: %s", line)
		}
	}

	format := tableSummary("full", "y")
	format.Breadcrumb.Arms = map[string]ArmConfig{Frontier: {Kind: KindDirect, EditFormat: evalset.EditFormatWhole}}
	if got := Table([]Summary{format}); !strings.Contains(got, "| banking77 | frontier | direct, whole edits |") {
		t.Fatalf("a direct arm with an edit format shows no column:\n%s", got)
	}
}
