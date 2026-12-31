// SPDX-License-Identifier: MIT

package usage

import (
	"encoding/json"

	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/runlog"
)

// MaxRequestParts caps the parts a request event lists, so a wide request
// stays under runlog.MaxEventBytes; Record.PartsOmitted counts the rest.
const MaxRequestParts = 40

// Request is what a KindRequest event carries: the record and its baseline.
type Request struct {
	Record
	NaiveSplit Baseline `json:"naive_split"`
}

// PriceFrom prices with db, or as zero when nothing can price a call.
func PriceFrom(db *pricing.DB) Price {
	if db == nil {
		return func(string, int, pricing.Usage) float64 { return 0 }
	}
	return db.CostForUsage
}

// Finish folds rl's run, only taskID's events when it is set, and appends the
// request event on owner's span through rl. A request with no parts writes nothing.
func Finish(rl *runlog.Logger, taskID string, price Price, owner runlog.Event) error {
	events, err := runlog.Load(rl.RunID())
	if err != nil {
		return err
	}
	if taskID != "" {
		mine := events[:0:0]
		for _, e := range events {
			if e.TaskID == taskID {
				mine = append(mine, e)
			}
		}
		events = mine
	}
	rec := Fold(events)
	if len(rec.Parts) == 0 {
		return nil
	}
	e, err := RequestEvent(rec, NaiveSplit(rec, price), owner)
	if err != nil {
		return err
	}
	return rl.Append(e)
}

// Open declares a split request's span on rl (workflow steps, parallel tasks
// nest under it) and returns its close: the request record, then the span's end.
func Open(rl *runlog.Logger, agent, detail string) func(Price) {
	span := runlog.RequestSpanID(rl.RunID())
	_ = rl.Append(runlog.Event{Kind: runlog.KindTaskStarted, Agent: agent, SpanID: span, Detail: detail})
	return func(price Price) {
		_ = Finish(rl, "", price, runlog.Event{Agent: agent, SpanID: span})
		_ = rl.Append(runlog.Event{Kind: runlog.KindTaskFinished, Agent: agent, SpanID: span})
	}
}

// RequestEvent is owner turned into the request event, parts capped.
func RequestEvent(rec Record, naive Baseline, owner runlog.Event) (runlog.Event, error) {
	if n := len(rec.Parts); n > MaxRequestParts {
		rec.Parts, rec.PartsOmitted = rec.Parts[:MaxRequestParts], n-MaxRequestParts
	}
	raw, err := json.Marshal(Request{Record: rec, NaiveSplit: naive})
	if err != nil {
		return runlog.Event{}, err
	}
	owner.Kind, owner.Request = runlog.KindRequest, raw
	return owner, nil
}

// ReadRequest is the record a request event carries, if it is one.
func ReadRequest(e runlog.Event) (Request, bool) {
	var r Request
	if e.Kind != runlog.KindRequest || json.Unmarshal(e.Request, &r) != nil {
		return Request{}, false
	}
	return r, true
}
