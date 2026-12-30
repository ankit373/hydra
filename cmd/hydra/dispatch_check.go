// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/decide"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/ground"
	"github.com/ankit373/hydra/internal/oracle"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/trust"
)

// answerCheck is one parsed --check, built before anything routes.
type answerCheck struct {
	oracle oracle.Oracle
	source string
	ground *ground.Oracle // set for ground only, whose spans and "not checked" print apart
	claims bool           // a --source-only claims check, which decides whether the answer is shown
}

// parseChecks builds every --check, refusing a bad one before anything routes.
// The gen checks come back apart: they are written only once the answer exists.
func parseChecks(specs []string, prompt string) ([]answerCheck, genChecks, error) {
	checks := make([]answerCheck, 0, len(specs))
	var gen genChecks
	for _, s := range specs {
		isGen, err := gen.parseGen(s)
		if !isGen {
			var c answerCheck
			c, err = parseCheck(s, prompt)
			checks = append(checks, c)
		}
		if err != nil {
			return nil, genChecks{}, fmt.Errorf("--check %q: %w", s, err)
		}
	}
	return checks, gen, nil
}

// parseCheck builds one check the local user typed, so cmd: checks are allowed.
func parseCheck(spec, prompt string) (answerCheck, error) {
	c, err := checks.Parse(spec, prompt, checks.Options{Cmd: true})
	return newAnswerCheck(c), err
}

func newAnswerCheck(c checks.Check) answerCheck {
	return answerCheck{oracle: c.Oracle, source: c.Source, ground: c.Ground}
}

// checkRule sets every check as opts' escalation hook: a real fail asks up to
// max stronger heads, a check that could not run asks none.
func checkRule(opts *dispatch.Options, checks []answerCheck, max int) *decide.OnFail {
	esc := &decide.OnFail{Max: max}
	for _, c := range checks {
		esc.Checks = append(esc.Checks, decide.Verifier{Source: c.source, Oracle: c.oracle})
	}
	if len(checks) == 0 {
		return esc
	}
	opts.Escalate = esc.Judge
	// The rerun sees the rejected answer, which must never be cached.
	if max > 0 {
		opts.Retry, opts.NoCache = dispatch.RetryPrompt, true
	}
	return esc
}

// verified sums up the served answer's checks. A check that could not run is
// never a pass, so one alone keeps the answer from counting as verified.
type verified struct {
	failed, unchecked []string // "<check>: <reason>"
	passed            []string // check names
}

func (v *verified) add(check string, checked, passed bool, detail string) {
	switch {
	case !checked:
		v.unchecked = append(v.unchecked, check+": "+oneLine(detail))
	case !passed:
		v.failed = append(v.failed, check+": "+oneLine(detail))
	default:
		v.passed = append(v.passed, check)
	}
}

// addGen adds every generated check's verdict, or one not checked when none could be written.
func (v *verified) addGen(o genOutcome) {
	if o.err != nil {
		v.add("gen", false, false, genWhy(o.err))
		return
	}
	for _, x := range o.results {
		detail := x.Verdict.Detail
		if !x.Checked() {
			detail = genWhy(x.Err)
		}
		v.add(x.Spec.Check(), x.Checked(), x.Verdict.Passed, detail)
	}
}

// status is the --require-pass exit code, the same ones `hyctl oracle ground` uses.
func (v verified) status() exitStatus {
	switch {
	case len(v.failed) > 0:
		return groundUnsupported
	case len(v.unchecked) > 0:
		return groundNotChecked
	}
	return 0
}

// why is the reason behind status: the failures, else the checks that could not run.
func (v verified) why() string {
	if len(v.failed) > 0 {
		return strings.Join(v.failed, "; ")
	}
	return strings.Join(v.unchecked, "; ")
}

// report is the last line of a dispatch whose answer failed or was not checked.
func (v verified) report() {
	if why := v.why(); why != "" {
		fmt.Fprintf(stdout, "  %s\n\n", warnStyle.Render("not verified: "+why))
	}
}

// runChecks reports and files every answer esc judged, the served one r last,
// and adds the served answer's verdicts to v. It never fails the dispatch.
func runChecks(ctx context.Context, checks []answerCheck, esc *decide.OnFail, r *dispatch.Result, prompt, enum, domain, runID string, v *verified) {
	if len(checks) == 0 {
		return
	}
	// A cached answer is served without reaching the hook, so it is judged here.
	if len(esc.Answers()) == 0 {
		esc.Judge(ctx, r)
	}
	served := esc.Verdicts()[len(esc.Verdicts())-len(checks):]
	for k, c := range checks {
		v.add(c.source, served[k].Checked, served[k].Passed, served[k].Detail)
	}
	cal, err := trust.New(trust.DefaultPath())
	if err != nil {
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("calibration: "+err.Error()))
		return
	}
	// Judge appends one verdict per check per answer, in order.
	answers, verdicts := esc.Answers(), esc.Verdicts()
	for i, a := range answers {
		vs := verdicts[i*len(checks) : (i+1)*len(checks)]
		served := i == len(answers)-1
		if served {
			printVerdicts(cal, checks, vs, domain)
		} else {
			printRejected(a.Head.ID, vs)
		}
		fileAnswer(cal, checks, vs, a, prompt, enum, domain, runID)
	}
	if len(answers) > 1 {
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf("served %s after %d stronger head(s)", r.Head.ID, len(answers)-1)))
	}
	if why := esc.Unasked(); why != "" {
		for _, g := range r.Gates {
			if g.Code == dispatch.GateCostCeiling {
				why += "; " + g.Head + ": " + g.Detail
			}
		}
		fmt.Fprintf(stdout, "  %s\n\n", warnStyle.Render("no rerun: "+why))
	}
}

// printVerdicts prints the served answer's verdicts, each with its calibrated strength.
func printVerdicts(cal *trust.Calibrator, checks []answerCheck, vs []decide.Judged, domain string) {
	for k, c := range checks {
		j := vs[k]
		if !j.Checked {
			printNotChecked(c.source, errors.New(j.Detail))
			continue
		}
		v := oracle.Verdict{Passed: j.Passed, Detail: j.Detail}
		measured, why := oracle.Measured(cal, c.source, domain)
		llr := oracle.LLR(cal, c.source, domain, v)
		// The served answer is the last one judged, so Last holds its spans.
		if c.ground != nil {
			printGrounding(c.source, c.ground.Last, v, measured, why, llr)
		} else {
			printCheck(c.source, v, measured, why, llr)
		}
	}
}

// printRejected is one line per answer a failed check passed over.
func printRejected(head string, vs []decide.Judged) {
	for _, j := range vs {
		if j.Checked && !j.Passed {
			fmt.Fprintf(stdout, "\n  %s  %s  %s\n", warnStyle.Render("REJECTED"), head,
				dimStyle.Render(j.Check+": "+oneLine(j.Detail)))
			return
		}
	}
}

// fileAnswer scores one judged answer's span, files its verdicts and example,
// and trains the head that wrote it, so a failure counts against that head.
func fileAnswer(cal *trust.Calibrator, checks []answerCheck, vs []decide.Judged, a *dispatch.Result, prompt, enum, domain, runID string) {
	var sources, failed []string
	passed := true
	for k, c := range checks {
		j := vs[k]
		if !j.Checked {
			continue
		}
		name := "oracle"
		if c.ground != nil {
			name = "grounding"
		}
		var spanEv runlog.Event // a cached answer has no span of its own to score
		if a.SpanID != "" {
			ev, err := scoreVerdict(runID, a.SpanID, name, c.source, j.Passed, j.Detail)
			if err != nil {
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("span score: "+err.Error()))
			}
			spanEv = ev
		}
		fileVerdict(spanEv, evalset.Verdict{
			CandidateHash: candidateHash(a.Output), Domain: domain, Check: c.source, Passed: j.Passed, Detail: j.Detail,
		})
		if a.SpanID == "" {
			continue // no head ran, so there is no example to file or head to train
		}
		sources, passed = append(sources, c.source), passed && j.Passed
		if !j.Passed {
			failed = append(failed, c.source+": "+j.Detail)
		}
	}
	if len(sources) == 0 {
		return // nothing was checked, so there is no verdict to keep
	}
	fileExample(evalset.Example{
		Task: prompt, Domain: domain, Source: strings.Join(sources, ","),
		Head: a.Head.ID, Harness: a.Harness, Enum: enum, Tier: rank.UITier(a.Head),
		Candidate: a.Output, Passed: passed, Detail: strings.Join(failed, "; "),
	})
	// The answer is the head's implicit claim of correctness, as hyctl edit records it.
	_ = cal.Update(a.Head.ID, domain, true, trust.OutcomeFor(passed))
}

// fileExample adds a verdict to the eval corpus. Reported, never fatal: losing
// the example must not fail the verification that produced it.
func fileExample(e evalset.Example) {
	added, err := addExample(e)
	switch {
	case err != nil:
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("eval set: "+err.Error()))
	case added:
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("recorded to the eval set"))
	}
}

// addExample is the one write of a verdict to the corpus, with the config breadcrumb.
func addExample(e evalset.Example) (bool, error) {
	e.Config, _ = config.Breadcrumb()
	return evalset.Add(evalset.DefaultPath(), e)
}

// printCheck prints a pass or fail and its calibrated strength, or why none is stated.
func printCheck(src string, v oracle.Verdict, measured bool, why string, llr float64) {
	status := cortexStyle.Render("PASS")
	if !v.Passed {
		status = warnStyle.Render("FAIL")
	}
	fmt.Fprintf(stdout, "\n  %s  %s\n", status, dimStyle.Render(src))
	if v.Detail != "" {
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(v.Detail))
	}
	if measured {
		fmt.Fprintf(stdout, "  calibrated evidence  %+.3f nats\n\n", llr)
		return
	}
	fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render("insufficient evidence to state a strength: "+why))
}
