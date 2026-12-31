// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/graph"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/swarm"
	"github.com/ankit373/hydra/internal/trust"
	"github.com/ankit373/hydra/internal/vet"
)

var (
	blockingStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	nonBlockingStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
)

// vetRouter adapts the real router to vet.Router. internal/vet does not depend
// on dispatch, so it stays testable without a model; this is where the two meet.
type vetRouter struct {
	d     *dispatch.Dispatcher
	runID string
	enum  string
	tier  string
	local bool

	// Set together by --confidence. floor is the caller's minimum and the
	// file's blast radius raises the bar above it; nil sw means the
	// single-dispatch path, which is what --confidence 0 keeps.
	//
	// An interface rather than *swarm.Swarm so the ensemble seam can be driven
	// in a test without a model: what this adapter does with the attempts is
	// the whole of #981, and it was only reachable through a live fan-out.
	sw        sprtRunner
	floor     float64
	graph     *graph.Graph
	graphPath string
	maxCost   float64
}

// barFor is the confidence this file has to clear: the caller's floor, raised
// by what the file's blast radius demands.
//
// A radius Hydra did not read off a graph is a default, and saying otherwise
// would make a line that reads like blast-radius routing into a claim the run
// cannot support (#251).
// sprtRunner is the ensemble this router consults. *swarm.Swarm satisfies it.
type sprtRunner interface {
	RunSPRT(ctx context.Context, prompt string, opts swarm.Options) (*swarm.SPRTResult, error)
}

func (r vetRouter) barFor(domain, file string) vet.Bar {
	bar := vet.Bar{Target: r.floor, Radius: 1.0}
	if r.graph != nil && !r.graph.Empty() && r.graph.Knows(file) {
		bar.Radius, bar.Measured = r.graph.BlastRadiusForFile(file), true
	}
	demanded := trust.NewDefectModel().RequiredConfidence(trust.Task{
		Domain:      domain,
		BlastRadius: bar.Radius,
	})
	if demanded > bar.Target {
		bar.Target = demanded
	}
	return bar
}

// reviewEnsemble samples heads until the file's bar is cleared, or until the
// budget or the head list runs out.
func (r vetRouter) reviewEnsemble(ctx context.Context, prompt, domain, file string) (vet.Answer, error) {
	bar := r.barFor(domain, file)
	fp, err := policy.ForPrompt(config.ScriptHome(), prompt)
	if err != nil {
		return vet.Answer{}, err
	}
	res, err := r.sw.RunSPRT(ctx, prompt, swarm.Options{
		Mode:          swarm.ModeBest,
		TierHint:      r.tier,
		Enum:          r.enum,
		LocalOnly:     r.local,
		MaxEstCostUSD: r.maxCost,
		Confidence:    bar.Target,
		Domain:        domain,
		Resource:      file,
		PromptCache:   fp.PromptCache,
	})
	if err != nil {
		// An uncalibrated domain refuses identically for every file in that
		// domain, so it is marked as fatal and reported once rather than
		// blamed on each file. Calibration is keyed per domain, so the refusal
		// says nothing about the other domains in the diff (#1157).
		var ne *trust.NoEvidenceError
		if errors.As(err, &ne) {
			return vet.Answer{}, fmt.Errorf("%w: %s", vet.ErrCannotSample, noEvidenceAdvice(ne))
		}
		return vet.Answer{}, r.scopeRouterErr(err, file)
	}

	// Nothing was sampled: the ceiling refused the first candidate, or every
	// selected Head failed. An empty answer renders as a Head that replied
	// unreadably, which blames the Head for the ceiling (#1166).
	if res.Trust == nil || res.Trust.Samples == 0 {
		return vet.Answer{}, errors.New(noSampleReason(r.maxCost, len(res.Attempts)))
	}

	// The ledger of who voted is what makes this run trainable later, and it is
	// written here for the same reason the dispatch path writes it: without it
	// a review that consulted four Heads teaches nothing about any of them.
	logTrustRun(res, prompt, domain)

	a := vet.Answer{Bar: bar, TaskHash: trust.TaskHash(prompt), Output: res.Trust.Candidate}
	a.Confidence, a.Samples, a.CostUSD = res.Trust.Confidence, res.Trust.Samples, res.Trust.SpentUSD
	// The winner names the head whose answer was accepted; Samples says how
	// many were consulted to get there.
	for _, at := range res.Attempts {
		if at.Rank == 1 {
			a.Head, a.Model, a.Tier = at.Head.ID, at.Head.Name, rank.UITier(at.Head)
			a.InputTokens, a.OutputTokens = at.InputTokens, at.OutputTokens
			break
		}
	}
	a.Votes = votesFrom(res.Attempts)
	return a, nil
}

// votesFrom carries every head that answered, not only the winner. The
// ensemble already produced these and reading one of them was throwing the
// agreement between them away (#981).
//
// A head that failed is not a voter: it was asked and could not answer, which
// is different from answering and not agreeing, and counting it would deflate
// every finding on the file.
func votesFrom(attempts []swarm.Attempt) []vet.Vote {
	var votes []vet.Vote
	for _, at := range attempts {
		if at.Succeeded() {
			votes = append(votes, vet.Vote{Head: at.Head.ID, Output: at.Output})
		}
	}
	return votes
}

func (r vetRouter) Review(ctx context.Context, prompt, domain, resource string) (vet.Answer, error) {
	if r.sw != nil {
		return r.reviewEnsemble(ctx, prompt, domain, resource)
	}
	fp, err := policy.ForPrompt(config.ScriptHome(), prompt)
	if err != nil {
		return vet.Answer{}, err
	}
	res, err := r.d.Dispatch(ctx, prompt, dispatch.Options{
		TierHint:  r.tier,
		Enum:      r.enum,
		LocalOnly: r.local,
		// The file decides the calibration domain, so the head measured best at
		// reviewing Go on this machine is the one asked about a .go file.
		Domain:   domain,
		Resource: resource,
		RunID:    r.runID,
		TaskID:   runid.New(),
		// The ceiling reached the ensemble and never this path, which is the
		// one that runs by default, so --max-cost was inert on it (#1166).
		MaxCostUSD:    r.maxCost,
		MaxCostSource: "--max-cost",
		PromptCache:   fp.PromptCache,
	})
	if err != nil {
		return vet.Answer{}, r.scopeRouterErr(err, resource)
	}
	a := vet.Answer{
		Output: res.Output,
		Head:   res.Head.ID,
		Model:  res.Head.Name,
		Tier:   rank.UITier(res.Head),
	}
	if res.Response != nil {
		a.InputTokens, a.OutputTokens = res.Response.InputTokens, res.Response.OutputTokens
	}
	a.CostUSD = res.CostUSD
	return a, nil
}

// scopeRouterErr marks a refusal that is about the machine rather than the
// file. With no routable head every file refuses identically, and that is
// exactly what vet.ErrNoHeads stops being paid once per file (#1152). A file too
// long for every head, or kept local for its content, says nothing about the next.
func (r vetRouter) scopeRouterErr(err error, file string) error {
	if !errors.Is(err, dispatch.ErrNoHeads) || errors.Is(err, dispatch.ErrNoneFit) || r.contentCanForceLocal(file) {
		return err
	}
	return fmt.Errorf("%w: %s", vet.ErrNoHeads, err)
}

// contentCanForceLocal reports whether dispatch may route this one file
// local-only: a secret path, or PII under a local-only pii policy. A no-head
// refusal is then about the file, and stopping the run on it skips the rest.
func (r vetRouter) contentCanForceLocal(resource string) bool {
	if r.local {
		return false // already local-only, so content cannot narrow it further
	}
	if r.d.PIILocalOnly() {
		return true
	}
	rules, err := egress.LoadRules(config.ScriptHome())
	if err != nil {
		return true // unknown, so do not widen the refusal past this file
	}
	sens, _ := rules.ClassifyPath(resource)
	return sens == egress.Secret
}

// noSampleReason says why an ensemble produced no answer at all. A cost
// refusal and a Head that answered badly are different facts about different
// things, and the empty answer used to render as the second (#1166).
func noSampleReason(maxCost float64, attempts int) string {
	if attempts == 0 && maxCost > 0 {
		return fmt.Sprintf("no Head ran: the $%.4f cost ceiling refused every candidate before it was sampled", maxCost)
	}
	return fmt.Sprintf("no Head answered: %d attempt(s), none usable", attempts)
}

func cmdVet() *cobra.Command {
	var (
		from, to, commit   string
		repo, exclude      string
		enum, tier         string
		graphPath          string
		confidence         float64
		maxCost            float64
		jsonOut, localOnly bool
		dryRun             bool
		concurrency        int
	)

	cmd := &cobra.Command{
		Use:   "vet",
		Short: "Review a diff with the Heads on this machine",
		Long: "Reviews changed code and reports what is wrong with it.\n\n" +
			"open-code-review resolves which files are worth reviewing and by what rules,\n" +
			"with no model and no spend. Hydra routes each file to a Head, so cost, policy,\n" +
			"fallback and per-domain calibration all apply the way they do to any dispatch.\n\n" +
			"With no flags it reads the workspace: staged, unstaged and untracked together.\n" +
			"Exits 3 when a blocking finding is reported and 4 when no file was reviewed\n" +
			"at all, so a script can gate on either.\n\n" +
			"A reply with no findings in it at all is retried once with a stricter prompt\n" +
			"before being reported unreadable: an agentic CLI Head given a single-shot\n" +
			"review often narrates the tool step it would take next instead (#1049).",
		Example: "  hyctl vet\n" +
			"  hyctl vet --from develop --to HEAD\n" +
			"  hyctl vet --commit 2504ec2\n" +
			"  hyctl vet --local --json",
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()
			if ctx == nil {
				ctx = context.Background()
			}

			hint, logEnum, err := resolveVetRouting(enum, tier)
			if err != nil {
				return err
			}

			spec, err := vet.Resolve(ctx, vet.Options{
				Repo: repo, From: from, To: to, Commit: commit, Exclude: exclude,
			})
			if err != nil {
				if errors.Is(err, vet.ErrNoRuleSource) {
					printNoRuleSource(stdout)
					os.Exit(2) // the reviewer is missing, which is setup, not a finding
				}
				return err
			}

			if dryRun || len(spec.Reviewable) == 0 {
				return printVetPlan(stdout, spec, jsonOut)
			}

			// Once here, or a policy that does not parse fails every file in turn.
			if _, err := policy.LoadFilePolicy(config.ScriptHome()); err != nil {
				return err
			}
			d, err := dispatch.New(ctx)
			if err != nil {
				return fmt.Errorf("dispatcher init: %w", err)
			}
			defer d.Close()

			router := vetRouter{
				d: d, runID: runid.New(), enum: logEnum, tier: hint, local: localOnly,
				maxCost: maxCost,
			}
			if confidence > 0 {
				if confidence >= 1 {
					return fmt.Errorf("--confidence must be below 1, got %v", confidence)
				}
				g, gerr := graph.Load(graphPath)
				if gerr != nil {
					return fmt.Errorf("graph %s: %w", graphPath, gerr)
				}
				router.sw = swarm.New(d, d.Heads(), d)
				router.floor, router.graph, router.graphPath = confidence, g, graphPath
				// To stderr: on stdout this banner preceded the JSON document
				// and every parser on the other end failed (#1158).
				printVetBar(stderr, g, graphPath, confidence)
			}

			res, err := vet.Run(ctx, router, spec, vet.RunOptions{Concurrency: concurrency})
			if err != nil {
				return err
			}

			code, err := renderVet(stdout, res, jsonOut)
			if err != nil {
				return err
			}
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&from, "from", "", "source ref to diff from (e.g. develop)")
	f.StringVar(&to, "to", "", "target ref to diff to (e.g. HEAD)")
	f.StringVarP(&commit, "commit", "c", "", "review a single commit against its parent")
	f.StringVar(&repo, "repo", "", "repository root (default: current directory)")
	f.StringVar(&exclude, "exclude", "", "comma-separated gitignore-style patterns to skip")
	f.StringVar(&enum, "enum", "HARD", "routing enum key for each file's review")
	f.StringVar(&tier, "tier", "", "pin a tier, overriding --enum")
	f.BoolVar(&localOnly, "local", false, "local Heads only, no API calls")
	f.BoolVar(&jsonOut, "json", false, "emit JSON")
	f.BoolVar(&dryRun, "dry-run", false, "show what would be reviewed, without dispatching")
	f.Float64Var(&confidence, "confidence", 0,
		"sample several Heads per file until the estimate that the review is right clears this target; the file's blast radius raises it (0 = one Head per file)")
	f.StringVar(&graphPath, "graph", "graph.json", "dependency graph that sets each file's blast radius")
	f.Float64Var(&maxCost, "max-cost", 0, "refuse a Head whose estimated cost for a file exceeds this, in USD (0 = no limit)")
	f.IntVar(&concurrency, "concurrency", 4, "files reviewed at once")
	return cmd
}

// resolveVetRouting answers what this run routes on and what the cost rows
// should record. A pinned --tier records no enum: a row naming a routing key
// that did not route is the #832 defect. A garbage enum must not fall through
// to unrestricted auto-routing, the #501 rule.
func resolveVetRouting(enum, tier string) (hint, logEnum string, err error) {
	if tier != "" {
		return tier, "", nil
	}
	if !dispatch.IsKnownEnum(enum) {
		return "", "", fmt.Errorf("unknown enum %q", enum)
	}
	return dispatch.EnumToTier(enum), enum, nil
}

// Exit codes a script gates on. exitNothingReviewed is separate from
// exitBlocking because the two say opposite things about the diff: one is "a
// defect was reported", the other is "no file was read at all".
const (
	exitBlocking        = 3
	exitNothingReviewed = 4
)

// renderVet writes the result and answers with the process exit code, so the
// exit code cannot depend on which rendering ran. --json returning before the
// check is what let a gate pass on a blocking finding.
func renderVet(w io.Writer, res *vet.Result, jsonOut bool) (int, error) {
	if jsonOut {
		if err := json.NewEncoder(w).Encode(res); err != nil {
			return 1, err
		}
	} else {
		printVet(w, res)
	}
	// Reviewing nothing is not a pass, and exiting 0 on it is the one wrong
	// answer a review gate must never give: `hyctl vet || exit 1` read a run
	// where every file failed as clean (#1152).
	if len(res.Files) > 0 && res.Reviewed() == 0 {
		return exitNothingReviewed, nil
	}
	if res.BlockingCount() > 0 {
		return exitBlocking, nil
	}
	return 0, nil
}

// noEvidenceAdvice turns the ensemble's refusal into something actionable. It
// names a head the router would actually have sampled, because a command that
// records under a key nothing reads earns the same refusal again (#835).
func noEvidenceAdvice(ne *trust.NoEvidenceError) string {
	head := "<head-id>"
	if len(ne.Sources) > 0 {
		head = ne.Sources[0]
	}
	return fmt.Sprintf("no Head has measured accuracy in domain %q yet, so an ensemble has nothing to weigh. "+
		"Record an outcome for one (`hyctl trust record --source %s --domain %s --said-correct --outcome correct`), "+
		"or drop --confidence to review with a single Head", ne.Domain, head, ne.Domain)
}

// printVetBar says once, before any spending, whether the blast radii about to
// set each file's bar are measurements or defaults (#251).
func printVetBar(w io.Writer, g *graph.Graph, path string, floor float64) {
	fmt.Fprintf(w, "\n  %s sampling until %.0f%% confidence, raised per file by its blast radius\n",
		dimStyle.Render("confidence:"), floor*100)
	if g == nil || g.Empty() {
		fmt.Fprintf(w, "  %s\n", warnStyle.Render(
			"graph: no graph at "+path+", every radius is a default rather than a measurement"))
	}
}

func printNoRuleSource(w io.Writer) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  hyctl vet needs open-code-review to decide which files are worth reviewing")
	fmt.Fprintln(w, "  and by what rules, and it is not on PATH.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "      npm install -g @alibaba-group/open-code-review")
	fmt.Fprintln(w)
	fmt.Fprintln(w, dimStyle.Render("  Only its delegate mode is used, which resolves files and rules with no"))
	fmt.Fprintln(w, dimStyle.Render("  model, no API key and no spend. The reviewing is Hydra's own Heads."))
	fmt.Fprintln(w)
}

// scopeLine names the diff under review, so a report is never ambiguous about
// what it read.
func scopeLine(s *vet.Spec) string {
	if s == nil {
		return "unknown scope"
	}
	switch s.Mode {
	case "commit":
		return "commit " + short(s.Commit)
	case "range":
		return fmt.Sprintf("range %s..%s", short(firstNonBlank(s.MergeBase, s.From)), short(firstNonBlank(s.To, "HEAD")))
	default:
		return "workspace"
	}
}

func printVetPlan(w io.Writer, s *vet.Spec, jsonOut bool) error {
	if jsonOut {
		return json.NewEncoder(w).Encode(s)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  vet %s %s %s\n", dimStyle.Render("·"), scopeLine(s), dimStyle.Render("· nothing dispatched"))
	fmt.Fprintln(w)
	if len(s.Reviewable) == 0 {
		fmt.Fprintln(w, "  no reviewable files in this diff")
		if n := len(s.Excluded); n > 0 {
			fmt.Fprintln(w, dimStyle.Render("  "+excludedSummary(s.Excluded)))
		}
		fmt.Fprintln(w)
		return nil
	}
	for _, f := range s.Reviewable {
		rule := dimStyle.Render("no rule")
		if g, ok := s.RuleFor(f.Path); ok {
			rule = dimStyle.Render(g.Pattern)
		}
		fmt.Fprintf(w, "  %-52.52s %9s  %s\n", f.Path, fmt.Sprintf("+%d/-%d", f.Insertions, f.Deletions), rule)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  %d file(s) would be reviewed", len(s.Reviewable))
	if n := len(s.Excluded); n > 0 {
		fmt.Fprintf(w, "%s", dimStyle.Render("  ·  "+excludedSummary(s.Excluded)))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w)
	return nil
}

func printVet(w io.Writer, r *vet.Result) {
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  vet %s %s %s %d file(s)\n", dimStyle.Render("·"), scopeLine(r.Spec), dimStyle.Render("·"), len(r.Files))
	fmt.Fprintln(w)

	byFile := map[string][]vet.Finding{}
	for _, f := range r.Findings {
		byFile[f.File] = append(byFile[f.File], f)
	}

	for _, out := range r.Files {
		head := out.Head
		if head == "" {
			head = dimStyle.Render("—")
		}
		tier := ""
		if out.Tier > 0 {
			tier = fmt.Sprintf("T%d", out.Tier)
		}
		fmt.Fprintf(w, "  %-46s %s %s\n", truncPath(out.File, 46), dimStyle.Render(truncLabel(head, 20)), dimStyle.Render(tier))

		if out.Bar.Set() {
			fmt.Fprintf(w, "        %s\n", barLine(out))
		}

		switch {
		case out.Fatal:
			// The summary carries the reason once; repeating it per file reads
			// as each file having its own problem.
			fmt.Fprintf(w, "        %s\n", dimStyle.Render("not reviewed: the review stopped, see below"))
		case out.Err != "":
			fmt.Fprintf(w, "        %s\n", dimStyle.Render("not reviewed: "+out.Err))
		case out.Unparsed:
			// Never rendered as clean: an unreadable reply is not a pass.
			fmt.Fprintf(w, "        %s\n", nonBlockingStyle.Render("the reply was not readable as findings; --json keeps it verbatim"))
		case len(byFile[out.File]) == 0:
			fmt.Fprintf(w, "        %s\n", dimStyle.Render("no defects reported"))
		}

		for _, f := range byFile[out.File] {
			line := dimStyle.Render("  —")
			if f.Line > 0 {
				line = fmt.Sprintf("%4d", f.Line)
			}
			fmt.Fprintf(w, "    %s  %s  %s%s\n", line, severityLabel(f.Severity), f.Title, agreementLabel(f))
			for _, line := range wrap(f.Detail, 66) {
				fmt.Fprintf(w, "          %s\n", dimStyle.Render(line))
			}
		}
		if out.Truncated {
			fmt.Fprintf(w, "        %s\n", dimStyle.Render("diff was too large to send whole; the tail was not reviewed"))
		}
		if out.Discarded > 0 {
			fmt.Fprintf(w, "        %s\n", dimStyle.Render(fmt.Sprintf("%d reply/replies discarded: named another file, or carried no claim", out.Discarded)))
		}
		fmt.Fprintln(w)
	}

	// One line per distinct refusal: a domain's refusal and the run's are
	// different conditions, and showing one of them beside the other's files
	// is a wrong answer rather than a shorter one (#1157).
	if stopped := r.Stopped(); len(stopped) > 0 {
		for _, why := range stopped {
			fmt.Fprintf(w, "  %s\n", blockingStyle.Render("the review stopped: "+why))
		}
		fmt.Fprintln(w)
	}
	if trainable := r.Trainable(); len(trainable) > 0 {
		fmt.Fprintf(w, "  %s\n", dimStyle.Render(fmt.Sprintf(
			"%d file(s) recorded every Head that voted. Once you know whether a finding was real,", len(trainable))))
		fmt.Fprintf(w, "  %s\n", dimStyle.Render(
			"    hyctl trust outcome "+trainable[0].TaskHash+" --outcome correct|incorrect"))
		fmt.Fprintf(w, "  %s\n", dimStyle.Render(
			"  trains all of them, dissenters included, which is what moves specificity."))
		fmt.Fprintln(w)
	}
	if lone := loneFindings(r); lone > 0 {
		// Stated because the count is a lower bound: the same defect reported a
		// line away, or worded differently, is counted as a separate claim.
		fmt.Fprintf(w, "  %s\n", dimStyle.Render(fmt.Sprintf(
			"%d finding(s) only one Head reported. Agreement is matched on line and severity,", lone)))
		fmt.Fprintf(w, "  %s\n", dimStyle.Render(
			"  so the same defect worded differently or a line away counts as its own claim."))
		fmt.Fprintln(w)
	}
	if short := r.ShortOfBar(); short > 0 {
		fmt.Fprintf(w, "  %s\n", nonBlockingStyle.Render(fmt.Sprintf(
			"%d file(s) never reached the confidence their blast radius asked for; their findings stand, the confidence does not", short)))
	}
	// Said in the table too, not only in the exit code: "0 blocking" beside
	// "0/6 reviewed" is what a reader takes for a pass (#1152).
	if len(r.Files) > 0 && r.Reviewed() == 0 {
		fmt.Fprintf(w, "  %s\n", blockingStyle.Render(
			fmt.Sprintf("nothing was reviewed, so this is not a pass; exit code %d", exitNothingReviewed)))
	}
	blocking := r.BlockingCount()
	fmt.Fprintf(w, "  %d blocking %s %d non-blocking %s %d/%d file(s) reviewed %s $%.4f\n",
		blocking, dimStyle.Render("·"), len(r.Findings)-blocking, dimStyle.Render("·"),
		r.Reviewed(), len(r.Files), dimStyle.Render("·"), r.CostUSD)
	if r.Spec != nil && len(r.Spec.Excluded) > 0 {
		fmt.Fprintln(w, dimStyle.Render("  "+excludedSummary(r.Spec.Excluded)))
	}
	fmt.Fprintln(w)
}

// barLine reports what this file had to clear and whether it did. A radius
// Hydra did not read off a graph is named as a default, so a run with no graph
// never reads as blast-radius-aware routing (#251).
// agreementLabel renders how many of the sampled Heads made this claim. Silent
// when one Head was asked, since "1 of 1" dresses a single opinion as a
// consensus.
func agreementLabel(f vet.Finding) string {
	if !f.Agreement() {
		return ""
	}
	// Dimmed only when one Head of several made the claim. Agreement is
	// credibility, not severity, and colouring it like a severity would say
	// the two are the same thing.
	label := fmt.Sprintf("  %d/%d", f.Agreed, f.Voters)
	if f.Lone() {
		return dimStyle.Render(label)
	}
	return label
}

// truncPath keeps a path's tail, which is the part that tells two files apart;
// the head is the part they share. truncLabel cuts the other way, which is
// right for a head id and renders two different files identically here (#1166).
func truncPath(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-(n-1):])
}

func loneFindings(r *vet.Result) int {
	n := 0
	for _, f := range r.Findings {
		if f.Lone() {
			n++
		}
	}
	return n
}

func barLine(out vet.FileOutcome) string {
	radius := fmt.Sprintf("blast %.2f", out.Bar.Radius)
	if !out.Bar.Measured {
		radius += " (default, not measured)"
	}
	verdict := "reached"
	if out.ShortOfBar() {
		verdict = "short of"
	}
	line := fmt.Sprintf("%s · %s %.0f%% of the %.0f%% asked · %d head(s)",
		radius, verdict, out.Confidence*100, out.Bar.Target*100, out.Samples)
	if out.ShortOfBar() {
		return nonBlockingStyle.Render(line)
	}
	return dimStyle.Render(line)
}

func severityLabel(s string) string {
	if s == vet.Blocking {
		return blockingStyle.Render("blocking    ")
	}
	return nonBlockingStyle.Render("non-blocking")
}

// excludedSummary reports why files were skipped, grouped by reason, so a short
// review is visibly a filtered one rather than a small diff.
func excludedSummary(files []vet.File) string {
	counts := map[string]int{}
	for _, f := range files {
		r := f.Reason
		if r == "" {
			r = "unspecified"
		}
		counts[r]++
	}
	reasons := make([]string, 0, len(counts))
	for r := range counts {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, r := range reasons {
		parts = append(parts, fmt.Sprintf("%d %s", counts[r], r))
	}
	return fmt.Sprintf("%d skipped (%s)", len(files), strings.Join(parts, ", "))
}

func wrap(s string, width int) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var lines []string
	var cur string
	for _, w := range strings.Fields(s) {
		switch {
		case cur == "":
			cur = w
		case len(cur)+1+len(w) <= width:
			cur += " " + w
		default:
			lines = append(lines, cur)
			cur = w
		}
	}
	return append(lines, cur)
}

func short(rev string) string {
	if len(rev) > 8 && !strings.ContainsAny(rev, "/~^") {
		return rev[:8]
	}
	return rev
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
