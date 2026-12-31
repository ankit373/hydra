// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// The ledger is read as "this went there", so a model that was never sent the
// request must not hold an allow, whatever the reason it was passed over.
func TestDispatch_ASkippedHeadIsNeverRecordedAsAllowed(t *testing.T) {
	hot := 1.5
	for name, tc := range map[string]struct {
		opts   Options
		head   func(t *testing.T, s *testutil.Sandbox) provider.Head
		skip   string // what the error says
		reason string // what the entry says, "" when the skip needs none
	}{
		"no tool support": {
			opts: Options{Tools: []executor.ToolDef{{Type: "function"}}},
			head: func(t *testing.T, s *testutil.Sandbox) provider.Head { return echoHead(t, s, "cli", 90) },
			skip: "cannot carry tool definitions",
		},
		"temperature too high": {
			opts: Options{Temperature: &hot},
			head: func(t *testing.T, _ *testutil.Sandbox) provider.Head { return cappedHead(t) },
			skip: "temperature",
		},
		"egress": {
			opts:   Options{Provenance: []egress.Part{{Content: "from nowhere"}}},
			skip:   "egress denied",
			reason: "part 2 declares no source",
		},
		"cost ceiling": {
			opts:   Options{MaxCostUSD: 0.000001},
			skip:   "exceeds limit",
			reason: "exceeds cost ceiling: estimated $",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := testutil.NewSandbox(t)
			head, rec := recordingHead(t, "away", "done")
			head.Meta = map[string]string{"model": "dear"}
			if tc.head != nil {
				head = tc.head(t, s)
			}
			d := liveDispatcher(head)
			d.pricing = pricedModel(t, "dear", 100, 100)
			if _, err := d.Dispatch(context.Background(), redactPrompt, tc.opts); err == nil || !strings.Contains(err.Error(), tc.skip) {
				t.Fatalf("err = %v, want a skip for %q", err, tc.skip)
			}
			if rec.sent() != "" {
				t.Fatal("the head was sent the request")
			}
			events, err := ledger.Load(ledger.DefaultPath())
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason == "" {
				if len(events) != 0 {
					t.Errorf("a check that needs no entry left %+v", events)
				}
				return
			}
			if len(events) != 1 {
				t.Fatalf("%d entries, want the denial alone: %+v", len(events), events)
			}
			e := events[0]
			if e.Decision != ledger.Deny || !strings.HasPrefix(e.Reason, tc.reason) {
				t.Errorf("entry is %s %q, want a denial that says %q", e.Decision, e.Reason, tc.reason)
			}
			if e.Classification != "pii" || e.Provenance == nil {
				t.Errorf("the denial does not say what was held back: %+v", e)
			}
		})
	}
}

// A policy that denies the head is why it was not asked, ceiling or not.
func TestDispatch_APolicyDenialIsNotBlamedOnTheCeiling(t *testing.T) {
	testutil.NewSandbox(t)
	writeLedgerPolicy(t, ledger.Policy{Rules: []ledger.Rule{{Tool: "away", Decision: ledger.Deny}}, Default: ledger.Allow})
	head, _ := recordingHead(t, "away", "done")
	head.Meta = map[string]string{"model": "dear"}
	d := liveDispatcher(head)
	d.pricing = pricedModel(t, "dear", 100, 100)
	if _, err := d.Dispatch(context.Background(), "hi there, all of you", Options{MaxCostUSD: 0.000001}); err == nil {
		t.Fatal("a denied head answered")
	} else if errors.Is(err, ErrOverCostCeiling) {
		t.Errorf("err = %v, which blames the ceiling", err)
	}
	events, lerr := ledger.Load(ledger.DefaultPath())
	if lerr != nil || len(events) != 1 || events[0].Decision != ledger.Deny || !strings.HasPrefix(events[0].Reason, "rule") {
		t.Errorf("entries %+v, %v; want one denial naming the rule", events, lerr)
	}
}
