// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeReport(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "r.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Shaped like a real single-package run: file_name is relative to the package.
const oneRun = `{"files":[
 {"file_name":"a.go","mutations":[
  {"id":"internal/a/a.go:F:CONDITIONALS_BOUNDARY#1","type":"CONDITIONALS_BOUNDARY","status":"LIVED","line":9,"column":4},
  {"id":"internal/a/a.go:F:ARITHMETIC_BASE#1","type":"ARITHMETIC_BASE","status":"KILLED","line":3,"column":2},
  {"id":"internal/a/a.go:F:ARITHMETIC_BASE#2","type":"ARITHMETIC_BASE","status":"KILLED","line":4,"column":2},
  {"id":"internal/a/a.go:F:ARITHMETIC_BASE#3","type":"ARITHMETIC_BASE","status":"KILLED","line":5,"column":2},
  {"id":"internal/a/a.go:G:CONDITIONALS_NEGATION#1","type":"CONDITIONALS_NEGATION","status":"LIVED","line":2,"column":7},
  {"id":"internal/a/a.go:G:CONDITIONALS_NEGATION#2","type":"CONDITIONALS_NEGATION","status":"NOT COVERED","line":20,"column":1},
  {"id":"internal/a/a.go:G:CONDITIONALS_NEGATION#3","type":"CONDITIONALS_NEGATION","status":"TIMED OUT","line":21,"column":1},
  {"id":"internal/a/a.go:G:CONDITIONALS_NEGATION#4","type":"CONDITIONALS_NEGATION","status":"NOT VIABLE","line":22,"column":1},
  {"id":"internal/a/a.go:G:CONDITIONALS_NEGATION#5","type":"CONDITIONALS_NEGATION","status":"SKIPPED","line":23,"column":1}
 ]}]}`

const otherRun = `{"files":[
 {"file_name":"cmd/b/main.go","mutations":[
  {"id":"cmd/b/main.go:main:INVERT_NEGATIVES#1","type":"INVERT_NEGATIVES","status":"KILLED","line":1,"column":1}
 ]}]}`

// SKIPPED (outside --diff) and NOT VIABLE are out of every Gremlins score, so out of ours.
func TestLoad_TakesPathFromIDAndDropsUnscored(t *testing.T) {
	ms, err := load(writeReport(t, oneRun))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 7 || ms[0].File != "internal/a/a.go" {
		t.Fatalf("got %d mutants, first file %q", len(ms), ms[0].File)
	}
}

func TestLoad_FallsBackToFileNameWithoutID(t *testing.T) {
	ms, err := load(writeReport(t, `{"files":[{"file_name":"x/y.go","mutations":[{"type":"T","status":"KILLED"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if ms[0].File != "x/y.go" {
		t.Fatalf("file = %q", ms[0].File)
	}
}

func TestLoad_RejectsBadJSON(t *testing.T) {
	if _, err := load(writeReport(t, "{")); err == nil {
		t.Fatal("want an error for truncated JSON")
	}
}

func TestRender_ScoresPerPackageAndTotal(t *testing.T) {
	a, _ := load(writeReport(t, oneRun))
	b, _ := load(writeReport(t, otherRun))
	var out strings.Builder
	render(&out, "T", append(a, b...))
	got := out.String()

	for _, want := range []string{
		"| internal/a | 3 | 2 | 1 | 1 | 60.0% | 83.3% |",
		"| cmd/b | 1 | 0 | 0 | 0 | 100.0% | 100.0% |",
		"| **Total** | 4 | 2 | 1 | 1 | 66.7% | 85.7% |",
		"### Surviving mutants (2)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Survivors first among packages, and in source order within a file.
	if strings.Index(got, "| internal/a |") > strings.Index(got, "| cmd/b |") {
		t.Error("package with survivors should come first")
	}
	if strings.Index(got, "a.go:2:7") > strings.Index(got, "a.go:9:4") {
		t.Error("survivors should be in line order")
	}
}

func TestRender_NoMutants(t *testing.T) {
	var out strings.Builder
	render(&out, "T", nil)
	if !strings.Contains(out.String(), "No mutants in scope.") {
		t.Fatal(out.String())
	}
}

func TestRender_NothingReachedIsNotAPercent(t *testing.T) {
	var out strings.Builder
	render(&out, "T", []mutant{{File: "p/x.go", Status: "TIMED OUT"}})
	if !strings.Contains(out.String(), "| p | 0 | 0 | 0 | 1 | n/a | n/a |") {
		t.Fatal(out.String())
	}
}

func TestRender_CapsTheSurvivorList(t *testing.T) {
	ms := make([]mutant, maxLived+5)
	for i := range ms {
		ms[i] = mutant{ID: fmt.Sprint(i), File: "p/x.go", Status: "LIVED", Line: i}
	}
	var out strings.Builder
	render(&out, "T", ms)
	got := out.String()
	if n := strings.Count(got, "| p/x.go:"); n != maxLived {
		t.Fatalf("listed %d survivors, want %d", n, maxLived)
	}
	if !strings.Contains(got, fmt.Sprintf("Showing %d of %d", maxLived, maxLived+5)) {
		t.Fatal("cap not reported")
	}
}
