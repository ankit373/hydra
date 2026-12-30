// SPDX-License-Identifier: MIT

package trust

import (
	"errors"

	"github.com/ankit373/hydra/internal/reliability"
	"github.com/ankit373/hydra/internal/stats"
)

// PastRuns is what became of a domain's ensemble runs: the confidence each stopped at,
// before any correction, and whether its answer held up. Runs with no outcome yet, and
// runs logged before the uncorrected confidence was kept, are left out.
func PastRuns(logPath, appliedPath, domain string) ([]reliability.Observation, error) {
	outcomes, err := appliedOutcomes(appliedPath)
	if len(outcomes) == 0 {
		return nil, err
	}
	runs, runsErr := LoadRuns(logPath) // what it read before an error still counts
	var out []reliability.Observation
	for _, r := range runs {
		o := outcomes[r.SpanID]
		if r.RawConf == 0 || o == OutcomeUnknown || Domain(r.Domain) != Domain(domain) {
			continue
		}
		out = append(out, reliability.Observation{Predicted: r.RawConf, Correct: o == OutcomeCorrect, Ref: r.SpanID})
	}
	return out, errors.Join(err, runsErr)
}

// WithHistory starts every answer from how often these sources were right at this kind
// of work instead of even odds, and lowers a confidence that reached the target to what
// past runs that got there were worth. past is PastRuns; it may be empty.
func WithHistory(past []reliability.Observation) RunOption {
	return func(c *runConfig) { c.history, c.past = true, past }
}

// StartAtMost caps the starting probability WithHistory gives, for a caller that
// already holds a lower one for this task.
func StartAtMost(p float64) RunOption {
	return func(c *runConfig) { c.startMost = p }
}

// startLogOdds is where an answer starts before any vote on it. It is even odds unless
// the record is clear of them on one side: above, when these sources' own answers were
// mostly right, and below, when even the answers their runs ended on were mostly wrong.
func startLogOdds(cal *Calibrator, sources []Source, domain string) float64 {
	r := cal.record(sources, domain)
	if r.n == 0 {
		return 0
	}
	if ended := (r.right + 1) / (r.n + 2); ended < 0.5 {
		return logit(ended)
	}
	// Wilson's lower bound, so a short record earns little. The votes of one run share
	// its outcome, so the longest single record is the sample size.
	lo, _, err := stats.Wilson(int(r.own/r.n*r.longest), int(r.longest), stats.Z95)
	if err != nil || lo <= 0.5 {
		return 0
	}
	return logit(lo)
}

// domainRecord is the verdicts of a set of sources in one domain.
type domainRecord struct {
	n       float64 // all of them
	right   float64 // on an answer that was right
	own     float64 // on a right answer the source stood behind: a floor under how often its own is
	longest float64 // the most any one source has
}

func (c *Calibrator) record(sources []Source, domain string) domainRecord {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var r domainRecord
	for _, s := range sources {
		conf := c.store[keyFor(s.ID, domain)]
		if conf == nil {
			continue
		}
		r.n += conf.observations()
		r.right += conf.TP + conf.FN - 2*laplacePrior
		r.own += conf.TP - laplacePrior
		r.longest = max(r.longest, conf.observations())
	}
	return r
}

// tighten returns the function that lowers a confidence which reached target to how
// often past runs that reached it were right. It never raises one: below the target
// those runs had asked every source, and this one may not have.
func tighten(past []reliability.Observation, target float64) func(conf float64) float64 {
	var reached []reliability.Observation
	for _, o := range past {
		if o.Predicted >= target {
			reached = append(reached, o)
		}
	}
	c, err := fitCorrection(reached, asStated)
	if err != nil {
		return func(conf float64) float64 { return conf } // too few outcomes to say
	}
	return func(conf float64) float64 {
		if conf < target {
			return conf
		}
		return min(conf, c.apply(conf))
	}
}
