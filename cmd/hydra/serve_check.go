// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/decide"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/trust"
)

// servedChecks are the checks a request named in X-Hydra-Check.
type servedChecks struct {
	checks []answerCheck
	gen    genChecks
}

// parseServedChecks builds them before anything routes; a bad pattern is the client's
// mistake. A client is not the local user, so cmd: checks are off.
func parseServedChecks(specs []string, prompt string) (servedChecks, error) {
	var out servedChecks
	for _, s := range specs {
		if s == "gen" {
			out.gen.all = true
			continue
		}
		c, err := checks.Parse(s, prompt, checks.Options{})
		if err != nil {
			return servedChecks{}, fmt.Errorf("%w: %s %q: %w", serve.ErrBadRequest, serve.CheckHeader, s, err)
		}
		out.checks = append(out.checks, newAnswerCheck(c))
	}
	return out, nil
}

func (s servedChecks) named() bool { return len(s.checks) > 0 || s.gen.asked() }

// verifiers are the checks that can judge an answer before it is served, so they join the cascade.
func (s servedChecks) verifiers() []decide.Verifier {
	out := make([]decide.Verifier, 0, len(s.checks))
	for _, c := range s.checks {
		out = append(out, decide.Verifier{Source: c.source, Oracle: c.oracle})
	}
	return out
}

// verdict judges the served answer with every named check. gen runs only now,
// after the answer, and like every check here it reports and never reruns.
func (s servedChecks) verdict(ctx context.Context, g genRun, res *dispatch.Result, prompt string) (result, detail string) {
	var v verified
	esc := &decide.OnFail{Checks: s.verifiers()}
	esc.Judge(ctx, res)
	for _, j := range esc.Verdicts() {
		v.add(j.Check, j.Checked, j.Passed, j.Detail)
	}
	switch {
	case !s.gen.asked():
	case g.kind == "":
		v.add("gen", false, false, "no kind of work: name one with "+serve.TaskClassHeader)
	default:
		g.want = s.gen
		v.addGen(g.check(ctx, res, prompt))
	}
	switch v.status() {
	case groundUnsupported:
		return serve.CheckFailed, v.why()
	case groundNotChecked:
		return serve.CheckNotChecked, v.why()
	}
	return serve.CheckPassed, strings.Join(v.passed, ", ")
}

// Check answers POST /v1/check. A client is not the local user, so cmd: checks are off.
func (r serveRouter) Check(ctx context.Context, c serve.CheckCall) (checks.Verdict, error) {
	v, err := runNamedCheck(ctx, namedCheck{Spec: c.Check, Answer: c.Answer, Source: c.Source, RunID: c.RunID,
		Model: c.Model, Kind: c.Kind, Harness: c.Harness})
	if err != nil {
		return v, fmt.Errorf("%w: %w", serve.ErrBadRequest, err)
	}
	return v, nil
}

// namedCheck is a check on an answer a caller already has. Model and Kind are
// optional; with both, the verdict is filed for that model in Harness.
type namedCheck struct {
	Spec, Answer, Source, RunID string
	Model, Kind, Harness        string
}

// maxModelLen caps a model name a client sent, since the eval set keeps it forever.
const maxModelLen = 128

// runNamedCheck judges the answer, cmd: off, and logs it as a check span, so a
// verdict no head produced still shows in the run. The error is a bad request.
func runNamedCheck(ctx context.Context, c namedCheck) (checks.Verdict, error) {
	model := strings.TrimSpace(c.Model)
	if len(model) > maxModelLen || strings.ContainsAny(model, "\r\n") {
		return checks.Verdict{}, fmt.Errorf("model must be one line of at most %d characters", maxModelLen)
	}
	var domain string
	if c.Kind != "" {
		k, err := trust.ParseKind(c.Kind)
		if err != nil {
			return checks.Verdict{}, err
		}
		domain = k
	}
	v, err := checks.Run(ctx, c.Spec, c.Answer, checks.SourcePrompt(c.Source), checks.Options{})
	if err != nil {
		return v, err
	}
	logCheck(c.RunID, "", v)
	if model != "" && domain != "" && v.Checked {
		_, _ = evalset.Add(evalset.DefaultPath(), checkExample(c, model, domain, v))
	}
	return v, nil
}

// checkExample is the verdict as an eval set example. The question is not
// known, so the task hash falls back to the kind and the check.
func checkExample(c namedCheck, model, domain string, v checks.Verdict) evalset.Example {
	e := evalset.Example{
		Domain: domain, Source: v.Source, Head: model, Harness: c.Harness,
		Candidate: c.Answer, Passed: v.Passed,
	}
	if !v.Passed {
		e.Detail = v.Detail
	}
	e.Config, _ = config.Breadcrumb()
	return e
}

// logCheck files one verdict as a check span in the run.
func logCheck(runID, taskID string, v checks.Verdict) { logCheckMeta(runID, taskID, v, nil) }

// logCheckMeta is logCheck with facts about how the verdict came to be.
func logCheckMeta(runID, taskID string, v checks.Verdict, meta map[string]any) {
	status := serve.CheckPassed
	switch {
	case !v.Checked:
		status = serve.CheckNotChecked
	case !v.Passed:
		status = serve.CheckFailed
	}
	_ = runlog.New(runID).Append(runlog.Event{Kind: runlog.KindCheck, TaskID: taskID, SpanID: runlog.NewSpanID(),
		Status: status, Detail: v.Source + ": " + oneLine(v.Detail), Meta: meta})
}
