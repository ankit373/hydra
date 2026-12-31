// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/acp"
	"github.com/ankit373/hydra/internal/acp/acptest"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/pending"
	"github.com/ankit373/hydra/internal/testutil"
)

func writePolicy(t *testing.T, p ledger.Policy) {
	t.Helper()
	raw, _ := json.Marshal(p)
	path := ledger.DefaultPolicyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The fake asks to run `make test` (kind execute, no path), so the rule is on exec.
func runWithPolicy(t *testing.T, d ledger.Decision) string {
	t.Helper()
	testutil.NewSandbox(t)
	writePolicy(t, ledger.Policy{Default: ledger.Allow, Rules: []ledger.Rule{
		{Agent: "fake-agent", Action: ledger.Exec, Decision: d},
	}})
	resp, err := (&ACPExecutor{}).Execute(context.Background(), Request{Head: acpHead(t, acptest.Basic), Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Output
}

func TestACPPermission_AllowFromPolicy(t *testing.T) {
	if out := runWithPolicy(t, ledger.Allow); !strings.HasSuffix(out, "[selected:yes]") {
		t.Errorf("Output = %q, want the allow option", out)
	}
}

func TestACPPermission_DenyFromPolicy(t *testing.T) {
	if out := runWithPolicy(t, ledger.Deny); !strings.HasSuffix(out, "[selected:no]") {
		t.Errorf("Output = %q, want the reject option", out)
	}
	if qs, _ := pending.List(); len(qs) != 0 {
		t.Errorf("a deny parked %d questions, want none", len(qs))
	}
}

func TestACPPermission_AskRefusesAndQueues(t *testing.T) {
	if out := runWithPolicy(t, ledger.Ask); !strings.HasSuffix(out, "[selected:no]") {
		t.Errorf("Output = %q: an unanswered ask must refuse", out)
	}
	qs, err := pending.List()
	if err != nil || len(qs) != 1 || qs[0].Head != "fake-agent" || !strings.Contains(qs[0].Question, "make test") {
		t.Errorf("pending = %+v (%v), want one question about make test", qs, err)
	}
}

func TestACPPermission_Recorded(t *testing.T) {
	runWithPolicy(t, ledger.Deny)
	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	var got *ledger.Event
	for i := range events {
		if events[i].Agent == "fake-agent" && events[i].Tool == "execute" {
			got = &events[i]
		}
	}
	if got == nil || got.Decision != ledger.Deny || got.Action != ledger.Exec ||
		got.Resource != "Run make test" || got.ParametersHash == "" {
		t.Errorf("ledger event = %+v, want a recorded deny with a parameters hash", got)
	}
}

// A write outside the allowed path is refused by the policy.
func TestACPPermission_WriteOutsideAllowedPathRefused(t *testing.T) {
	testutil.NewSandbox(t)
	writePolicy(t, ledger.Policy{Default: ledger.Deny, Rules: []ledger.Rule{
		{Action: ledger.Write, Resource: "/w/**", Decision: ledger.Allow},
	}})
	ask := func(tc acp.ToolCall) string {
		tc.ID, tc.Kind = "c", "edit"
		req := acp.PermissionRequest{
			ToolCall: tc,
			Options:  []acp.PermissionOption{{ID: "yes", Kind: acp.OptionAllowOnce}, {ID: "no", Kind: acp.OptionRejectOnce}},
		}
		return ledgerPermission(acpHead(t, acptest.Basic), "p")(context.Background(), req)
	}
	at := func(paths ...string) (tc acp.ToolCall) {
		for _, p := range paths {
			tc.Locations = append(tc.Locations, acp.Location{Path: p})
		}
		return tc
	}
	both := at("/w/notes.md")
	both.Diffs = []acp.Diff{{Path: "/etc/passwd"}}
	for name, c := range map[string]struct {
		tc   acp.ToolCall
		want string
	}{
		"inside":                   {at("/w/notes.md"), "yes"},
		"two inside":               {at("/w/notes.md", "/w/b.md"), "yes"},
		"outside":                  {at("/etc/passwd"), "no"},
		"second path outside":      {at("/w/notes.md", "/etc/passwd"), "no"},
		"climbs out with ..":       {at("/w/../passwd"), "no"},
		"edit content names other": {both, "no"},
	} {
		if got := ask(c.tc); got != c.want {
			t.Errorf("%s = %q, want %q", name, got, c.want)
		}
	}
}

func TestACPAccess(t *testing.T) {
	cases := []struct {
		tc       acp.ToolCall
		action   ledger.Action
		resource string
	}{
		{acp.ToolCall{Kind: "read", Locations: []acp.Location{{Path: "/a"}}}, ledger.Read, "/a"},
		{acp.ToolCall{Kind: "execute", RawInput: json.RawMessage(`{"command":"go test ./..."}`)}, ledger.Exec, "go test ./..."},
		{acp.ToolCall{Kind: "execute", RawInput: json.RawMessage(`{"command":["rm","-rf","x"]}`)}, ledger.Exec, `["rm","-rf","x"]`},
		{acp.ToolCall{Kind: "fetch", RawInput: json.RawMessage(`{"url":"https://example.com"}`)}, ledger.Network, "https://example.com"},
		{acp.ToolCall{Kind: "think", Title: "plan"}, ledger.Exec, "plan"},
		{acp.ToolCall{Kind: "move", Locations: []acp.Location{{Path: "/a"}, {Path: "/b"}, {Path: "/a"}}}, ledger.Write, "/a /b"},
	}
	for _, c := range cases {
		a, r := acpAccess(c.tc)
		if got := strings.Join(r, " "); a != c.action || got != c.resource {
			t.Errorf("acpAccess(%+v) = %s %q, want %s %q", c.tc, a, got, c.action, c.resource)
		}
	}
}
