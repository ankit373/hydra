// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/decide"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/oracle"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/trust"
)

// serveVerifiers builds each class's checks from [[serve.verifiers]]. The first
// bad entry stops startup by its position, so nothing binds on a check that cannot run.
func serveVerifiers(entries []config.ServeVerifier) (map[string][]decide.Verifier, error) {
	byClass := map[string][]decide.Verifier{}
	for i, e := range entries {
		class, v, err := serveVerifier(e)
		if err != nil {
			return nil, fmt.Errorf("[[serve.verifiers]] entry %d: %w", i+1, err)
		}
		for _, have := range byClass[class] {
			if have.Source == v.Source {
				return nil, fmt.Errorf("[[serve.verifiers]] entry %d: class %s already has %s", i+1, class, v.Source)
			}
		}
		byClass[class] = append(byClass[class], v)
	}
	return byClass, nil
}

func serveVerifier(e config.ServeVerifier) (string, decide.Verifier, error) {
	class, err := trust.TaskClass(e.Class)
	if err != nil {
		return "", decide.Verifier{}, err
	}
	if e.Kind != "match" {
		return "", decide.Verifier{}, fmt.Errorf("unknown kind %q; the one kind is match", e.Kind)
	}
	if strings.TrimSpace(e.ID) == "" {
		return "", decide.Verifier{}, errors.New("no id, which names the verifier's calibration key")
	}
	var labels []string
	if e.Labels != "" {
		if labels, err = checks.ReadLabels(configRelative(e.Labels)); err != nil {
			return "", decide.Verifier{}, err
		}
	}
	o, err := oracle.NewMatch(e.ID, labels, e.Pattern)
	if err != nil {
		return "", decide.Verifier{}, err
	}
	return class, decide.Verifier{Source: o.Source, Oracle: o}, nil
}

// configRelative reads a relative path as config.toml's neighbour, not the
// server's working directory, which differs under launchd or another shell.
func configRelative(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(config.Dir(), path)
}

// escalation is one request's cascade and every answer it judged, in order.
type escalation struct {
	cascade *decide.Cascade
	results []*dispatch.Result
	task    string // the request's last user turn, filed with each judged answer
}

// escalationFor is set up only for a buffered, tool-free request ordered by an objective
// whose class has a verifier, or that named one (named); every other request dispatches
// exactly as before. A tool call has no text a verifier could read.
func (r serveRouter) escalationFor(ev *serve.Evidence, req serve.Request, opts *dispatch.Options, named []decide.Verifier) *escalation {
	if ev == nil || req.OnEvent != nil || len(req.Tools) > 0 || opts.Objective == "" {
		return nil
	}
	verifiers := slices.Clone(r.verifiers[ev.TaskClass])
	for _, n := range named {
		// One source counted twice would double its evidence.
		if !slices.ContainsFunc(verifiers, func(v decide.Verifier) bool { return v.Source == n.Source }) {
			verifiers = append(verifiers, n)
		}
	}
	if len(verifiers) == 0 {
		return nil
	}
	// The whole cascade, its first head included, spends within one ceiling:
	// dispatch asks each further head only within what the earlier ones left.
	if opts.MaxCostUSD <= 0 {
		opts.MaxCostUSD, opts.MaxCostSource = servePolicyCeiling()
	}
	e := &escalation{cascade: &decide.Cascade{
		Target:         trust.Target{Confidence: r.confidence, MaxCostUSD: opts.MaxCostUSD},
		MaxEscalations: r.maxEscalations,
		Cal:            r.cal,
		Domain:         ev.TaskClass,
		Verifiers:      verifiers,
		// A head's score is a prior, often a catalogue guess: only a verdict accepts.
		NeedsVerdict: true,
	}, task: lastUserTurn(req.Messages)}
	// An answer escalated past, or served unaccepted, must never be cached.
	opts.Escalate, opts.NoCache = e.judge, true
	return e
}

func (e *escalation) judge(ctx context.Context, res *dispatch.Result) (bool, string) {
	e.results = append(e.results, res)
	next, reason := e.cascade.Judge(ctx, decide.Answer{
		Text:    res.Output,
		PPass:   float64(res.Scores[res.Head.ID].Effective) / 100,
		CostUSD: res.CostUSD,
	})
	e.file(res, e.cascade.Rulings(len(e.results)-1))
	// No objective means the quota governor routed this, and under its pressure escalations freeze.
	return next && res.Objective != "", reason
}

// file adds one judged answer to the eval corpus under the served class.
// A cached answer has no head that ran, and no verdict means nothing to keep.
func (e *escalation) file(res *dispatch.Result, rulings []decide.Ruling) {
	if res.SpanID == "" || len(rulings) == 0 {
		return
	}
	var sources, failed []string
	passed := true
	for _, r := range rulings {
		sources, passed = append(sources, r.Source), passed && r.Passed
		if !r.Passed {
			failed = append(failed, r.Source+": "+r.Detail)
		}
	}
	_, err := addExample(evalset.Example{
		Task: e.task, Domain: e.cascade.Domain, Source: strings.Join(sources, ","),
		Head: res.Head.ID, Harness: res.Harness, Tier: rank.UITier(res.Head),
		Candidate: res.Output, Passed: passed, Detail: strings.Join(failed, "; "),
	})
	if err != nil {
		log.Printf("eval set: %v", err)
	}
}

// lastUserTurn is the instruction a served answer replies to.
func lastUserTurn(msgs []executor.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return msgs[i].Content
		}
	}
	return ""
}

// served is the answer the cascade chose, which need not be the last one asked.
func (e *escalation) served() *dispatch.Result {
	return e.results[e.cascade.Outcome().Index]
}
