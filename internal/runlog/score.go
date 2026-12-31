// SPDX-License-Identifier: MIT

package runlog

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/ankit373/hydra/internal/aver"
	"github.com/ankit373/hydra/internal/util"
)

// ErrNoSuchSpan reports a score naming a span the run does not contain.
//
// Refused rather than appended: a score whose span cannot be found is invisible
// to every reader, so accepting it would report success for a verdict nobody
// will ever see.
var ErrNoSuchSpan = errors.New("runlog: no such span in this run")

// ErrBadScore reports a score with no name or a value that is not a number.
var ErrBadScore = errors.New("runlog: a score needs a name and a finite value")

// Score is a verdict on a span: whether the work was right, alongside what it
// cost and how long it took.
//
// It arrives after the span closes, sometimes long after when a test suite is
// what produces it, so it is carried on its own event rather than as a field on
// the span's. The log is append-only, and a verdict must not be able to rewrite
// what the head actually reported.
type Score struct {
	Name    string  `json:"name"`
	Value   float64 `json:"value"`
	Comment string  `json:"comment,omitempty"`

	// Source is who judged: an oracle id, "human", a CI job. A verdict with no
	// provenance cannot be weighed against a disagreeing one.
	Source string `json:"source,omitempty"`

	// Outcome is set only on a "certified" score. Typed, not Meta, which is shed past MaxEventBytes.
	Outcome *aver.Outcome `json:"outcome,omitempty"`
}

// ScoreCertified is the name of the score certified acceptance writes.
const ScoreCertified = "certified"

// MaxCertifiedSteps caps an outcome's steps, so its event stays far under MaxEventBytes.
const MaxCertifiedSteps = 50

// AppendCertified records certified acceptance's outcome on an answer's span:
// value 1 when certified, 0 when not verified, the one-line reason as comment.
func AppendCertified(runID, spanID string, o aver.Outcome) error {
	v := 0.0
	if o.Certified() {
		v = 1
	}
	if n := len(o.Steps); n > MaxCertifiedSteps {
		o.Steps, o.StepsOmitted = o.Steps[:MaxCertifiedSteps:MaxCertifiedSteps], o.StepsOmitted+n-MaxCertifiedSteps
	}
	return AppendScore(runID, spanID, Score{Name: ScoreCertified, Value: v, Comment: o.Line(), Source: "aver", Outcome: &o})
}

// AppendScore records a verdict on an existing span.
//
// The span is looked up first, so an id that does not exist in the run is an
// error the caller can act on rather than a line nothing will ever read.
func AppendScore(runID, spanID string, sc Score) error {
	if strings.TrimSpace(sc.Name) == "" || math.IsNaN(sc.Value) || math.IsInf(sc.Value, 0) {
		return ErrBadScore
	}
	events, err := Load(runID)
	if err != nil {
		return err
	}
	target, ok := findSpan(events, spanID)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoSuchSpan, spanID)
	}
	// A run old enough to score late may be being sealed: hold off the check
	// and delete of its loose log, or the line could go with the file.
	lock, err := util.Lock(util.LockPath(Dir()))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	return New(runID).appendHeld(Event{
		Kind: KindScore, TaskID: target.TaskID, SpanID: target.SpanID,
		Head: target.Head, Model: target.Model, Score: &sc,
	})
}

// findSpan resolves a span id, or a unique prefix of one, to an event that
// carries it. A prefix is accepted because that is what a waterfall row shows.
func findSpan(events []Event, spanID string) (Event, bool) {
	if spanID == "" {
		return Event{}, false
	}
	var hit Event
	var found bool
	for _, e := range events {
		if e.SpanID == "" || e.Kind == KindScore {
			continue
		}
		if e.SpanID == spanID {
			return e, true
		}
		if len(spanID) < len(e.SpanID) && strings.HasPrefix(e.SpanID, spanID) {
			// Ambiguity is refused rather than resolved arbitrarily: attaching
			// a verdict to the wrong span is worse than not attaching it.
			if found && hit.SpanID != e.SpanID {
				return Event{}, false
			}
			hit, found = e, true
		}
	}
	return hit, found
}

// Span returns the event that declares a span, resolving a unique id prefix
// exactly as AppendScore does. Exported so a caller can read what a span
// recorded without reimplementing that resolution.
func Span(events []Event, spanID string) (Event, bool) { return findSpan(events, spanID) }

// ScoresBySpan indexes a run's verdicts by span id, each in append order. One
// pass for the whole run, so joining every span to its verdict stays linear.
func ScoresBySpan(events []Event) map[string][]Score {
	out := map[string][]Score{}
	for _, e := range events {
		if e.Kind == KindScore && e.Score != nil {
			out[e.SpanID] = append(out[e.SpanID], *e.Score)
		}
	}
	return out
}

// Verdict summarises a span's scores. Any non-positive score fails the span:
// aggregating the other way would let one passing check hide a failing one.
// known is false when nothing has judged the span, which is not a pass and must
// never render as one.
func Verdict(scores []Score) (passed, known bool) {
	if len(scores) == 0 {
		return false, false
	}
	for _, sc := range scores {
		if sc.Value <= 0 {
			return false, true
		}
	}
	return true, true
}
