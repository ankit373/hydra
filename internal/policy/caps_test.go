// SPDX-License-Identifier: MIT

package policy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ankit373/hydra/registry"
)

// The deadline's wiring, deterministically. An end-to-end timeout needs a head
// slow enough to miss it, which means `sleep`, which is Unix-only and racy;
// this asserts the policy's number reaches a real deadline, which is the part
// that was missing entirely (#424), and now for `hyctl edit` too (#769).
func TestDeadline_AppliesMaxWallSeconds(t *testing.T) {
	t.Run("a declared limit becomes a deadline", func(t *testing.T) {
		ctx, cancel := FilePolicy{MaxWallSeconds: 30}.Deadline(context.Background())
		defer cancel()
		dl, ok := ctx.Deadline()
		if !ok {
			t.Fatal("no deadline was set, so max_wall_seconds bounds nothing")
		}
		if d := time.Until(dl); d > 30*time.Second || d < 29*time.Second {
			t.Errorf("deadline is %v out, want about 30s", d)
		}
	})

	// An absent cap must not become a zero one: a context that has already
	// expired would refuse every edit on a policy that declared no limit.
	for _, v := range []int{0, -1} {
		t.Run(fmt.Sprintf("no limit at %d", v), func(t *testing.T) {
			ctx, cancel := FilePolicy{MaxWallSeconds: v}.Deadline(context.Background())
			defer cancel()
			if _, ok := ctx.Deadline(); ok {
				t.Error("a deadline was set with no limit declared")
			}
			if err := ctx.Err(); err != nil {
				t.Errorf("ctx is already done: %v", err)
			}
		})
	}
}

func TestDiffExceeded_MeasuresTheChangeAgainstTheCap(t *testing.T) {
	cap30 := FilePolicy{DiffSizeCapPct: 30}

	for _, c := range []struct {
		name                   string
		fp                     FilePolicy
		added, removed, origLn int
		want                   bool
	}{
		{"under the cap", cap30, 10, 5, 100, false},
		{"exactly at the cap is allowed", cap30, 30, 0, 100, false},
		{"over the cap", cap30, 40, 0, 100, true},
		{"a rewrite of a large file", cap30, 600, 600, 1000, true},

		// A new file has no percent of itself changed to measure, so the cap
		// cannot apply: every creation is a 100% change by construction.
		{"a new file", cap30, 50, 0, 0, false},

		// 0 is "unlimited" in policy.yaml, not "refuse everything".
		{"no cap declared", FilePolicy{DiffSizeCapPct: 0}, 9999, 9999, 10, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			why, over := c.fp.DiffExceeded(c.added, c.removed, c.origLn)
			if over != c.want {
				t.Fatalf("DiffExceeded(%d, %d, %d) = %v, want %v",
					c.added, c.removed, c.origLn, over, c.want)
			}
			if over && why == "" {
				t.Error("a refusal with no reason: the caller prints this verbatim")
			}
			if !over && why != "" {
				t.Errorf("a reason %q was given for an edit that is allowed", why)
			}
		})
	}
}

func writePolicy(t *testing.T, body string) (home, path string) {
	t.Helper()
	home = t.TempDir()
	path = filepath.Join(home, "registry", "policy.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, path
}

// A typo used to swap the operator's limit for the defaults, which set none
// (#2356). Each of these must stop the caller and say where to look.
func TestForFile_ABrokenPolicyIsAnErrorNamingTheLine(t *testing.T) {
	for _, tc := range []struct{ name, body, line, reason string }{
		{"a tab for an indent", "defaults:\n  max_cost_usd: 0.5\n\tmax_retries: 1\n", "line 2", "tab character"},
		{"a list where a map belongs", "defaults:\n  - max_cost_usd: 0.5\n", "line 2", "cannot unmarshal"},
		{"a comma for a point", "version: \"1.0\"\ndefaults:\n  max_cost_usd: 0,5\n", "line 3", `max_cost_usd is "0,5", want a number`},
		{"a currency sign, in a rule", "rules:\n  - name: r\n    apply:\n      max_retries: 2\n      max_cost_usd: $0.50\n", "line 5", `max_cost_usd is "$0.50", want a number`},
		{"no value", "defaults:\n  max_wall_seconds:\n", "line 2", "max_wall_seconds"},
		{"not a number", "defaults:\n  max_cost_usd: .nan\n", "line 2", "max_cost_usd"},
		{"from a merge key", "rules:\n  - when: &x\n      max_cost_usd: 1$\ndefaults:\n  <<: *x\n", "line 5", "max_cost_usd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, path := writePolicy(t, tc.body)
			fp, err := ForFile(home, Spec{})
			if err == nil {
				t.Fatalf("no error; the caller would run with max_cost_usd %v", fp.MaxCostUSD)
			}
			for _, want := range []string{path, tc.line, tc.reason} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
		})
	}
}

// A misspelled key loaded without a word and set nothing, so a cost limit could
// be off with the file saying otherwise (#2478).
func TestForFile_AnUnknownKeyIsAnErrorNamingTheClosest(t *testing.T) {
	for _, tc := range []struct{ name, body, line, key, closest string }{
		{"in defaults", "defaults:\n  max_retries: 1\n  max_cost_used: 1\n", "line 3", "max_cost_used", "max_cost_usd"},
		{"in a rule", "rules:\n  - name: r\n    apply:\n      max_wall_second: 5\n", "line 4", "max_wall_second", "max_wall_seconds"},
		{"at the top level", "version: \"1.0\"\ndefault:\n  max_cost_usd: 1\n", "line 2", "default", "defaults"},
		{"in capitals", "Rules: []\n", "line 1", "Rules", "rules"},
		{"from a merge key", "rules:\n  - when: &x\n      max_cost_used: 1\ndefaults:\n  <<: *x\n", "line 5", "max_cost_used", "max_cost_usd"},
		{"when on a rule", "rules:\n  - name: r\n    whn:\n      enum_tier_lte: 2\n    apply:\n      max_cost_usd: 9\n", "line 3", "whn", "when"},
		{"apply on a rule", "rules:\n  - name: r\n    when:\n      always: true\n    aply:\n      max_cost_usd: 9\n", "line 5", "aply", "apply"},
		{"on a rule, from a merge key", "rules:\n  - when: &x\n      aply: 1\n  - name: r\n    <<: *x\n", "line 4", "aply", "apply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, path := writePolicy(t, tc.body)
			fp, err := ForFile(home, Spec{})
			if err == nil {
				t.Fatalf("no error; the caller would run with max_cost_usd %v", fp.MaxCostUSD)
			}
			for _, want := range []string{path, tc.line, fmt.Sprintf("unknown key %q", tc.key), fmt.Sprintf("%q", tc.closest)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %s", err, want)
				}
			}
		})
	}
}

// A rule may carry a note, in whatever shape it was written.
func TestForFile_ARuleMayHaveADescription(t *testing.T) {
	for _, note := range []string{"keep big files cheap", "[one, two]", ""} {
		home, _ := writePolicy(t, "rules:\n  - name: r\n    description: "+note+"\n    when:\n      enum_tier_lte: 2\n    apply:\n      max_cost_usd: 9\n")
		for tier, want := range map[int]float64{1: 9, 9: 0} {
			fp, err := ForFile(home, Spec{EnumTier: tier})
			if err != nil {
				t.Fatalf("description %q: %v", note, err)
			}
			if fp.MaxCostUSD != want {
				t.Errorf("description %q, tier %d: max_cost_usd %v, want %v", note, tier, fp.MaxCostUSD, want)
			}
		}
	}
}

// A `when` key naming no task field makes its rule match nothing (#848), and
// `hyctl security` names it. It is not a reason to stop.
func TestForFile_AnUnknownWhenKeyStillLoads(t *testing.T) {
	home, _ := writePolicy(t, "rules:\n  - name: r\n    when:\n      enum_teir_lte: 3\n    apply:\n      max_retries: 7\n")
	fp, err := ForFile(home, Spec{EnumTier: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(fp.MatchedRules) != 0 {
		t.Errorf("matched %v, want nothing", fp.MatchedRules)
	}
}

// The file as shipped, copied where an operator edits it, has to load and hold
// no condition that can never match.
func TestForFile_TheShippedPolicyHasNoUnknownKey(t *testing.T) {
	raw, err := registry.Read("", "policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := writePolicy(t, string(raw))
	eng, err := LoadFilePolicy(home)
	if err != nil {
		t.Fatal(err)
	}
	if eng.RuleCount() == 0 {
		t.Error("no rules were read, so nothing was checked")
	}
	if dead := eng.DeadConditions(); len(dead) > 0 {
		t.Errorf("conditions that can never match: %v", dead)
	}
}

// A directory in the file's place cannot be read on any platform.
func TestForFile_AnUnreadablePolicyIsAnError(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "registry", "policy.yaml")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ForFile(home, Spec{}); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("err = %v, want one naming %s", err, path)
	}
}

// Every way of writing a number that worked before still does.
func TestForFile_NumbersMayBeQuoted(t *testing.T) {
	home, _ := writePolicy(t, "defaults:\n  max_cost_usd: \"0.5\"\n  max_retries: 3\n  max_wall_seconds: 1e2\n")
	fp, err := ForFile(home, Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if fp.MaxCostUSD != 0.5 || fp.MaxRetries != 3 || fp.MaxWallSeconds != 100 {
		t.Errorf("got %v, %v, %v, want 0.5, 3, 100", fp.MaxCostUSD, fp.MaxRetries, fp.MaxWallSeconds)
	}
}

// No file of the operator's is the ordinary install: the built-in policy
// applies, and its own caps are set.
func TestForFile_AMissingPolicyUsesTheDefaults(t *testing.T) {
	for _, home := range []string{t.TempDir(), ""} {
		fp, err := ForFile(home, Spec{File: "/x/y.go", FileLines: 100})
		if err != nil {
			t.Fatal(err)
		}
		if fp.DiffSizeCapPct <= 0 || fp.MaxWallSeconds <= 0 {
			t.Errorf("home %q: diff cap %d, wall clock %d, want both set", home, fp.DiffSizeCapPct, fp.MaxWallSeconds)
		}
	}
}
