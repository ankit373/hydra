// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/evalset"
)

// addHarnessRows files n examples for one head, harness and edit format on code.go,
// the first passed of them passing.
func addHarnessRows(t *testing.T, head, harness, format string, n, passed int) {
	t.Helper()
	for i := range n {
		e := evalset.Example{Domain: "code.go", Source: "oracle:test", Head: head, Harness: harness, EditFormat: format,
			Candidate: fmt.Sprintf("package a // %s %s %d", head, harness, i), Passed: i < passed}
		if _, err := evalset.Add(evalset.DefaultPath(), e); err != nil {
			t.Fatal(err)
		}
	}
}

// One model through two harnesses is two rows, each with n, pass rate and its lower bound (#1896).
func TestEvalStats_ByHarness(t *testing.T) {
	cliSandbox(t)
	addHarnessRows(t, "claude-sonnet", "claude", evalset.EditFormatWhole, 12, 10)
	addHarnessRows(t, "claude-sonnet", "opencode", "", 10, 6)

	out, _, err := run(t, "eval", "stats", "--by", "harness")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"MODEL", "HARNESS", "EDIT FORMAT", "KIND", "N", "PASSED", "PASS RATE", "95% LOWER"},
		{"claude-sonnet", "claude", "whole", "code.go", "12", "10", "83.3%", "55.2%"},
		{"claude-sonnet", "opencode", "-", "code.go", "10", "6", "60.0%", "31.3%"},
	} {
		if !hasRow(out, want) {
			t.Errorf("no row %v in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "thin") {
		t.Errorf("a row of 10 or more is marked thin:\n%s", out)
	}

	out, _, err = run(t, "eval", "stats", "--by", "harness", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []evalset.HarnessStat
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 2 {
		t.Fatalf("--json = %v rows, %v:\n%s", len(rows), err, out)
	}
	if r := rows[1]; r.Harness != "opencode" || r.N != 10 || r.Passed != 6 || r.Lower95 < 0.312 || r.Lower95 > 0.313 {
		t.Errorf("opencode row = %+v", r)
	}

	if _, _, err := run(t, "eval", "stats", "--by", "head"); err == nil {
		t.Error("--by head was accepted")
	}
}

// A row under ten answers is still listed, marked thin; an old row with no harness reads as direct.
func TestEvalStats_ByHarnessMarksThinRows(t *testing.T) {
	cliSandbox(t)
	addHarnessRows(t, "claude-sonnet", "claude", "", 10, 9)
	addHarnessRows(t, "claude-sonnet", "", "", 3, 2)

	out, _, err := run(t, "eval", "stats", "--by", "harness")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRow(out, []string{"claude-sonnet", "direct", "-", "code.go", "3", "2", "66.7%", "20.8%", "thin"}) {
		t.Errorf("the 3-answer row is not listed as thin:\n%s", out)
	}
	if !hasRow(out, []string{"claude-sonnet", "claude", "-", "code.go", "10", "9", "90.0%", "59.6%"}) || strings.Count(out, "thin\n") != 1 {
		t.Errorf("the 10-answer row is missing or marked thin:\n%s", out)
	}

	out, _, err = run(t, "eval", "stats", "--by", "harness", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []evalset.HarnessStat
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Thin != (r.N < evalset.ThinBelow) {
			t.Errorf("row %+v: thin = %v", r, r.Thin)
		}
	}
}

// hasRow is whether some line of out holds exactly these whitespace-separated cells.
func hasRow(out string, cells []string) bool {
	want := strings.Join(cells, " ")
	for _, line := range strings.Split(out, "\n") {
		if strings.Join(strings.Fields(line), " ") == want {
			return true
		}
	}
	return false
}
