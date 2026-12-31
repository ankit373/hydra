// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"io"
	"os"

	"github.com/mattn/go-isatty"

	"github.com/ankit373/hydra/internal/decide"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/swarm"
	"github.com/ankit373/hydra/internal/trust"
)

// stdoutIsTerminal is a var so a test can ask for the terminal rendering.
var stdoutIsTerminal = func() bool { return isatty.IsTerminal(os.Stdout.Fd()) }

// answerAlone moves everything a dispatch prints to stderr, except the answer,
// which goes to answer. restore puts both back.
func answerAlone(answer io.Writer) (restore func()) {
	prevOut, prevAnswer := stdout, answerOut
	stdout, answerOut = stderr, answer
	return func() { stdout, answerOut = prevOut, prevAnswer }
}

// Verdicts a --json report carries. A check that could not run is never a pass.
const (
	verdictPassed     = "passed"
	verdictFailed     = "failed"
	verdictNotChecked = "not_checked"
)

// dispatchReport is what --json prints. CostUSD covers every model that was asked
// for the answer, rejected tries included, but not what generated checks spent.
type dispatchReport struct {
	Answer  string   `json:"answer"`
	Model   string   `json:"model"`
	CostUSD float64  `json:"cost_usd"`
	Verdict string   `json:"verdict"`
	Reasons []string `json:"reasons,omitempty"` // "<check>: <reason>" behind a verdict that is not passed
	RunID   string   `json:"run_id"`

	Certified  *bool    `json:"certified,omitempty"`  // --certify only
	Confidence *float64 `json:"confidence,omitempty"` // a confidence run only: reached, an estimate
	Target     *float64 `json:"target,omitempty"`
}

func (p *dispatchReport) single(r *dispatch.Result) {
	p.Answer, p.Model, p.CostUSD = r.Output, r.Head.ID, r.CostUSD
}

func (p *dispatchReport) swarm(r *swarm.SwarmResult) {
	p.CostUSD = r.TotalCostUSD
	if r.Winner != nil {
		p.Answer, p.Model = r.Winner.Output, r.Winner.Head.ID
	}
}

func (p *dispatchReport) sprt(r *swarm.SPRTResult) {
	p.Answer, p.CostUSD = r.Trust.Candidate, r.Trust.SpentUSD
	p.Confidence, p.Target = &r.Trust.Confidence, &r.Target
	for _, a := range r.Attempts {
		if a.Status == swarm.StatusOK && trust.TextEquivalence(a.Output, p.Answer) {
			p.Model = a.Head.ID
			break
		}
	}
}

// checked sets the verdict, and the cost of every answer the checks judged.
func (p *dispatchReport) checked(v *verified, esc *decide.OnFail) {
	switch {
	case len(v.failed) > 0:
		p.Verdict, p.Reasons = verdictFailed, v.failed
	case len(v.unchecked) > 0:
		p.Verdict, p.Reasons = verdictNotChecked, v.unchecked
	case len(v.passed) > 0:
		p.Verdict, p.Reasons = verdictPassed, nil
	}
	if answers := esc.Answers(); len(answers) > 1 {
		p.CostUSD = 0
		for _, a := range answers {
			p.CostUSD += a.CostUSD
		}
	}
}

// finish prints the report when a model was asked, and returns err. An exit
// status is a verdict on the answer, so the report still prints beside it.
func (p *dispatchReport) finish(err error) error {
	var status exitStatus
	if p.Model == "" || (err != nil && !errors.As(err, &status)) {
		return err
	}
	if perr := printJSON(p); perr != nil {
		return perr
	}
	return err
}
