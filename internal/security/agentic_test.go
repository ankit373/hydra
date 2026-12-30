// SPDX-License-Identifier: MIT

package security

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/testutil"
)

// intact is a chain with events that verifies; broken is one that does not.
var (
	intact = ledger.ChainResult{Chained: 1, Intact: true}
	broken = ledger.ChainResult{Chained: 1}
)

func agenticByID(cov AgenticCoverage) map[string]Category {
	out := make(map[string]Category, len(cov.Categories))
	for _, c := range cov.Categories {
		out[c.ID] = c
	}
	return out
}

// All ten are assessed, none silently dropped, and every one carries a real
// detail. A category with a status and no explanation is a number nobody can
// act on, which is the thing this package exists to avoid.
func TestComputeAgentic_AssessesAllTenWithEvidence(t *testing.T) {
	testutil.NewSandbox(t)

	cov := computeAgentic(ledger.Policy{}, SupplyChain{}, intact)
	if len(cov.Categories) != 10 {
		t.Fatalf("assessed %d categories, want 10", len(cov.Categories))
	}
	for i, c := range cov.Categories {
		want := "ASI" + [...]string{"01", "02", "03", "04", "05", "06", "07", "08", "09", "10"}[i]
		if c.ID != want {
			t.Errorf("category %d is %s, want %s", i, c.ID, want)
		}
		if c.Status == "" || strings.TrimSpace(c.Detail) == "" {
			t.Errorf("%s carries no status or no detail: %+v", c.ID, c)
		}
	}
}

// Subprocesses keep HOME, so credential files under it stay readable and
// ASI03 is Partial. Only with no home directory passed on is it Enforced.
func TestComputeAgentic_IdentityAbuseIsPartialWhileHomeCrosses(t *testing.T) {
	testutil.NewSandbox(t)

	got := agenticByID(computeAgentic(ledger.Policy{}, SupplyChain{}, intact))["ASI03"]
	if got.Status != Partial || !strings.Contains(got.Detail, "keeps HOME") {
		t.Errorf("with HOME set: ASI03 = %q %q, want Partial naming HOME", got.Status, got.Detail)
	}

	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	got = agenticByID(computeAgentic(ledger.Policy{}, SupplyChain{}, intact))["ASI03"]
	if got.Status != Enforced {
		t.Errorf("with no home: ASI03 = %q %q, want %q", got.Status, got.Detail, Enforced)
	}
}

// ASI03 is computed from the environments Hydra builds, so a credential that
// would reach a subprocess turns it Partial and names it, never its value.
func TestComputeAgentic_IdentityAbuseReportsWhatCrosses(t *testing.T) {
	cases := map[string]struct {
		key, val, want string
	}{
		"head extra": {"HYDRA_HEAD_ENV", "OTHER_API_KEY", "OTHER_API_KEY (via HYDRA_HEAD_ENV)"},
		"proxy auth": {"HTTPS_PROXY", "http://u:hunter2@proxy:3128", "HTTPS_PROXY (login in URL)"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			testutil.NewSandbox(t)
			t.Setenv(tc.key, tc.val)
			got := agenticByID(computeAgentic(ledger.Policy{}, SupplyChain{}, intact))["ASI03"]
			if got.Status != Partial || !strings.Contains(got.Detail, tc.want) {
				t.Errorf("ASI03 = %q %q, want Partial naming %q", got.Status, got.Detail, tc.want)
			}
			if strings.Contains(got.Detail, "hunter2") {
				t.Error("ASI03 printed a secret value")
			}
		})
	}
}

// A credential named in validator_env is refused, and the report says so.
func TestComputeAgentic_IdentityAbuseNamesRefusedValidatorEnv(t *testing.T) {
	sb := testutil.NewSandbox(t)
	dir := filepath.Join(sb.HydraHome, "registry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	yml := "validator_env: [AWS_PROFILE, PLAYWRIGHT_BROWSERS_PATH]\n"
	if err := os.WriteFile(filepath.Join(dir, "workspace.yaml"), []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	got := agenticByID(computeAgentic(ledger.Policy{}, SupplyChain{}, intact))["ASI03"]
	if !strings.Contains(got.Detail, "AWS_PROFILE and was refused") {
		t.Errorf("ASI03 = %q %q, want it to name the refused AWS_PROFILE", got.Status, got.Detail)
	}
}

// ASI02 is the ledger gate, and a fail-open policy is not a gate. The three
// states have to be distinguishable or the score rewards a permissive policy.
func TestComputeAgentic_ToolMisuseTracksThePolicyDefault(t *testing.T) {
	testutil.NewSandbox(t)

	noPolicy := agenticByID(computeAgentic(ledger.Policy{}, SupplyChain{}, intact))["ASI02"]
	if noPolicy.Status != Gap {
		t.Errorf("with no rules and default allow: ASI02 = %q, want %q", noPolicy.Status, Gap)
	}

	failOpen := ledger.Policy{Default: ledger.Allow, Rules: []ledger.Rule{{Decision: ledger.Deny, Classification: "x"}}}
	if got := agenticByID(computeAgentic(failOpen, SupplyChain{}, intact))["ASI02"]; got.Status != Partial {
		t.Errorf("with rules over default allow: ASI02 = %q, want %q", got.Status, Partial)
	}

	closed := ledger.Policy{Default: ledger.Deny, Rules: []ledger.Rule{{Decision: ledger.Allow, Tool: "ollama"}}}
	if got := agenticByID(computeAgentic(closed, SupplyChain{}, intact))["ASI02"]; got.Status != Configured {
		t.Errorf("with a default-deny policy: ASI02 = %q, want %q", got.Status, Configured)
	}
}

// A broken chain means the record that would show an agent acting outside
// policy cannot be trusted, so ASI10 cannot claim anything from it.
func TestComputeAgentic_RogueAgentsFallsToGapOnABrokenChain(t *testing.T) {
	testutil.NewSandbox(t)

	sc := SupplyChain{Binaries: []HeadBinary{{HeadID: "claude", SHA256: "abc"}}}
	if got := agenticByID(computeAgentic(ledger.Policy{}, sc, intact))["ASI10"]; got.Status != Configured {
		t.Errorf("with an intact chain: ASI10 = %q, want %q", got.Status, Configured)
	}
	if got := agenticByID(computeAgentic(ledger.Policy{}, sc, broken))["ASI10"]; got.Status != Gap {
		t.Errorf("with a broken chain: ASI10 = %q, want %q", got.Status, Gap)
	}
}

// An empty ledger is vacuously intact. That proves nothing, so ASI10 says it
// was not evaluated, and it does not count as covered.
func TestComputeAgentic_RogueAgentsNotEvaluatedOnAnEmptyLedger(t *testing.T) {
	testutil.NewSandbox(t)

	sc := SupplyChain{Binaries: []HeadBinary{{HeadID: "claude", SHA256: "abc"}}}
	cov := computeAgentic(ledger.Policy{}, sc, ledger.ChainResult{Intact: true})
	if got := agenticByID(cov)["ASI10"]; got.Status != NotEvaluated {
		t.Errorf("with an empty ledger: ASI10 = %q, want %q", got.Status, NotEvaluated)
	}
	withEvents := computeAgentic(ledger.Policy{}, sc, intact)
	if cov.Covered != withEvents.Covered-1 || cov.Applicable != withEvents.Applicable {
		t.Errorf("not evaluated counted as covered: %d/%d vs %d/%d",
			cov.Covered, cov.Applicable, withEvents.Covered, withEvents.Applicable)
	}
}

// An unreviewed artifact change is the rug-pull signal, so it must show up
// rather than being absorbed into an otherwise-clean Configured.
func TestComputeAgentic_AChangedArtifactDowngradesRogueAgents(t *testing.T) {
	testutil.NewSandbox(t)

	sc := SupplyChain{Binaries: []HeadBinary{{HeadID: "claude", SHA256: "abc", Changed: true}}, Changed: 1}
	got := agenticByID(computeAgentic(ledger.Policy{}, sc, intact))["ASI10"]
	if got.Status != Partial {
		t.Errorf("ASI10 = %q with a changed artifact, want %q", got.Status, Partial)
	}
	if !strings.Contains(got.Detail, "changed") {
		t.Errorf("the detail does not name the change: %q", got.Detail)
	}
}

// Partial must not count as covered. It is the whole reason the status exists:
// a detective-only control reporting as coverage is what #722 removed.
func TestComputeAgentic_PartialIsNotCounted(t *testing.T) {
	testutil.NewSandbox(t)

	cov := computeAgentic(ledger.Policy{}, SupplyChain{}, intact)
	if cov.Partial == 0 {
		t.Fatal("expected at least one partial category to exercise the arithmetic")
	}
	if cov.Covered+cov.Partial > cov.Applicable {
		t.Errorf("covered(%d) + partial(%d) exceeds applicable(%d)", cov.Covered, cov.Partial, cov.Applicable)
	}
	want := 100 * float64(cov.Covered) / float64(cov.Applicable)
	if cov.PercentCovered != want {
		t.Errorf("PercentCovered = %.2f, want %.2f: partial must not count as covered", cov.PercentCovered, want)
	}
}
