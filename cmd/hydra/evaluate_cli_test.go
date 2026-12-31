// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/cost"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/ope"
)

// seedCostLog writes dispatch rows the way the router would, with propensities
// produced by a given exploration rate over three tiers.
func seedCostLog(t *testing.T, rows []cost.Row) {
	t.Helper()
	path := cost.DefaultLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rows {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// exploredRows simulates an epsilon-greedy router over three tiers, which is
// what makes a counterfactual answerable at all.
func exploredRows(n int) []cost.Row {
	rng := rand.New(rand.NewPCG(11, 13))
	const eps = 0.3
	tiers := []struct {
		tier int
		cost float64
	}{{3, 0.02}, {4, 0.008}, {8, 0.001}}
	greedy := 1 - eps + eps/3
	explore := eps / 3

	out := make([]cost.Row, 0, n)
	for i := 0; i < n; i++ {
		pick, prob := tiers[0], greedy
		if rng.Float64() < eps {
			if pick = tiers[rng.IntN(len(tiers))]; pick.tier != tiers[0].tier {
				prob = explore
			}
		}
		out = append(out, cost.Row{
			TS: "2026-09-01T10:00:00Z", Tier: pick.tier, Enum: "STANDARD",
			Model: "m", Executor: "http", Pool: "api",
			PromptTokens: 100, ResponseTokens: 50, EstCostUSD: pick.cost,
			WallMS: 900, ActProb: prob, KeepProb: 1,
		})
	}
	return out
}

func TestCLI_TraceEvaluateReportsAnIntervalNotAPointEstimate(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, exploredRows(3000))

	out, _, err := run(t, "trace", "evaluate", "--policy", "tier:8")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[$") || !strings.Contains(out, "at 95%") {
		t.Errorf("output carries no confidence interval:\n%s", out)
	}
	if !strings.Contains(out, "effective sample size") {
		t.Errorf("output does not report effective sample size:\n%s", out)
	}
	if !strings.Contains(out, "self-normalized IPS") {
		t.Errorf("output does not name the estimator:\n%s", out)
	}
}

// The whole point: a policy the router never explored is unanswerable, and a
// confident number there would be worse than no answer.
func TestCLI_TraceEvaluateRefusesWithoutSupport(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, exploredRows(500)) // no local rows at all

	out, _, err := run(t, "trace", "evaluate", "--policy", "local")
	if err != nil {
		t.Fatalf("evaluate errored instead of reporting a refusal: %v", err)
	}
	if !strings.Contains(out, "No answer") {
		t.Errorf("output does not refuse:\n%s", out)
	}
	if strings.Contains(out, "Estimate $") {
		t.Errorf("a refusal still printed an estimate:\n%s", out)
	}
	if !strings.Contains(out, "explore_rate") {
		t.Errorf("the refusal does not say what would make this answerable:\n%s", out)
	}
}

// A pre-propensity log has a different remedy from no overlap, and pointing at
// explore_rate there sends someone after a setting that cannot fix old rows.
func TestCLI_TraceEvaluateNamesTheRightRemedyForAStaleLog(t *testing.T) {
	cliSandbox(t)
	stale := exploredRows(200)
	for i := range stale {
		stale[i].ActProb = 0 // written before propensity logging existed
	}
	seedCostLog(t, stale)

	out, _, err := run(t, "trace", "evaluate", "--policy", "tier:8")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "before Hydra recorded routing propensity") {
		t.Errorf("output does not diagnose a pre-propensity log:\n%s", out)
	}
	if strings.Contains(out, "explore_rate") {
		t.Errorf("output suggests explore_rate, which cannot fix rows already written:\n%s", out)
	}
}

func TestCLI_TraceEvaluateJSONCarriesTheDiagnostics(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, exploredRows(3000))

	out, _, err := run(t, "trace", "evaluate", "--policy", "tier:4", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Policy   string `json:"policy"`
		Rows     int    `json:"rows"`
		Estimate struct {
			Mean       float64 `json:"mean"`
			Lo         float64 `json:"lo"`
			Hi         float64 `json:"hi"`
			ESS        float64 `json:"ess"`
			Supporting int     `json:"supporting"`
			Method     string  `json:"method"`
		} `json:"estimate"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json did not emit parseable JSON: %v\n%s", err, out)
	}
	if got.Rows != 3000 {
		t.Errorf("rows = %d, want 3000", got.Rows)
	}
	if !(got.Estimate.Lo <= got.Estimate.Mean && got.Estimate.Mean <= got.Estimate.Hi) {
		t.Errorf("the mean %v is outside its own interval [%v, %v]",
			got.Estimate.Mean, got.Estimate.Lo, got.Estimate.Hi)
	}
	if got.Estimate.ESS <= 0 || got.Estimate.Supporting <= 0 {
		t.Errorf("diagnostics are empty: %+v", got.Estimate)
	}
	// tier 4 costs 0.008 in the fixture; the estimate must land on it.
	if got.Estimate.Mean < 0.007 || got.Estimate.Mean > 0.009 {
		t.Errorf("estimate %v does not recover tier 4's known cost of 0.008", got.Estimate.Mean)
	}
}

func TestCLI_TraceEvaluateRejectsAnUnknownPolicy(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, exploredRows(100))

	_, _, err := run(t, "trace", "evaluate", "--policy", "wishful")
	if err == nil {
		t.Fatal("an unknown policy was accepted")
	}
	if !strings.Contains(err.Error(), "constraint") {
		t.Errorf("the error does not list valid policies: %v", err)
	}
}

func TestCLI_TraceEvaluateWithAnEmptyLog(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, nil)

	_, _, err := run(t, "trace", "evaluate")
	if err == nil {
		t.Fatal("evaluate reported something for an empty log")
	}
	if !strings.Contains(err.Error(), "nothing to evaluate") {
		t.Errorf("error = %v, want it to say there is nothing to evaluate", err)
	}
}

// spannedRows gives each explored row a span, so verdicts can join it.
func spannedRows(n int) []cost.Row {
	rows := exploredRows(n)
	for i := range rows {
		rows[i].SpanID = fmt.Sprintf("s%d", i)
	}
	return rows
}

// seedVerdicts files a verdict for each row pass names, from a mix of checks.
func seedVerdicts(t *testing.T, rows []cost.Row, pass func(i int, r cost.Row) (passed, judged bool)) {
	t.Helper()
	checks := []string{"tests", "grounding", "label", "human"}
	for i, r := range rows {
		p, judged := pass(i, r)
		if !judged {
			continue
		}
		v := evalset.Verdict{SpanID: r.SpanID, Check: checks[i%len(checks)], Passed: p}
		if err := evalset.AddVerdict(evalset.VerdictsPath(), v); err != nil {
			t.Fatal(err)
		}
	}
}

type passRateOut struct {
	PassRate struct {
		Mean float64 `json:"mean"`
		Lo   float64 `json:"lo"`
		Hi   float64 `json:"hi"`
	} `json:"pass_rate"`
	Refused  string `json:"pass_rate_refused"`
	Verdicts int    `json:"rows_with_verdict"`
}

func evaluatePassRate(t *testing.T, policy string) passRateOut {
	t.Helper()
	out, _, err := run(t, "trace", "evaluate", "--policy", policy, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got passRateOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("--json did not emit parseable JSON: %v\n%s", err, out)
	}
	return got
}

// Tier 8 passes half its answers and tier 3 all of them, so "always tier 8" has
// tier 8's pass rate, which the cost estimate alone cannot show (#1543).
func TestTraceEvaluate_PassRateFromJoinedVerdicts(t *testing.T) {
	cliSandbox(t)
	rows := spannedRows(3000)
	seedCostLog(t, rows)
	seedVerdicts(t, rows, func(i int, r cost.Row) (bool, bool) {
		return r.Tier != 8 || i%2 == 0, true
	})

	got := evaluatePassRate(t, "tier:8")
	if got.Refused != "" {
		t.Fatalf("pass rate refused: %s", got.Refused)
	}
	if got.PassRate.Mean < 0.4 || got.PassRate.Mean > 0.6 {
		t.Errorf("pass rate %v does not recover tier 8's 0.5", got.PassRate.Mean)
	}
	if !(got.PassRate.Lo <= 0.5 && 0.5 <= got.PassRate.Hi) {
		t.Errorf("interval [%v, %v] misses the true 0.5", got.PassRate.Lo, got.PassRate.Hi)
	}
	if got.Verdicts != 3000 {
		t.Errorf("rows_with_verdict = %d, want 3000", got.Verdicts)
	}

	out, _, err := run(t, "trace", "evaluate", "--policy", "tier:8")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Passed   ") || !strings.Contains(out, "3000 of 3000 rows have a verdict") {
		t.Errorf("text output does not report the pass rate:\n%s", out)
	}
}

func TestTraceEvaluate_RefusesPassRateWithFewVerdicts(t *testing.T) {
	cliSandbox(t)
	rows := spannedRows(3000)
	seedCostLog(t, rows)
	seedVerdicts(t, rows, func(i int, _ cost.Row) (bool, bool) { return true, i < 20 })

	got := evaluatePassRate(t, "tier:8")
	if !strings.Contains(got.Refused, "below the floor of 30") {
		t.Errorf("pass_rate_refused = %q, want a refusal for too few rows", got.Refused)
	}
	if got.Verdicts != 20 {
		t.Errorf("rows_with_verdict = %d, want 20", got.Verdicts)
	}
}

// Half the rows were never judged; counting them as fails would halve a rate
// that is really 1.
func TestTraceEvaluate_RowsWithoutVerdictAreNotFails(t *testing.T) {
	cliSandbox(t)
	rows := spannedRows(3000)
	seedCostLog(t, rows)
	seedVerdicts(t, rows, func(i int, _ cost.Row) (bool, bool) { return true, i%2 == 0 })

	got := evaluatePassRate(t, "tier:4")
	if got.Refused != "" || got.PassRate.Mean != 1 {
		t.Errorf("pass rate = %v (refused %q), want 1 over the judged rows", got.PassRate.Mean, got.Refused)
	}
	if got.PassRate.Lo >= 1 || got.PassRate.Lo < 0.9 {
		t.Errorf("lower bound %v, want below 1: every judged answer passing is not certainty", got.PassRate.Lo)
	}
	if got.Verdicts != 1500 {
		t.Errorf("rows_with_verdict = %d, want 1500", got.Verdicts)
	}
}

// ── export ──────────────────────────────────────────────────────────────────

// Nothing may leave the machine unless an endpoint was named. Local-first is
// the product, so the default has to be inert.
func TestCLI_TraceExportSendsNothingWithoutAnEndpoint(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, exploredRows(5))

	out, _, err := run(t, "trace", "export")
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []map[string]any `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("export did not emit a parseable OTLP payload: %v\n%s", err, out)
	}
	if n := len(payload.ResourceSpans[0].ScopeSpans[0].Spans); n != 5 {
		t.Errorf("got %d spans, want 5", n)
	}
}

func TestCLI_TraceExportWritesToAFileAndSaysNothingWasSent(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, exploredRows(3))
	dest := filepath.Join(t.TempDir(), "spans.json")

	out, _, err := run(t, "trace", "export", "--out", dest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Nothing was sent") {
		t.Errorf("output does not state that nothing left the machine:\n%s", out)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	var check map[string]any
	if err := json.Unmarshal(raw, &check); err != nil {
		t.Fatalf("the written file is not valid JSON: %v", err)
	}
}

func TestCLI_TraceExportLimitTakesTheNewest(t *testing.T) {
	cliSandbox(t)
	rows := exploredRows(50)
	rows[len(rows)-1].Model = "newest-model"
	seedCostLog(t, rows)

	out, _, err := run(t, "trace", "export", "--limit", "2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "newest-model") {
		t.Errorf("--limit dropped the newest rows instead of the oldest:\n%s", out[:min(len(out), 400)])
	}
}

func TestCLI_TraceExportWithAnEmptyLog(t *testing.T) {
	cliSandbox(t)
	seedCostLog(t, nil)

	if _, _, err := run(t, "trace", "export"); err == nil {
		t.Fatal("export produced a payload for an empty log")
	}
}

// A fallback answered, so the row's own head is not the action act_prob is for.
func TestDecisionOf_UsesFirstPickWhenLogged(t *testing.T) {
	r := cost.Row{
		Enum: "STANDARD", Domain: "summarise", Head: "big", Model: "big-m", Tier: 3,
		Executor: "openai", Pool: "api",
		FirstHead: "small", FirstModel: "small-m", FirstTier: 8, FirstPool: "local", FallbackStep: 1,
	}
	got := decisionOf(r)
	want := ope.Decision{Enum: "STANDARD", Domain: "summarise", Head: "small", Model: "small-m", Tier: 8, Pool: "local"}
	if got != want {
		t.Errorf("decisionOf = %+v, want %+v", got, want)
	}
	r.FallbackStep = 0
	if got := decisionOf(r); got.Executor != "openai" || got.Head != "small" {
		t.Errorf("first pick answered, so its executor is known: %+v", got)
	}
}

func TestDecisionOf_FallsBackForOldRows(t *testing.T) {
	r := cost.Row{Enum: "STANDARD", Head: "big", Model: "big-m", Tier: 3, Executor: "openai", Pool: "api"}
	want := ope.Decision{Enum: "STANDARD", Head: "big", Model: "big-m", Tier: 3, Executor: "openai", Pool: "api"}
	if got := decisionOf(r); got != want {
		t.Errorf("decisionOf = %+v, want %+v", got, want)
	}
}

// Rows from before first-pick logging may name a fallback as the action, which
// the report has to say rather than fold silently into the estimate.
func TestCLI_TraceEvaluateCountsRowsWithoutFirstPick(t *testing.T) {
	cliSandbox(t)
	rows := exploredRows(3000)
	for i := range rows[:1000] {
		rows[i].FirstHead, rows[i].FirstTier = "h", rows[i].Tier
	}
	seedCostLog(t, rows)

	out, _, err := run(t, "trace", "evaluate", "--policy", "tier:8")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "2000 of 3000 rows predate first-pick logging") {
		t.Errorf("output does not count the old rows:\n%s", out)
	}

	out, _, err = run(t, "trace", "evaluate", "--policy", "tier:8", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Without *int `json:"rows_without_first_pick"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Without == nil || *got.Without != 2000 {
		t.Errorf("rows_without_first_pick = %v, want 2000:\n%s", got.Without, out)
	}
}
