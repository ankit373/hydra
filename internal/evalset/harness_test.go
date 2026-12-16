// SPDX-License-Identifier: MIT

package evalset

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExample_HarnessRoundTrips(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	e := ex("code.go", "package main", true)
	e.Harness, e.EditFormat = "codex", EditFormatWhole
	if _, err := Add(p, e); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d examples, err=%v", len(got), err)
	}
	if got[0].Harness != "codex" || got[0].EditFormat != EditFormatWhole {
		t.Errorf("harness %q, edit format %q, want codex and whole", got[0].Harness, got[0].EditFormat)
	}
}

// The fixture was written by Add on main before #1893. It must load as before,
// read as direct with no edit format, and still dedup against new writes.
func TestExample_OldRowReadsAsDirect(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "examples-before-1893.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "harness") {
		t.Fatal("the fixture must predate the harness field")
	}
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d examples, err=%v; want both old rows", len(got), err)
	}
	for _, e := range got {
		if e.Harness != HarnessDirect || e.EditFormat != "" {
			t.Errorf("%s: harness %q, edit format %q, want direct and empty", e.Head, e.Harness, e.EditFormat)
		}
	}
	if got[0].Head != "cody" || got[0].Enum != "MODERATE" || !got[0].Passed || got[1].Detail == "" {
		t.Errorf("old fields changed on load: %+v", got)
	}
	again := Example{Task: got[0].Task, Domain: got[0].Domain, Source: got[0].Source, Candidate: got[0].Candidate, Harness: "codex"}
	if added, err := Add(p, again); err != nil || added {
		t.Errorf("re-adding an old row's task and candidate wrote %v (err %v); dedup must still see it", added, err)
	}
}

func TestCleanHarness(t *testing.T) {
	for in, want := range map[string]string{
		"Claude Code":            "claude-code",
		" opencode ":             "opencode",
		"aider\x1b[2J\r\n":       "aider2j",
		"head@harness/1.0":       "headharness1.0",
		"\u202eevil":             "evil",
		strings.Repeat("a", 100): strings.Repeat("a", maxHarnessLen),
		"\x00\x01":               "",
		"":                       "",
	} {
		if got := CleanHarness(in); got != want {
			t.Errorf("CleanHarness(%q) = %q, want %q", in, got, want)
		}
	}
}

// One head through two harnesses is two cells; a row with no harness is direct (#1896).
func TestHarnessStats_GroupsByHeadHarnessFormatAndKind(t *testing.T) {
	ex := []Example{
		{Head: "m", Harness: "opencode", Domain: "code.go", Passed: true},
		{Head: "m", Harness: "claude", EditFormat: EditFormatWhole, Domain: "code.go", Passed: true},
		{Head: "m", Harness: "claude", EditFormat: EditFormatWhole, Domain: "code.go"},
		{Head: "m", Domain: "code.go", Passed: true},
		{Domain: "summary"},
	}
	got := HarnessStats(ex)
	want := []struct {
		head, harness, format, kind string
		n, passed                   int
	}{
		{"(none)", HarnessDirect, "", "summary", 1, 0},
		{"m", "claude", EditFormatWhole, "code.go", 2, 1},
		{"m", HarnessDirect, "", "code.go", 1, 1},
		{"m", "opencode", "", "code.go", 1, 1},
	}
	if len(got) != len(want) {
		t.Fatalf("%d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Head != w.head || g.Harness != w.harness || g.EditFormat != w.format || g.Kind != w.kind ||
			g.N != w.n || g.Passed != w.passed || !g.Thin {
			t.Errorf("row %d = %+v, want %+v", i, g, w)
		}
	}
	if r := got[1]; r.PassRate != 0.5 || r.Lower95 < 0.094 || r.Lower95 > 0.095 {
		t.Errorf("1 of 2: rate %v, lower %v; want 0.5 and Wilson 0.0945", r.PassRate, r.Lower95)
	}
}
