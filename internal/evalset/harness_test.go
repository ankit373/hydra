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
		"\u202eevil":                  "evil",
		strings.Repeat("a", 100): strings.Repeat("a", maxHarnessLen),
		"\x00\x01":               "",
		"":                       "",
	} {
		if got := CleanHarness(in); got != want {
			t.Errorf("CleanHarness(%q) = %q, want %q", in, got, want)
		}
	}
}
