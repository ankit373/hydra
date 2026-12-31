// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/usage"
	"github.com/spf13/cobra"
)

// requestView is what `hyctl trace request` shows, and its --json shape.
type requestView struct {
	RunID string `json:"run_id"`
	// Folded is true when the run wrote no request event and the spans were folded here.
	Folded  bool            `json:"folded"`
	Request usage.Request   `json:"request"`
	Routes  []*runlog.Route `json:"routes"`
}

func cmdTraceRequest() *cobra.Command {
	var last, jsonOut bool
	cmd := &cobra.Command{
		Use:   "request [--last | run-id]",
		Short: "Show what one request cost: each part's model, task type, tokens, check and routing",
		Long: `hyctl trace request prints the record of one request: which model each part
went to and why, its task type, tokens and cost, and which check ran on it or
"not checked". With no run id, or with --last, it reads the newest run.

The record is written when a request ends. A run that never wrote one (killed,
or older than the record) is folded from its spans, and the output says so.
The full-prompt figure is an estimate: what the request would have cost if
every call had been sent the whole request's input. Nobody ran that, so it is
labelled as one.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if last && len(args) == 1 {
				return errors.New("give a run id or --last, not both")
			}
			runID, err := resolveRunID(args)
			if err != nil {
				return err
			}
			v, err := loadRequestView(runID)
			if err != nil {
				return err
			}
			if jsonOut {
				raw, err := json.MarshalIndent(v, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			renderRequest(v)
			return nil
		},
	}
	cmd.Flags().BoolVar(&last, "last", false, "the newest run (the default)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")
	return cmd
}

// loadRequestView reads the run's newest request event, else folds its spans.
func loadRequestView(runID string) (requestView, error) {
	events, err := runlog.Load(runID)
	if err != nil {
		return requestView{}, err
	}
	if len(events) == 0 {
		return requestView{}, fmt.Errorf("run %s has no events", runID)
	}
	v := requestView{RunID: runID}
	found := false
	for _, e := range events {
		if r, ok := usage.ReadRequest(e); ok {
			v.Request, found = r, true
		}
	}
	if !found {
		rec := usage.Fold(events)
		v.Folded = true
		v.Request = usage.Request{Record: rec, NaiveSplit: usage.NaiveSplit(rec, usage.PriceFrom(pricing.Load()))}
	}
	routes := map[string]*runlog.Route{}
	for _, e := range events {
		if e.Kind == runlog.KindRoute && e.Route != nil {
			routes[e.SpanID] = e.Route
		}
	}
	for _, id := range v.Request.RouteSpans {
		if r := routes[id]; r != nil {
			v.Routes = append(v.Routes, r)
		}
	}
	return v, nil
}

func renderRequest(v requestView) {
	r := v.Request
	fmt.Fprintf(stdout, "\n  %s %s\n", dimStyle.Render("Request"), cortexStyle.Render(v.RunID))
	if v.Folded {
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("no request record was written (killed or older run); folded from its spans"))
	}

	fmt.Fprintf(stdout, "\n  %s\n", cortexStyle.Render("Parts"))
	fmt.Fprintf(stdout, "    %-14s %-28s %8s %7s %8s %10s  %s\n", "task type", "model", "in", "out", "cached", "cost", "check")
	for _, p := range r.Parts {
		kind, model := p.KindOfWork, p.Model
		if kind == "" {
			kind = "unknown"
		}
		if model == "" {
			model = p.Head
		}
		if p.AnswerCacheHit {
			model += " (answer cache)"
		}
		fmt.Fprintf(stdout, "    %-14s %-28s %8d %7d %8d %10s  %s\n",
			truncLabel(kind, 14), truncLabel(model, 28), p.In, p.Out, p.CacheRead, fmt.Sprintf("$%.6f", p.USD), p.Check)
	}
	if r.PartsOmitted > 0 {
		fmt.Fprintf(stdout, "    %s\n", dimStyle.Render(fmt.Sprintf("and %d more parts, counted in the totals", r.PartsOmitted)))
	}

	fmt.Fprintf(stdout, "\n  %s\n", cortexStyle.Render("Routing"))
	if len(v.Routes) == 0 {
		fmt.Fprintf(stdout, "    %s\n", dimStyle.Render("no routing decision recorded (a pinned model, or nothing was ranked)"))
	}
	for _, rt := range v.Routes {
		line := "tried " + rt.FirstHead + " first"
		if rt.RunnerUp != "" {
			line += ", runner-up " + rt.RunnerUp
		}
		fmt.Fprintf(stdout, "    %s\n", line)
		for _, c := range rt.Candidates {
			gate := c.Gate
			if gate == "" {
				gate = "not checked by the router"
			}
			fmt.Fprintf(stdout, "      %-28s %-26s P(correct) %3d%%  evidence %4d  $%.6f\n",
				truncLabel(c.Head, 28), gate, c.Effective, c.InDomain, c.CostUSD)
		}
	}

	t := r.Total
	fmt.Fprintf(stdout, "\n  %s\n", cortexStyle.Render("Totals"))
	est := ""
	if t.Estimated {
		est = " (includes estimated tokens)"
	}
	fmt.Fprintf(stdout, "    %d calls · %d tokens in, %d out · $%.6f%s\n", t.Calls, t.In, t.Out, t.USD, est)
	if r.AnswerCacheHits > 0 {
		fmt.Fprintf(stdout, "    %d answered from the answer cache, no spend\n", r.AnswerCacheHits)
	}
	b := r.NaiveSplit
	fmt.Fprintf(stdout, "\n  %s\n", cortexStyle.Render("Estimate, not measured"))
	fmt.Fprintf(stdout, "    if %s: %d tokens in, $%.6f\n", b.Assumption, b.In, b.USD)
	fmt.Fprintf(stdout, "    saved %d input tokens, $%.6f (negative means the split cost more)\n\n", b.SavedIn, b.SavedUSD)
}
