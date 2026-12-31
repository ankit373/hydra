// SPDX-License-Identifier: MIT

package ope

import (
	"errors"
	"fmt"
	"math"

	"github.com/ankit373/hydra/internal/stats"
)

// Counterfactual evaluation answers "what would this other routing policy have
// cost, and how often would it have been right" from logs the current policy
// produced, without running it.
//
// It only works where the logged policy had some chance of taking the action
// the evaluated policy would take. Where it had none, the question is not hard
// but *unidentifiable*: no amount of data answers it. Returning a confident
// number there is the failure mode this package exists to prevent, so
// Evaluate refuses instead.

// ErrInsufficientSupport reports that the logged policy did not explore enough
// of what the evaluated policy would do. The estimate is refused rather than
// returned wide: a number with a huge interval still gets read as a number.
var ErrInsufficientSupport = errors.New("ope: the log does not support this policy")

// ErrNoPropensity reports that no row carried a usable propensity at all. That
// is a different diagnosis from no overlap, and it has a different remedy:
// these rows predate propensity logging, so no policy is evaluable against
// them and no setting changes that retroactively.
var ErrNoPropensity = errors.New("ope: no row carries a usable propensity")

// DefaultLevel is the reported confidence level.
const DefaultLevel = 0.95

// DefaultMinESS is the smallest effective sample size that still yields an
// answer. Below roughly this many effective observations the bootstrap is
// describing a handful of rows, however many were logged.
const DefaultMinESS = 10

// DefaultBootstrap is the resample count. 2000 is enough for a stable
// percentile interval at two decimal places and costs milliseconds.
const DefaultBootstrap = 2000

// maxUnsupported is the share of requests the log may say nothing about before an
// estimate is refused. It bounds how far a pass rate can be off for that reason.
const maxUnsupported = 0.01

// CounterfactualSample is one logged decision plus what the evaluated policy
// would have done in the same context.
type CounterfactualSample struct {
	// Value is the observed outcome, cost in dollars, or 1/0 for success.
	Value float64

	// LoggedProb is π_behaviour(a|x): the probability the router actually
	// assigned to the action it took. This is `act_prob` on the dispatch row.
	LoggedProb float64

	// TargetProb is π_target(a|x): the probability the evaluated policy would
	// have taken that same action. 0 means it would have done something else,
	// so the row carries no information about the target policy, but it still
	// counts toward the support diagnostics, which is the point.
	TargetProb float64
}

// Options configures Evaluate. The zero value is usable and means the defaults.
type Options struct {
	Level     float64 // confidence level; 0 means DefaultLevel
	ClipAt    float64 // weight cap; 0 or less means none, since a cap biases the estimate
	MinESS    float64 // refuse below this; 0 means DefaultMinESS
	MinRows   int     // refuse below this many usable rows; 0 means no floor
	Bootstrap int     // resamples; 0 means DefaultBootstrap
	Seed      uint64  // fixed so the same log gives the same interval twice
	PassRate  bool    // values are 1 or 0, so the interval is Wilson's, not the bootstrap's
}

// Estimate is an off-policy estimate with the diagnostics needed to decide
// whether to believe it.
type Estimate struct {
	Mean  float64 `json:"mean"`
	Lo    float64 `json:"lo"`
	Hi    float64 `json:"hi"`
	Level float64 `json:"level"`

	// N is rows with a usable probability pair; Supporting is the subset the
	// evaluated policy would actually have taken. The gap between them is how
	// much of the log the question ignores.
	N          int `json:"n"`
	Supporting int `json:"supporting"`
	Skipped    int `json:"skipped"`
	Clipped    int `json:"clipped"`

	// ESS is the effective sample size, (Σw)²/Σw². It is the honest count: a
	// thousand rows dominated by one weight are worth about one observation.
	ESS float64 `json:"ess"`

	// MeanWeight is Σw/N before clipping, 1 on average when every request had a
	// chance of the evaluated policy's pick. Unsupported is the share that had none.
	MeanWeight  float64 `json:"mean_weight"`
	Unsupported float64 `json:"unsupported"`

	// Method names the estimator and the variance control actually applied, so
	// a reader is never left guessing whether clipping was in effect.
	Method string `json:"method"`
}

// Evaluate estimates the mean outcome under the evaluated policy.
//
// Self-normalised inverse propensity scoring with a percentile bootstrap
// interval, or Wilson's for a pass rate. Self-normalised because plain
// Horvitz-Thompson can leave the range of the observed values entirely when
// weights are large; percentile bootstrap because the weighted mean's sampling
// distribution is skewed enough that a symmetric normal interval understates the
// upper tail.
func Evaluate(samples []CounterfactualSample, opts Options) (Estimate, error) {
	level := opts.Level
	if level <= 0 || level >= 1 {
		level = DefaultLevel
	}
	minESS := opts.MinESS
	if minESS <= 0 {
		minESS = DefaultMinESS
	}
	resamples := opts.Bootstrap
	if resamples <= 0 {
		resamples = DefaultBootstrap
	}
	clip := opts.ClipAt
	if clip <= 0 {
		clip = math.Inf(1)
	}

	est := Estimate{Level: level}
	var (
		values     []float64
		weights    []float64
		sum, sumSq float64 // of the weights before clipping
	)
	for _, s := range samples {
		if !(s.LoggedProb > 0 && s.LoggedProb <= 1) || isNaN(s.Value) ||
			s.TargetProb < 0 || s.TargetProb > 1 || isNaN(s.TargetProb) {
			est.Skipped++
			continue
		}
		est.N++
		if s.LoggedProb == 1 {
			est.Unsupported += 1 - s.TargetProb // the router could not have picked anything else
		}
		if s.TargetProb == 0 {
			continue // in the log, but not on this policy's path
		}
		w := s.TargetProb / s.LoggedProb
		sum += w
		sumSq += w * w
		if w > clip {
			w = clip
			est.Clipped++
		}
		est.Supporting++
		values = append(values, s.Value)
		weights = append(weights, w)
	}

	if est.N == 0 {
		if est.Skipped == 0 {
			return est, fmt.Errorf("%w: there are no rows to evaluate", ErrNoPropensity)
		}
		return est, fmt.Errorf("%w: all %d rows were skipped, so nothing can be evaluated against them",
			ErrNoPropensity, est.Skipped)
	}
	est.MeanWeight = sum / float64(est.N)
	est.Unsupported /= float64(est.N)
	// ESS alone lets a handful of evenly weighted rows through, which is too few
	// for a pass rate however even their weights are.
	if est.N < opts.MinRows {
		return est, fmt.Errorf("%w: %d usable rows is below the floor of %d",
			ErrInsufficientSupport, est.N, opts.MinRows)
	}
	if len(weights) == 0 {
		return est, fmt.Errorf("%w: none of the %d usable rows took an action this policy would take",
			ErrInsufficientSupport, est.N)
	}
	est.ESS = effectiveSampleSize(weights)
	if est.ESS < minESS {
		return est, fmt.Errorf("%w: effective sample size %.1f is below %.0f, %d rows overlap but the weights concentrate on too few",
			ErrInsufficientSupport, est.ESS, minESS, est.Supporting)
	}

	if err := checkSupport(est, sumSq/sum); err != nil {
		return est, err
	}

	var err error
	if est.Mean, err = stats.WeightedMeanAll(values, weights); err != nil {
		return est, err
	}
	if opts.PassRate {
		est.Method = "self-normalized IPS, Wilson interval on the effective sample size"
		est.Lo, est.Hi, err = passRateInterval(values, weights, est.Mean, est.ESS, level)
	} else {
		est.Method = "self-normalized IPS, percentile bootstrap"
		est.Lo, est.Hi, err = bootstrapInterval(values, weights, level, resamples, opts.Seed)
	}
	if err != nil {
		return est, err
	}
	if math.IsInf(clip, 1) {
		est.Method += ", weights unclipped"
	} else {
		est.Method += fmt.Sprintf(", weights clipped at %g, which biases it toward the common picks", clip)
	}
	return est, nil
}

// checkSupport refuses a log that leaves out part of what the policy would do. Σπ_target
// is 1 in every context the router could have followed it, so Σw/n is 1 on average, and
// self-normalising would hide a shortfall. Unsupported catches what a noisy sum cannot.
func checkSupport(est Estimate, targetWeight float64) error {
	if est.Unsupported > maxUnsupported {
		return fmt.Errorf("%w: for %.1f%% of the %d rows the router had no chance of doing what this policy would",
			ErrInsufficientSupport, est.Unsupported*100, est.N)
	}
	// Under support Var(w) = E[w²] - 1 = E_target[w] - 1, and targetWeight is that mean.
	slack := maxUnsupported + stats.Z95*math.Sqrt(math.Max(0, targetWeight-1)/float64(est.N))
	if math.Abs(est.MeanWeight-1) > slack {
		return fmt.Errorf("%w: the weights average %.2f per row, and a log that can answer averages 1 (within %.2f here)",
			ErrInsufficientSupport, est.MeanWeight, slack)
	}
	return nil
}

// effectiveSampleSize is Kish's (Σw)²/Σw². With equal weights it equals the
// row count; as one weight dominates it falls toward 1.
func effectiveSampleSize(weights []float64) float64 {
	var sum, sumSq float64
	for _, w := range weights {
		sum += w
		sumSq += w * w
	}
	if sumSq == 0 {
		return 0
	}
	return sum * sum / sumSq
}

// passRateInterval is Wilson's interval at the smaller of two effective sizes. Kish's
// is too large when the heavy rows are also the uncertain ones; the size the weighted
// residuals imply is infinite when every answer passed, where the bootstrap has no width.
func passRateInterval(values, weights []float64, rate, ess, level float64) (lo, hi float64, err error) {
	var sum, resid float64
	for i, w := range weights {
		sum += w
		r := w * (values[i] - rate)
		resid += r * r
	}
	if resid > 0 {
		ess = math.Min(ess, rate*(1-rate)*sum*sum/resid)
	}
	return stats.WilsonMean(rate, ess, math.Sqrt2*math.Erfinv(level))
}

// bootstrapInterval resamples rows with replacement and returns the percentile
// interval of the weighted mean. Seeded: the same log must produce the same
// interval twice, or a reader cannot tell a changed estimate from a rerun.
func bootstrapInterval(values, weights []float64, level float64, resamples int, seed uint64) (lo, hi float64, err error) {
	mean, err := stats.WeightedMean(values, weights)
	if err != nil {
		return 0, 0, err
	}
	b, err := stats.Resample(mean, resamples, seed)
	if err != nil {
		return 0, 0, err
	}
	tail := (1 - level) / 2
	return b.Quantile(tail), b.Quantile(1 - tail), nil
}
