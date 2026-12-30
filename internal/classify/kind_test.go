// SPDX-License-Identifier: MIT

package classify

import (
	"testing"

	"github.com/ankit373/hydra/internal/trust"
)

const fence = "```"

var kindTable = map[string][]string{
	"code": {
		"Apply this patch\n" + fence + "diff\n--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n" + fence,
		"Fix the nil check in internal/dispatch/dispatch.go",
		"Make this faster\n" + fence + "python\nfor i in range(10): pass\n" + fence,
		"Add a test for parse_args in cli.py",
	},
	"translation": {
		"Translate this paragraph into French: the meeting moved to Tuesday.",
		"Please translate the release note to German.",
		"translate 'good morning' to Japanese",
	},
	"extraction": {
		"Extract every invoice number and total from this email.",
		"Pull out the product and the complaint from each ticket.",
		"Return the sender, date and amount as JSON.",
		"Fields: name, phone, city. One row per person in the letter below.",
	},
	"classification": {
		"Classify this ticket as billing, bug or feature request.",
		"Which category does this expense belong to?",
		"Label each review. Labels: positive, negative, mixed",
	},
	"summary": {
		"Summarise the meeting notes below for the team.",
		"tl;dr of this thread please",
		"Give me a summary of the quarterly report.",
		"Cut this down, in 50 words\n" + fence + "\nlong text here\n" + fence,
	},
	"writing": {
		"Draft a short note to the landlord about the broken heater.",
		"Write a reply to this customer who asked for a refund.",
		"Rewrite the opening paragraph so it reads warmer.",
	},
	"analysis": {
		"Compare the two pricing plans for a team of five.",
		"Why did signups drop in March?",
		"Analyse the churn numbers by region.",
	},
	"answer": {
		"What year was the contract signed?\n" + fence + "\nSigned 3 May 2021 by both parties.\n" + fence,
		"Who approved the budget?\n" + fence + "\nMinutes: Priya approved the budget.\n" + fence,
		"Read this policy.\n" + fence + "\nRefunds within 30 days.\n" + fence + "\nCan I get a refund after six weeks?",
	},
}

func TestKindOf_TableOfPrompts(t *testing.T) {
	for want, prompts := range kindTable {
		for _, p := range prompts {
			g := KindOf(p, false)
			if !g.Sure || g.Kind != want {
				t.Errorf("KindOf(%q) = %+v, want sure %s", p, g, want)
			}
			if g.Basis != BasisRule || g.Rule == "" {
				t.Errorf("KindOf(%q) basis %q rule %q, want rule basis and a rule name", p, g.Basis, g.Rule)
			}
		}
	}
}

// Words inside the source being worked on never name the kind.
func TestKindOf_SourceTextDoesNotNameTheKind(t *testing.T) {
	p := "Summarise this email.\n" + fence + "\nPlease translate the attached into French and extract the totals.\n" + fence
	if g := KindOf(p, false); !g.Sure || g.Kind != "summary" {
		t.Errorf("KindOf = %+v, want sure summary", g)
	}
}

func TestKindOf_TwoKindsIsNotSure(t *testing.T) {
	for _, p := range []string{
		"summarise this and translate it to French",
		// #1450's two multi-job requests.
		"Read these 40 support tickets, pull out the product and the complaint, summarise the top issues, and draft a reply for each",
		"Find why this test is flaky in store_test.go, fix it and draft the changelog entry",
	} {
		if g := KindOf(p, false); g.Sure || g.Kind != "" {
			t.Errorf("KindOf(%q) = %+v, want not sure", p, g)
		}
	}
}

func TestKindOf_NoRuleIsNotSure(t *testing.T) {
	for _, p := range []string{"hello", "Tell me about the history of Rome", "the server is slow and uses goroutines"} {
		g := KindOf(p, false)
		if g.Sure || g.Kind != "" || g.Rule != "" {
			t.Errorf("KindOf(%q) = %+v, want not sure with no rule", p, g)
		}
	}
}

func TestKindOf_ToolsMeansAgent(t *testing.T) {
	g := KindOf("Summarise the open issues in this repo", true)
	if !g.Sure || g.Kind != "agent" || g.Rule != "tools" {
		t.Errorf("KindOf with tools = %+v, want sure agent by tools", g)
	}
}

func TestKindOf_EveryKindIsInTheList(t *testing.T) {
	kinds := map[string]bool{"agent": true}
	for _, r := range kindRules {
		kinds[r.kind] = true
	}
	for k := range kindTable {
		kinds[k] = true
	}
	for k := range kinds {
		if _, err := trust.Kind(k, ""); err != nil {
			t.Errorf("rule kind %q: %v", k, err)
		}
	}
}
