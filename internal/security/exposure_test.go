// SPDX-License-Identifier: MIT

package security

import (
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/provider"
)

func TestExposures_SplitsLocalFromRemoteByHead(t *testing.T) {
	heads := []provider.Head{
		{ID: "ollama/qwen", LocalOnly: true},
		{ID: "gpt-4o"}, // remote
	}
	events := []ledger.Event{
		{Tool: "ollama/qwen", Classification: "pii", PIITypes: []string{"email"}},
		{Tool: "gpt-4o", Classification: "pii", PIITypes: []string{"aws access key id"}},
		{Tool: "gpt-4o"}, // unclassified, not an exposure at all
	}

	exps := Exposures(events, heads)
	if len(exps) != 2 {
		t.Fatalf("Exposures = %+v, want only the two pii-classified events", exps)
	}
	if exps[0].Remote {
		t.Error("a local-only head was reported as remote")
	}
	if !exps[1].Remote {
		t.Error("a cloud head was not reported as remote")
	}
	if RemoteCount(exps) != 1 {
		t.Errorf("RemoteCount = %d, want 1", RemoteCount(exps))
	}
}

// An unrecognised head must count as remote. Reading an unknown destination
// as local would under-report a real leak, which is the wrong way to be wrong.
func TestExposures_UnknownHeadCountsAsRemote(t *testing.T) {
	events := []ledger.Event{{Tool: "mystery-head", Classification: "pii"}}
	exps := Exposures(events, nil)
	if len(exps) != 1 || !exps[0].Remote {
		t.Errorf("Exposures = %+v, want the unknown head treated as remote (fail-closed)", exps)
	}
	if exps[0].Known {
		t.Error("Known = true for a head that was never discovered")
	}
}

// The two must stay distinguishable: a head that simply isn't running (a
// stopped Ollama server) would otherwise inflate the confirmed-leak count
// every time, and a headline number that cries wolf gets ignored.
func TestExposures_ConfirmedRemoteExcludesUnknownHeads(t *testing.T) {
	heads := []provider.Head{
		{ID: "gpt-4o"},                       // known, remote
		{ID: "ollama/live", LocalOnly: true}, // known, local
	}
	events := []ledger.Event{
		{Tool: "gpt-4o", Classification: "pii"},
		{Tool: "ollama/live", Classification: "pii"},
		{Tool: "ollama/stopped", Classification: "pii"}, // not discovered right now
	}
	exps := Exposures(events, heads)

	if got := RemoteCount(exps); got != 2 {
		t.Errorf("RemoteCount = %d, want 2 (fail-closed includes the undiscovered head)", got)
	}
	if got := ConfirmedRemote(exps); got != 1 {
		t.Errorf("ConfirmedRemote = %d, want only the observed gpt-4o leak", got)
	}
}

// The detector names must survive from the ledger into the report, that is
// the whole reason PIITypes exists.
func TestExposures_CarriesPIITypes(t *testing.T) {
	events := []ledger.Event{{
		Tool: "gpt-4o", Classification: "pii",
		PIITypes: []string{"github token", "email"},
	}}
	exps := Exposures(events, nil)
	if len(exps) != 1 || len(exps[0].PIITypes) != 2 || exps[0].PIITypes[0] != "github token" {
		t.Errorf("PIITypes = %+v, want them carried through verbatim", exps)
	}
}

func recorded(tool, sensitivity string, d ledger.Decision, pii bool) ledger.Event {
	e := ledger.Event{Agent: dispatchAgent, Tool: tool, Action: ledger.Exec, Decision: d,
		Provenance: &ledger.EventProvenance{Sensitivity: sensitivity, Sink: "remote"}}
	if pii {
		e.Classification, e.PIITypes = "pii", []string{"email"}
	}
	return e
}

func TestExposures_RefusedIsNeverExposed(t *testing.T) {
	heads := []provider.Head{{ID: "gpt-4o"}, {ID: "claude"}}
	egressDeny := ledger.Event{Agent: dispatchAgent, Tool: "gpt-4o", Action: ledger.Exec, Decision: ledger.Deny,
		Reason: "secret content cannot leave this machine (path:**/.env*)"}
	costDeny := ledger.Event{Agent: dispatchAgent, Tool: "gpt-4o", Decision: ledger.Deny, Reason: "exceeds cost ceiling: estimated $1.00 > limit $0.50"}
	declined := ledger.Event{Agent: dispatchAgent, Tool: "gpt-4o", Action: ledger.Exec, Decision: ledger.Deny, Reason: "declined by user: no"}
	sent := recorded("gpt-4o", "public", ledger.Allow, true)
	secret := recorded("gpt-4o", "secret", ledger.Allow, true)
	for _, tc := range []struct {
		name                       string
		events                     []ledger.Event
		confirmed, remote, refused int
	}{
		{"denied by policy", []ledger.Event{{Agent: "a", Tool: "gpt-4o", Classification: "pii", Decision: ledger.Deny}}, 0, 0, 1},
		{"allowed, then stopped at egress", []ledger.Event{secret, egressDeny}, 0, 0, 1},
		{"allowed, then over the cost ceiling", []ledger.Event{sent, costDeny}, 0, 0, 1},
		{"sent", []ledger.Event{sent}, 1, 1, 0},
		{"sent, then a later request is stopped", []ledger.Event{sent, recorded("gpt-4o", "secret", ledger.Allow, false), egressDeny}, 1, 1, 0},
		{"sent, then a later request is denied by policy", []ledger.Event{sent, recorded("gpt-4o", "public", ledger.Deny, false)}, 1, 1, 0},
		{"sent, then a stray egress denial", []ledger.Event{sent, egressDeny}, 1, 1, 0},
		{"sent, then a question about another request is declined", []ledger.Event{sent, declined}, 1, 1, 0},
		{"stopped at another head", []ledger.Event{recorded("claude", "public", ledger.Allow, true), costDeny}, 1, 1, 0},
		{"a person was asked", []ledger.Event{recorded("gpt-4o", "public", ledger.Ask, true)}, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exps := Exposures(tc.events, heads)
			refused := 0
			for _, e := range exps {
				if e.Refused {
					refused++
				}
			}
			if c, r := ConfirmedRemote(exps), RemoteCount(exps); c != tc.confirmed || r != tc.remote || refused != tc.refused {
				t.Errorf("confirmed %d, remote %d, refused %d, want %d, %d, %d: %+v", c, r, refused, tc.confirmed, tc.remote, tc.refused, exps)
			}
			if tc.confirmed == 0 && len(evidenceFor(exps)) != 0 {
				t.Errorf("evidence lists an access that is not confirmed: %v", evidenceFor(exps))
			}
			if s := exposureCheck(exps).Status; tc.name == "a person was asked" && s != "1 detected, 0 to a remote head, 1 asked" {
				t.Errorf("Status = %q, want the question named", s)
			} else if tc.refused > 0 && !strings.Contains(s, "1 refused, none left") {
				t.Errorf("Status = %q, want the refusal named", s)
			}
		})
	}
}
