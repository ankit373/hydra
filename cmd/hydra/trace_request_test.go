// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/usage"
)

const reqRun = "20261230T060000Z-bbbbbbbbbbbbbbbb"

// seedWorkflow writes a two-step workflow: a summary step on one model, routed
// and checked, and a code step on another that nothing checked.
func seedWorkflow(t *testing.T, withRecord bool) {
	t.Helper()
	l := runlog.New(reqRun)
	closeRequest := usage.Open(l, "workflow", "wf-1")
	route := &runlog.Route{FirstHead: "h1", RunnerUp: "h2", Candidates: []runlog.RouteCandidate{
		{Head: "h1", Effective: 91, InDomain: 40, CostUSD: 0.001, Gate: "passed"},
		{Head: "h2", Effective: 80, InDomain: 12, CostUSD: 0.004},
	}}
	for _, e := range []runlog.Event{
		{Kind: runlog.KindRoute, TaskID: "s1", SpanID: runlog.SpanIDFor("s1"), Domain: "summary", Route: route},
		{Kind: runlog.KindDispatchFinished, TaskID: "s1", SpanID: "a1", Head: "h1", Model: "small-model",
			InputTokens: 900, OutputTokens: 120, CostUSD: 0.0009},
		{Kind: runlog.KindScore, TaskID: "s1", SpanID: "a1", Score: &runlog.Score{Name: "ground", Value: 1, Source: "ground"}},
		{Kind: runlog.KindRoute, TaskID: "s2", SpanID: runlog.SpanIDFor("s2"), Domain: "code.go"},
		{Kind: runlog.KindDispatchFinished, TaskID: "s2", SpanID: "a2", Head: "h3", Model: "big-model",
			InputTokens: 2000, OutputTokens: 400, CostUSD: 0.012},
	} {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if withRecord {
		closeRequest(usage.PriceFrom(nil))
	}
}

func traceRequest(t *testing.T, args ...string) string {
	t.Helper()
	return captureStdout(t, func() {
		cmd := cmdTraceRequest()
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTraceRequest_LastPrintsParts(t *testing.T) {
	cliSandbox(t)
	seedWorkflow(t, true)
	out := stripANSICodes(traceRequest(t, "--last"))
	for _, want := range []string{
		"summary", "small-model", "ground", "code.go", "big-model",
		"tried h1 first, runner-up h2", "not checked by the router",
		"2 calls · 2900 tokens in, 520 out · $0.012900", "Estimate, not measured",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "folded from its spans") {
		t.Error("a run with a request record said it was folded")
	}
}

func TestTraceRequest_UncheckedPartSaysNotChecked(t *testing.T) {
	cliSandbox(t)
	seedWorkflow(t, true)
	out := stripANSICodes(traceRequest(t, reqRun))
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "big-model") && !strings.HasSuffix(strings.TrimSpace(line), usage.NotChecked) {
			t.Errorf("unchecked part line does not say %q: %q", usage.NotChecked, line)
		}
	}
}

func TestTraceRequest_JSONShape(t *testing.T) {
	cliSandbox(t)
	seedWorkflow(t, true)
	var v requestView
	if err := json.Unmarshal([]byte(traceRequest(t, "--json")), &v); err != nil {
		t.Fatal(err)
	}
	if v.RunID != reqRun || v.Folded || len(v.Request.Parts) != 2 || len(v.Routes) != 1 {
		t.Errorf("json = %+v, want the run's two parts and its one ranked route", v)
	}
	if v.Request.Parts[1].Check != usage.NotChecked || v.Request.NaiveSplit.SavedIn != 2900 {
		t.Errorf("parts %+v baseline %+v", v.Request.Parts, v.Request.NaiveSplit)
	}
}

// A killed run never wrote the record; the view folds the spans and says so.
func TestTraceRequest_FallsBackToFold(t *testing.T) {
	cliSandbox(t)
	seedWorkflow(t, false)
	out := stripANSICodes(traceRequest(t))
	if !strings.Contains(out, "folded from its spans") || !strings.Contains(out, "2 calls") {
		t.Errorf("fallback did not fold and say so:\n%s", out)
	}
}
