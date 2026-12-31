// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/linkcheck"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/util"
)

// An answer that invents a figure the source never gave is reported, with the
// span that produced it scored as a failure so `hyctl trace view` shows it.
func TestDispatch_CheckGround_FlagsAnInventedNumber(t *testing.T) {
	dispatchable(t, "The total is 450 dollars.")

	prompt := "Summarise this invoice.\n\n" +
		util.WrapUntrusted("CONTEXT", "The invoice total is 120 dollars, due on 3 March.")
	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6", "--check", "ground", prompt)
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "UNSUPPORTED") || !strings.Contains(out, "450") {
		t.Errorf("the invented number is not reported:\n%s", out)
	}

	runs, err := runlog.Runs()
	if err != nil || len(runs) == 0 {
		t.Fatalf("no run logged: %v", err)
	}
	events, err := runlog.Load(runs[0])
	if err != nil {
		t.Fatal(err)
	}
	var scored []runlog.Score
	for _, s := range runlog.ScoresBySpan(events) {
		scored = append(scored, s...)
	}
	// The check's own verdict, and dispatch's mark that the answer was rejected (#1586).
	want := map[string]bool{"grounding": false, "check": false}
	for _, sc := range scored {
		if _, ok := want[sc.Name]; ok && sc.Value == 0 {
			want[sc.Name] = true
		}
	}
	if len(scored) != 2 || !want["grounding"] || !want["check"] {
		t.Errorf("span scores = %+v, want a failing grounding score and the rejection", scored)
	}
	verdicts, err := evalset.VerdictBySpan(evalset.VerdictsPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(verdicts) != 1 {
		t.Errorf("verdict log = %v, want the one failing span", verdicts)
	}
	for _, passed := range verdicts {
		if passed {
			t.Error("the verdict log records the ungrounded answer as passing")
		}
	}
}

// No fenced source means nothing to check against, which is never a pass.
func TestDispatch_CheckGround_UnfencedPromptIsNotChecked(t *testing.T) {
	dispatchable(t, "The total is 450 dollars.")

	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6", "--check", "ground",
		"summarise the invoice")
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "NOT CHECKED") || strings.Contains(out, "GROUNDED") {
		t.Errorf("an unfenced prompt was not reported as not checked:\n%s", out)
	}
}

func TestDispatch_UnknownCheckRefusedBeforeRouting(t *testing.T) {
	cliSandbox(t)

	_, _, err := run(t, "dispatch", "--check", "tests", "q")
	if err == nil || !strings.Contains(err.Error(), "unknown check") {
		t.Fatalf("err = %v, want the unknown-check refusal", err)
	}
}

// spanScores is every score the newest run holds.
func spanScores(t *testing.T) []runlog.Score {
	t.Helper()
	runs, err := runlog.Runs()
	if err != nil || len(runs) == 0 {
		t.Fatalf("no run logged: %v", err)
	}
	events, err := runlog.Load(runs[0])
	if err != nil {
		t.Fatal(err)
	}
	var scored []runlog.Score
	for _, s := range runlog.ScoresBySpan(events) {
		scored = append(scored, s...)
	}
	return scored
}

func TestDispatch_CheckMatch_AcceptsAllowedLabel(t *testing.T) {
	dispatchable(t, "billing")

	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6",
		"--check", "match:labels="+labelsFile(t, "billing\nbug\nhow-to\n"), "label this ticket: I was charged twice")
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "PASS") || !strings.Contains(out, "verifier:match:t.labels") {
		t.Errorf("an allowed label did not pass:\n%s", out)
	}
	if s := spanScores(t); len(s) != 1 || s[0].Name != "oracle" || s[0].Value != 1 {
		t.Errorf("span scores = %+v, want one passing oracle score", s)
	}
}

func TestDispatch_CheckMatch_RefusesOther(t *testing.T) {
	dispatchable(t, "refund")

	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6",
		"--check", "match:labels="+labelsFile(t, "billing\nbug\nhow-to\n"), "label this ticket: I was charged twice")
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "FAIL") {
		t.Errorf("a label outside the set was not failed:\n%s", out)
	}
}

// The command sees the answer: it finds what the answer holds and not what it lacks.
func TestDispatch_CheckCmd_ReadsTheAnswer(t *testing.T) {
	s, _ := dispatchable(t, `{"invoice": "A-17", "total": 120}`)
	checker := "#!/bin/sh\ncase \"$(/bin/cat \"$2\")\" in *\"$1\"*) exit 0;; esac\nexit 1\n"
	if runtime.GOOS == "windows" {
		checker = "@echo off\r\n\"%SystemRoot%\\System32\\findstr.exe\" /c:%1 %2 >nul\r\nexit /b %errorlevel%\r\n"
	}
	s.FakeBinary(t, "contains", checker)

	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6",
		"--check", "cmd:contains total {file}", "--check", "cmd:contains due_date {file}",
		"pull the invoice number and total from this email as JSON")
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "PASS") || !strings.Contains(out, "FAIL") {
		t.Errorf("want one pass (total is there) and one fail (due_date is not):\n%s", out)
	}
}

// Refused before routing: a command that cannot see the answer is --verify again.
func TestDispatch_CheckCmd_WithoutPlaceholderRefused(t *testing.T) {
	cliSandbox(t)

	_, _, err := run(t, "dispatch", "--check", "cmd:go test ./...", "q")
	if err == nil || !strings.Contains(err.Error(), "cannot see the answer") {
		t.Fatalf("err = %v, want a command without {answer} or {file} refused", err)
	}
}

func TestParseCheck_LinksIsALedgerGatedOracle(t *testing.T) {
	c, err := parseCheck("links", "q")
	if o, ok := c.oracle.(*linkcheck.Oracle); err != nil || !ok || o.Gate == nil || c.source != linkcheck.Source {
		t.Fatalf("links = %+v, %v; want the link oracle behind the ledger gate", c, err)
	}
}

var invoicePrompt = "Summarise this invoice.\n\n" +
	util.WrapUntrusted("CONTEXT", "The invoice total is 120 dollars, due on 3 March.")

// requirePass runs a --require-pass dispatch with a ground check and returns its exit code.
func requirePass(t *testing.T, answer, prompt string) (exitStatus, string) {
	t.Helper()
	dispatchable(t, answer)
	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6", "--check", "ground", "--require-pass", prompt)
	var status exitStatus
	if err != nil && !errors.As(err, &status) {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	return status, out
}

func TestDispatch_RequirePassFailsOnFailedCheck(t *testing.T) {
	status, out := requirePass(t, "The total is 450 dollars.", invoicePrompt)
	if status != 1 || !strings.Contains(out, "not verified: verifier:grounding") {
		t.Errorf("exit = %d, want 1 and the reason:\n%s", status, out)
	}
}

// A check that could not run is not a pass, and exits apart from a failure.
func TestDispatch_RequirePassNotChecked(t *testing.T) {
	status, out := requirePass(t, "The total is 450 dollars.", "summarise the invoice")
	if status != 2 || !strings.Contains(out, "not verified: verifier:grounding") {
		t.Errorf("exit = %d, want 2 and the reason:\n%s", status, out)
	}
}

func TestDispatch_RequirePassPasses(t *testing.T) {
	status, out := requirePass(t, "The total is 120 dollars.", invoicePrompt)
	if status != 0 || strings.Contains(out, "not verified") {
		t.Errorf("exit = %d, want 0 for a grounded answer:\n%s", status, out)
	}
}

func TestDispatch_RequirePassRefusedWithoutCheck(t *testing.T) {
	cliSandbox(t)
	if _, _, err := run(t, "dispatch", "--require-pass", "q"); err == nil || !strings.Contains(err.Error(), "needs a --check") {
		t.Fatalf("err = %v, want --require-pass refused without a check", err)
	}
}

// Without the flag the exit stays 0, but the answer still says it is not verified.
func TestDispatch_NotVerifiedLineWithoutFlag(t *testing.T) {
	dispatchable(t, "The total is 450 dollars.")
	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6", "--check", "ground", invoicePrompt)
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "not verified: verifier:grounding") || !strings.Contains(out, "450") {
		t.Errorf("no not-verified line for a failed check:\n%s", out)
	}
}

func TestParseCheck_CitationsIsALedgerGatedOracle(t *testing.T) {
	c, err := parseCheck("citations", "q")
	if o, ok := c.oracle.(*linkcheck.Citations); err != nil || !ok || o.Gate == nil || o.CacheDir == "" || c.source != linkcheck.CitationsSource {
		t.Fatalf("citations = %+v, %v; want the citations oracle behind the ledger gate, with a cache", c, err)
	}
}

func TestDispatch_CheckSum_InventedTotalFailsWithBothNumbers(t *testing.T) {
	dispatchable(t, `{"items": [{"amount": 40}, {"amount": 2.5}], "total": 45.00}`)

	out, cobraOut, err := runTTY(t, "dispatch", "--no-stream", "--tier", "6", "--max-escalations", "0",
		"--check", "sum:total=items[].amount", "pull the line amounts and total from this receipt as JSON")
	if err != nil {
		t.Fatalf("dispatch failed: %v (%s)", err, cobraOut)
	}
	if !strings.Contains(out, "FAIL") || !strings.Contains(out, "verifier:sum:total=items[].amount") ||
		!strings.Contains(out, "total is 45.00 but items[].amount adds up to 42.50") {
		t.Errorf("an invented total was not failed with both numbers:\n%s", out)
	}
}

func TestDispatch_CheckSum_BadSpecRefusedBeforeRouting(t *testing.T) {
	cliSandbox(t)

	_, _, err := run(t, "dispatch", "--check", "sum:total", "q")
	if err == nil || !strings.Contains(err.Error(), "sum takes") {
		t.Fatalf("err = %v, want the sum spec refused", err)
	}
}
