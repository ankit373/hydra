// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/capabilities"
	"github.com/ankit373/hydra/internal/testutil"
)

func capsWith(t *testing.T, entries ...capabilities.Entry) *capabilities.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.json")
	if err := capabilities.SaveOverlay(path, entries); err != nil {
		t.Fatal(err)
	}
	db, err := capabilities.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSelectHeads_DropsHeadWhosePromptDoesNotFit(t *testing.T) {
	d := routingDispatcher()
	d.caps = capsWith(t, capabilities.Entry{ID: "mid", CapScore: 70, EffectiveContext: 32000})
	// weak is local and its server reported a 4096 window.
	d.heads[3].Meta = map[string]string{"model_ctx": "4096"}

	kept, gates := d.fit(d.selectHeads("", false, ""), nil, need{tokens: 50000})
	if got := ids(kept); !slices.Equal(got, []string{"strongest", "expert"}) {
		t.Errorf("kept %v, want the two heads with no known window", got)
	}
	want := map[string]GateCode{"mid": GateContext, "weak": GateContext}
	if got := gateCodes(gates); len(got) != 2 || got["mid"] != want["mid"] || got["weak"] != want["weak"] {
		t.Errorf("gates %v, want %v", got, want)
	}

	kept, _ = d.fit(d.selectHeads("", false, ""), nil, need{tokens: 3000})
	if len(kept) != 4 {
		t.Errorf("a 3k-token prompt kept %v, want every head", ids(kept))
	}
}

func TestSelectHeads_DropsHeadWithoutStrictJSON(t *testing.T) {
	no, yes := false, true
	d := routingDispatcher()
	d.caps = capsWith(t,
		capabilities.Entry{ID: "strongest", CapScore: 100, StrictJSON: &no},
		capabilities.Entry{ID: "expert", CapScore: 92, StrictJSON: &yes})

	kept, gates := d.fit(d.selectHeads("", false, ""), nil, need{tokens: 10, json: true})
	if slices.Contains(ids(kept), "strongest") || len(kept) != 3 {
		t.Errorf("kept %v, want everything but strongest", ids(kept))
	}
	if got := gateCodes(gates); len(got) != 1 || got["strongest"] != GateJSON {
		t.Errorf("gates %v, want strongest dropped for json", got)
	}
	if kept, _ := d.fit(d.selectHeads("", false, ""), nil, need{tokens: 10}); len(kept) != 4 {
		t.Errorf("a request without JSON dropped %v", ids(kept))
	}
}

func TestSelectHeads_UnknownFlagNeverBlocks(t *testing.T) {
	d := routingDispatcher()
	d.caps = capsWith(t)
	huge := need{tokens: 10_000_000, json: true}
	if kept, gates := d.fit(d.selectHeads("", false, ""), nil, huge); len(kept) != 4 || len(gates) != 0 {
		t.Errorf("unknown flags dropped %v (%v)", ids(kept), gates)
	}
	d.caps = nil
	if kept, _ := d.fit(d.selectHeads("", false, ""), nil, huge); len(kept) != 4 {
		t.Errorf("no catalogue dropped %v", ids(kept))
	}
}

func TestSelectHeads_GateCodesOnResult(t *testing.T) {
	s := testutil.NewSandbox(t)
	no := false
	small := echoHead(t, s, "small", 99)
	loose := echoHead(t, s, "loose", 98)
	answer := echoHead(t, s, "answer", 50)
	d := liveDispatcher(small, loose, answer)
	d.caps = capsWith(t,
		capabilities.Entry{ID: "small", CapScore: 99, EffectiveContext: 1000},
		capabilities.Entry{ID: "loose", CapScore: 98, StrictJSON: &no})

	res, err := d.Dispatch(context.Background(), strings.Repeat("x", 8000), Options{
		NeedsJSON: true, RunID: "run-fit", TaskID: "task-fit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "answer" {
		t.Fatalf("answered by %s, want answer", res.Head.ID)
	}
	got := gateCodes(res.Gates)
	if got["small"] != GateContext || got["loose"] != GateJSON {
		t.Errorf("gates %+v, want small=context loose=json", res.Gates)
	}
	if len(res.Attempts) != 0 {
		t.Errorf("attempts %+v: a gated head must never be tried", res.Attempts)
	}
}
