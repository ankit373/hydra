// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
	"github.com/ankit373/hydra/internal/trust"
)

const invoiceJSON = `{"invoice_number": "A-17", "date": "2026-12-01", "total": 120}`

func parseReport(t *testing.T, out string) dispatchReport {
	t.Helper()
	var r dispatchReport
	dec := json.NewDecoder(strings.NewReader(out))
	if err := dec.Decode(&r); err != nil || dec.More() {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
	}
	return r
}

// The README asks for "only JSON" and shows it piped, so what it prints has to
// parse. It used to carry the route line, a rule and the check's verdict (#2373).
func TestDocs_InvoiceExamplePipesToAJSONParser(t *testing.T) {
	ran := 0
	for _, page := range []string{"README.md", "docs/index.html"} {
		for _, c := range docCommands(t, page, "dispatch --") {
			if !strings.Contains(c, "return only JSON") {
				continue
			}
			ran++
			c, _, _ = strings.Cut(c, " | ")
			s := testutil.NewSandbox(t)
			s.FakeBinary(t, "check-jsonschema", "exit 0")
			litellmHeads(t, map[string]string{"a": invoiceJSON}, "extraction.invoices")
			out, _, err := run(t, shellWords(strings.ReplaceAll(c, "'", `"`))[1:]...)
			if err != nil {
				t.Fatalf("%s: %v", c, err)
			}
			var got struct {
				Total float64 `json:"total"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil || got.Total != 120 {
				t.Errorf("%s: %s: stdout does not parse as the answer: %v\n%s", page, c, err, out)
			}
		}
	}
	if ran == 0 {
		t.Fatal("no page shows the JSON example any more")
	}
}

// Every way a dispatch ends prints the answer alone to a pipe.
func TestDispatch_PipedStdoutIsTheAnswerAlone(t *testing.T) {
	for name, args := range map[string][]string{
		"plain":    nil,
		"check":    {"--check", "match:pattern=nope", "--max-escalations", "0"},
		"generate": {"--check", "gen"},
		"swarm":    {"--swarm", "--swarm-mode", "race"},
		"certify":  {"--certify", "0.05"},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.NewSandbox(t)
			litellmHeads(t, map[string]string{"a": "billing"}, "classification.general")
			out, _, err := run(t, append(append([]string{"dispatch"}, args...), "label this ticket")...)
			if err != nil {
				t.Fatal(err)
			}
			if out != "billing\n" {
				t.Errorf("piped stdout = %q, want the answer alone", out)
			}
		})
	}
}

// With a gate, stdout still holds the answer and the exit code says it failed.
func TestDispatch_PipedRequirePassKeepsItsExitCode(t *testing.T) {
	dispatchable(t, "refund")
	out, _, err := run(t, "dispatch", "--tier", "6", "--require-pass", "--check", "match:pattern=billing", "label this")
	wantExit(t, err, groundUnsupported)
	if out != "refund\n" {
		t.Errorf("piped stdout = %q, want the answer alone", out)
	}
}

func TestDispatch_PipedRefusedReplyIsTheFixedReply(t *testing.T) {
	supportHeads(t, "Refunds take 90 days.", "Refunds take 60 days.")
	out, _, err := run(t, "dispatch", "--kind", "writing.support", "--source-only", refundQuestion)
	wantExit(t, err, groundUnsupported)
	if out != notCoveredReply+"\n" {
		t.Errorf("piped stdout = %q, want the fixed reply alone", out)
	}
}

// A dry run asks no model, so its plan is the output and stays on stdout.
func TestDispatch_PipedDryRunKeepsThePlan(t *testing.T) {
	dispatchable(t, "x")
	out, _, err := run(t, "dispatch", "--dry-run", "--tier", "6", "q")
	if err != nil || !strings.Contains(out, "Primary") {
		t.Errorf("err = %v, want the plan on stdout:\n%s", err, out)
	}
	if _, _, err := run(t, "dispatch", "--dry-run", "--json", "q"); err == nil || !strings.Contains(err.Error(), "--dry-run") {
		t.Errorf("err = %v, want --json with --dry-run refused", err)
	}
}

func TestDispatch_JSONReportsAnswerModelCostAndVerdict(t *testing.T) {
	for _, tty := range []bool{false, true} {
		dispatchOnce := run
		if tty {
			dispatchOnce = runTTY
		}
		for want, args := range map[string][]string{
			verdictPassed:     {"--check", "match:pattern=billing"},
			verdictFailed:     {"--check", "match:pattern=bug", "--max-escalations", "0"},
			verdictNotChecked: {},
		} {
			testutil.NewSandbox(t)
			litellmHeads(t, map[string]string{"a": "billing"}, "classification.general")
			out, _, err := dispatchOnce(t, append(append([]string{"dispatch", "--json"}, args...), "label this ticket")...)
			if err != nil {
				t.Fatal(err)
			}
			r := parseReport(t, out)
			if r.Answer != "billing" || r.Model != "litellm/a" || r.CostUSD <= 0 || r.Verdict != want || r.RunID == "" {
				t.Errorf("tty=%v %v: report = %+v, want verdict %s", tty, args, r, want)
			}
			if (want == verdictFailed) != (len(r.Reasons) == 1) {
				t.Errorf("%v: reasons = %q", args, r.Reasons)
			}
		}
	}
}

// The rejected try was paid for, so the reported cost covers both.
func TestDispatch_JSONCostCoversTheRejectedTry(t *testing.T) {
	reply := "Refunds are given within 30 days of purchase."
	supportHeads(t, "Refunds are given within 90 days.", reply)
	out, _, err := run(t, "dispatch", "--json", "--kind", "writing.support", "--check", "ground", refundQuestion)
	if err != nil {
		t.Fatal(err)
	}
	r := parseReport(t, out)
	// 10 in and 2 out each: "a" at $1 and "b" at $2 per million tokens.
	const want = 12e-6 + 24e-6
	if r.Answer != reply || r.Model != "litellm/b" || r.Verdict != verdictPassed || r.CostUSD < want*0.99 || r.CostUSD > want*1.01 {
		t.Errorf("report = %+v, want b's answer at %g", r, want)
	}
}

// A confidence run prints its ledger beside the answer, so it is split the same way.
func TestDispatch_PipedConfidenceRun(t *testing.T) {
	testutil.NewSandbox(t)
	litellmHeads(t, map[string]string{"a": "billing"}, "classification.general")
	cal, err := trust.New(trust.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if err := cal.Update("litellm/a", "classification.general", false, trust.OutcomeIncorrect); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"dispatch", "--kind", "classification", "--confidence", "0.8"}
	out, _, err := run(t, append(args, "label this ticket")...)
	if err != nil || out != "billing\n" {
		t.Fatalf("err = %v, piped stdout = %q, want the answer alone", err, out)
	}
	out, _, err = run(t, append(args, "--json", "label this ticket")...)
	if err != nil {
		t.Fatal(err)
	}
	r := parseReport(t, out)
	if r.Model != "litellm/a" || r.Confidence == nil || r.Target == nil || *r.Target != 0.8 || *r.Confidence <= 0.5 {
		t.Errorf("report = %s, want the confidence reached and its target", out)
	}
}

func TestDispatch_JSONRefusedReplyStillReports(t *testing.T) {
	supportHeads(t, "Refunds take 90 days.", "Refunds take 60 days.")
	out, _, err := run(t, "dispatch", "--json", "--kind", "writing.support", "--source-only", refundQuestion)
	wantExit(t, err, groundUnsupported)
	if r := parseReport(t, out); r.Answer != notCoveredReply || r.Verdict != verdictFailed {
		t.Errorf("report = %+v, want the fixed reply marked failed", r)
	}
}

// Nothing answered, so there is no report: stdout stays empty and the error says why.
func TestDispatch_JSONErrorPrintsNothing(t *testing.T) {
	cliSandbox(t)
	out, _, err := run(t, "dispatch", "--json", "q")
	if err == nil || out != "" {
		t.Errorf("err = %v, stdout = %q, want an error and nothing printed", err, out)
	}
}
