// SPDX-License-Identifier: MIT

// Package usage folds a request's run-log spans into one usage and cost
// record, so every reader computes a request's totals the same way.
package usage

import "github.com/ankit373/hydra/internal/runlog"

// NotChecked is a part's Check when no verdict was recorded on its span.
const NotChecked = "not checked"

// Part is one model call, or one answer served from the answer cache.
type Part struct {
	SpanID string `json:"span_id"`
	TaskID string `json:"task_id,omitempty"`
	Head   string `json:"head,omitempty"`
	Model  string `json:"model,omitempty"`
	Tier   int    `json:"tier,omitempty"`
	// KindOfWork is the span's task type; empty means unknown, not code.
	KindOfWork string `json:"kind_of_work,omitempty"`
	// Check is the source of the verdict on this span, or NotChecked.
	Check string `json:"check"`

	In         int `json:"in"`
	Out        int `json:"out"`
	CacheRead  int `json:"cache_read,omitempty"`
	CacheWrite int `json:"cache_write,omitempty"`

	AnswerCacheHit bool    `json:"answer_cache_hit,omitempty"`
	USD            float64 `json:"usd"`
	Estimated      bool    `json:"estimated,omitempty"`
}

// Total sums parts. Estimated means at least one summed part's tokens were.
type Total struct {
	Calls      int     `json:"calls"`
	In         int     `json:"in"`
	Out        int     `json:"out"`
	CacheRead  int     `json:"cache_read,omitempty"`
	CacheWrite int     `json:"cache_write,omitempty"`
	USD        float64 `json:"usd"`
	Estimated  bool    `json:"estimated,omitempty"`
}

// Record is one request: run id plus task id, its parts in log order, and totals.
type Record struct {
	RunID  string `json:"run_id"`
	TaskID string `json:"task_id,omitempty"`
	Parts  []Part `json:"parts"`
	// PartsOmitted counts parts past MaxRequestParts; totals still include them.
	PartsOmitted int `json:"parts_omitted,omitempty"`
	// RouteSpans are the spans holding each routing decision, referenced rather than copied.
	RouteSpans []string `json:"route_spans,omitempty"`
	// AnswerCacheHits counts parts answered from cache; they are not calls.
	AnswerCacheHits int              `json:"answer_cache_hits,omitempty"`
	ByModel         map[string]Total `json:"by_model"`
	Total           Total            `json:"total"`
}

// Fold builds the record for one request's events, in file order.
func Fold(events []runlog.Event) Record {
	checks := map[string]string{}
	domains := map[string]string{}
	var routes []string
	for _, e := range events {
		switch {
		case e.Kind == runlog.KindScore && e.Score != nil:
			checks[e.SpanID] = e.Score.Source
		case e.Kind == runlog.KindRoute:
			routes = append(routes, e.SpanID)
			if e.Domain != "" {
				domains[e.TaskID] = e.Domain
			}
		}
	}

	rec := Record{ByModel: map[string]Total{}, RouteSpans: routes}
	tasks := map[string]bool{}
	for _, e := range events {
		if rec.RunID == "" {
			rec.RunID = e.RunID
		}
		if !isPart(e) {
			continue
		}
		p := part(e, checks, domains)
		rec.Parts = append(rec.Parts, p)
		tasks[p.TaskID] = true
		if p.AnswerCacheHit {
			rec.AnswerCacheHits++
			continue
		}
		key := p.Model
		if key == "" {
			key = p.Head
		}
		rec.ByModel[key] = add(rec.ByModel[key], p)
		rec.Total = add(rec.Total, p)
	}
	if len(tasks) == 1 {
		rec.TaskID = rec.Parts[0].TaskID
	}
	return rec
}

// isPart is a call that reached a head, or an answer the cache served. A
// failed call is a part too: a retry spends on both.
func isPart(e runlog.Event) bool {
	switch e.Kind {
	case runlog.KindDispatchFinished, runlog.KindAttempt, runlog.KindSample, runlog.KindCacheHit:
		return true
	case runlog.KindError:
		return e.Status == "failed"
	}
	return false
}

func part(e runlog.Event, checks, domains map[string]string) Part {
	p := Part{
		SpanID: e.SpanID, TaskID: e.TaskID, Head: e.Head, Model: e.Model, Tier: e.Tier,
		KindOfWork: e.Domain, Check: NotChecked,
		AnswerCacheHit: e.Kind == runlog.KindCacheHit,
	}
	if p.KindOfWork == "" {
		p.KindOfWork = domains[e.TaskID]
	}
	if src, ok := checks[e.SpanID]; ok && src != "" {
		p.Check = src
	}
	if p.AnswerCacheHit {
		return p
	}
	p.In, p.Out = e.InputTokens, e.OutputTokens
	p.CacheRead, p.CacheWrite = e.CacheReadTokens, e.CacheWriteTokens
	p.USD = e.CostUSD
	p.Estimated, _ = e.Meta["tokens_estimated"].(bool)
	return p
}

func add(t Total, p Part) Total {
	t.Calls++
	t.In += p.In
	t.Out += p.Out
	t.CacheRead += p.CacheRead
	t.CacheWrite += p.CacheWrite
	t.USD += p.USD
	t.Estimated = t.Estimated || p.Estimated
	return t
}
