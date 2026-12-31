// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/graph"
	"github.com/ankit373/hydra/internal/handoff"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/trust"
	"github.com/ankit373/hydra/internal/workflow"
)

// dispatchRouter adapts the real router to workflow.Router. The workflow
// package deliberately does not depend on dispatch, so its runner is testable
// without a model; this is the one place the two meet.
type dispatchRouter struct {
	d          *dispatch.Dispatcher
	runID      string
	system     string
	localOnly  bool
	maxCostSet bool
	maxCost    float64

	// Injected so a test asserts the options a step really dispatches with.
	// Asserting on the builder alone leaves the call site free to rebuild them
	// by hand, which is the defect and not a variant of it (#996).
	dispatchFn func(context.Context, string, dispatch.Options) (*dispatch.Result, error)
}

// routerFor is the one reading of what a run dispatches under: its stored
// settings, which is what makes a resume continue the workflow it loaded
// rather than start a differently-configured one (#1168).
func routerFor(d *dispatch.Dispatcher, w workflow.Workflow) dispatchRouter {
	r := dispatchRouter{d: d, runID: w.RunID, system: w.System, localOnly: w.LocalOnly}
	if w.MaxCostUSD != nil {
		r.maxCostSet, r.maxCost = true, *w.MaxCostUSD
	}
	return r
}

// options is the dispatch one step runs as, with the policy that bounds it.
//
// A step is a dispatch and carries a dispatch's caps: #838 gave hyctl dispatch
// a ceiling for being "the command that actually spends the money", and a
// workflow spends it once per step with no guard at all (#1161).
func (r dispatchRouter) options(prompt, enum string) (dispatch.Options, policy.FilePolicy, error) {
	tier := ""
	if enum != "" {
		// A garbage enum must not fall through to unrestricted auto-routing,
		// the #501 rule, which applies to every caller of the map.
		if !dispatch.IsKnownEnum(enum) {
			return dispatch.Options{}, policy.FilePolicy{}, fmt.Errorf("unknown enum %q for this step", enum)
		}
		tier = dispatch.EnumToTier(enum)
	}
	enumTier, _ := dispatch.ResolveTier(tier)
	fp := policy.ForFile(config.ScriptHome(), policy.Spec{
		Prompt: prompt, PromptLength: len(prompt), EnumTier: enumTier,
	})
	ceiling, ceilingFrom := costCeiling(fp, r.maxCostSet, r.maxCost)
	return dispatch.Options{
		TierHint:      tier,
		Enum:          enum,
		System:        r.system,
		LocalOnly:     r.localOnly,
		RunID:         r.runID,
		TaskID:        runid.New(),
		ParentSpan:    runlog.RequestSpanID(r.runID),
		MaxCostUSD:    ceiling,
		MaxCostSource: ceilingFrom,
		MaxMemoryMB:   fp.MaxMemoryMB,
		MaxCPUSeconds: fp.MaxCPUSeconds,
		PromptCache:   fp.PromptCache,
	}, fp, nil
}

func (r dispatchRouter) Route(ctx context.Context, prompt string, step workflow.Step) (workflow.StepResult, error) {
	opts, fp, err := r.options(prompt, step.Enum)
	if err != nil {
		return workflow.StepResult{}, err
	}
	opts.Domain = step.Kind
	// The prompt carries the needed steps' output fenced, so ground checks against it.
	checks, gen, err := parseChecks(step.Check, prompt)
	if err != nil {
		return workflow.StepResult{}, err
	}
	if gen.asked() {
		return workflow.StepResult{}, errors.New("a workflow step cannot run gen checks yet; use them with hyctl dispatch")
	}
	esc := checkRule(&opts, checks, policy.Escalations(fp))
	ctx, cancel := fp.Deadline(ctx)
	defer cancel()

	run := r.dispatchFn
	if run == nil {
		run = r.d.Dispatch
	}
	res, err := run(ctx, prompt, opts)
	if err != nil {
		// A deadline is the policy refusing rather than the head failing, and
		// the two want different answers from whoever reads the step.
		if fp.Bounded(ctx) {
			return workflow.StepResult{}, errors.New(fp.WallExceeded())
		}
		return workflow.StepResult{}, err
	}
	out := workflow.StepResult{
		Output:  res.Output,
		Head:    res.Head.ID,
		Model:   res.Head.Name,
		Tier:    rank.UITier(res.Head),
		CostUSD: res.CostUSD,
	}
	if len(checks) == 0 {
		return out, nil
	}
	// A cached answer is served without reaching the hook, so it is judged here.
	if len(esc.Answers()) == 0 {
		esc.Judge(ctx, res)
	}
	// The step paid for every answer it judged, the rejected ones included.
	answers := esc.Answers()
	if len(answers) > 1 {
		out.FirstHead, out.CostUSD = answers[0].Head.ID, 0
		for _, a := range answers {
			out.CostUSD += a.CostUSD
		}
	}
	// A bad output must not flow into the next step as its context.
	if why := esc.Failed(); why != "" {
		on := res.Head.ID
		if out.FirstHead != "" {
			on = out.FirstHead + " and again on " + on
		} else if u := esc.Unasked(); u != "" {
			why += "; " + u
		}
		return workflow.StepResult{}, fmt.Errorf("check failed on %s: %s", on, why)
	}
	// No real fail, so the step is checked only if no check was skipped.
	out.Checked = true
	for _, j := range esc.Verdicts()[len(esc.Verdicts())-len(checks):] {
		out.Checked = out.Checked && j.Checked
	}
	return out, nil
}

func cmdWorkflow() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workflow",
		Short: "Run a multi-step task, each step routed on its own",
		Long: "A workflow is an ordered list of steps. Each is dispatched separately, so\n" +
			"triage can run on a cheap head and the fix on a strong one, and state is\n" +
			"written before every step so a killed run resumes where it stopped.\n\n" +
			"Every step carries a dispatch's own caps, policy.yaml's max_cost_usd and\n" +
			"max_wall_seconds, and the output of the steps it needs, each fenced.\n" +
			"Steps whose needs are done run at the same time.",
	}
	cmd.AddCommand(cmdWorkflowRun(), cmdWorkflowList(), cmdWorkflowShow(), cmdWorkflowResume(), cmdWorkflowRemove())
	return cmd
}

func cmdWorkflowRun() *cobra.Command {
	var steps []string
	var enums, needs, writes, reads, contexts, stepChecks, stepKinds []string
	var task, id, system string
	var localOnly, dryRun bool
	var maxCost float64

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a workflow from explicit steps",
		Example: "  hyctl workflow run --task \"answer the support tickets\" \\\n" +
			"    --step \"pull out the product and complaint\" --enum SIMPLE --needs \"\" \\\n" +
			"    --step \"summarise the top issues\" --enum MODERATE --needs 1 \\\n" +
			"    --step \"draft a reply for each\" --enum STANDARD --needs 1\n\n" +
			"  hyctl workflow run --task \"fix the flaky test\" \\\n" +
			"    --step \"list the failing tests\" --enum SIMPLE \\\n" +
			"    --step \"explain why the first one fails\" --enum MODERATE \\\n" +
			"    --step \"write the fix\" --enum EXPERT",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(steps) == 0 {
				return errors.New("a workflow needs at least one --step")
			}
			// Positional pairing, so --enum N applies to --step N. Refused rather
			// than zipped short: a mismatch would silently route a step at a tier
			// the user meant for a different one.
			if len(enums) > 0 && len(enums) != len(steps) {
				return fmt.Errorf("%d --step and %d --enum given; pass one --enum per --step, or none",
					len(steps), len(enums))
			}
			for flag, vals := range map[string][]string{"needs": needs, "writes": writes, "reads": reads} {
				if len(vals) > 0 && len(vals) != len(steps) {
					return fmt.Errorf("%d --step and %d --%s given; pass one --%s per --step, or none",
						len(steps), len(vals), flag, flag)
				}
			}
			built := make([]workflow.Step, 0, len(steps))
			for i, p := range steps {
				s := workflow.Step{Prompt: p}
				if i < len(needs) {
					n, err := parseNeeds(needs[i])
					if err != nil {
						return fmt.Errorf("step %d: --needs %q: %w", i+1, needs[i], err)
					}
					s.Needs = n
				}
				if i < len(writes) {
					s.Writes = splitList(writes[i])
				}
				if i < len(enums) {
					s.Enum = strings.ToUpper(strings.TrimSpace(enums[i]))
					if s.Enum != "" && !dispatch.IsKnownEnum(s.Enum) {
						return fmt.Errorf("step %d: unknown --enum %q", i+1, s.Enum)
					}
				}
				built = append(built, s)
			}
			if err := attachChecks(built, stepChecks, stepKinds); err != nil {
				return err
			}
			if id == "" {
				id = runid.New()
			} else if err := refuseStoredID(id); err != nil {
				return err
			}
			if task == "" {
				task = built[0].Prompt
			}
			w, err := workflow.New(id, task, built)
			if err != nil {
				return err
			}
			if err := addContext(&w, contexts, reads); err != nil {
				return err
			}
			w.RunID = w.ID
			// Stored on the record, so a resume continues the workflow under
			// what it started with rather than under nothing (#1168).
			w.System, w.LocalOnly = system, localOnly
			if cmd.Flags().Changed("max-cost") {
				w.MaxCostUSD = &maxCost
			}
			if dryRun {
				return dryRunWorkflow(cmd.Context(), w)
			}
			return runWorkflow(cmd.Context(), w)
		},
	}
	cmd.Flags().StringArrayVar(&steps, "step", nil, "a step's prompt; repeat, in order")
	cmd.Flags().StringArrayVar(&enums, "enum", nil, "routing key for the step at the same position")
	cmd.Flags().StringArrayVar(&writes, "writes", nil,
		"what the step at the same position writes, comma separated: a path, doc:<name>#<section>, record:<table>/<id>")
	cmd.Flags().StringArrayVar(&contexts, "context", nil, "a document for the steps that read it, <label>=<path>; repeat")
	cmd.Flags().StringArrayVar(&reads, "reads", nil, "--context labels the step at the same position reads, comma separated")
	cmd.Flags().StringArrayVar(&needs, "needs", nil,
		"step numbers the step at the same position waits for, e.g. 1,2; \"\" for none (default: every earlier step)")
	cmd.Flags().StringArrayVar(&stepChecks, "step-check", nil, "N=<check>: a dispatch --check step N's answer must pass; "+
		"a real fail reruns the step once on a head measured stronger at its --step-kind, and a step still failing stops the workflow. Repeatable")
	cmd.Flags().StringArrayVar(&stepKinds, "step-kind", nil, "N=<kind>: step N's kind of work, which it routes on and a rerun climbs on: "+
		strings.Join(trust.Kinds, ", "))
	cmd.Flags().StringVar(&task, "task", "", "what the whole workflow is for (default: the first step)")
	cmd.Flags().StringVar(&id, "id", "", "workflow id (default: generated)")
	cmd.Flags().StringVar(&system, "system", "", "system prompt applied to every step")
	cmd.Flags().BoolVar(&localOnly, "local", false, "force local-only heads for every step")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print each step's routing chain and run nothing")
	cmd.Flags().Float64Var(&maxCost, "max-cost", 0,
		"per-step cost ceiling in USD; overrides policy.yaml max_cost_usd, 0 lifts it")
	return cmd
}

// splitList reads "a, b" as [a b], dropping empty entries.
func splitList(v string) []string {
	var out []string
	for _, f := range strings.Split(v, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// attachChecks reads each N=<check> and N=<kind> onto step N, refusing a bad
// one before anything runs. Keyed by number rather than paired by position like
// --enum: a step may need several checks or none.
func attachChecks(steps []workflow.Step, checks, kinds []string) error {
	for _, spec := range checks {
		i, check, err := stepSpec("--step-check", spec, len(steps))
		if err == nil {
			_, err = parseCheck(check, "")
		}
		if err != nil {
			return fmt.Errorf("--step-check %q: %w", spec, err)
		}
		steps[i].Check = append(steps[i].Check, check)
	}
	for _, spec := range kinds {
		i, kind, err := stepSpec("--step-kind", spec, len(steps))
		if err == nil {
			steps[i].Kind, err = trust.ParseKind(kind)
		}
		if err != nil {
			return fmt.Errorf("--step-kind %q: %w", spec, err)
		}
	}
	return nil
}

// addContext stores each --context file once as a document block and gives
// its hash to every step whose --reads names the label.
func addContext(w *workflow.Workflow, contexts, reads []string) error {
	byLabel := map[string]string{}
	for _, c := range contexts {
		label, path, ok := strings.Cut(c, "=")
		if label = strings.TrimSpace(label); !ok || label == "" || strings.TrimSpace(path) == "" {
			return fmt.Errorf("--context %q: want <label>=<path>", c)
		}
		raw, err := os.ReadFile(strings.TrimSpace(path))
		if err != nil {
			return fmt.Errorf("--context %s: %w", label, err)
		}
		h, err := w.Put(workflow.BlockDocument, label, string(raw))
		if err != nil {
			return fmt.Errorf("--context %s: %w", label, err)
		}
		byLabel[label] = h
	}
	for i, r := range reads {
		for _, f := range splitList(r) {
			h, ok := byLabel[f]
			if !ok {
				return fmt.Errorf("step %d: --reads %q names no --context", i+1, f)
			}
			w.Steps[i].Reads = append(w.Steps[i].Reads, h)
		}
	}
	return nil
}

// stepSpec splits N=<value> into step N's index and the value.
func stepSpec(flag, spec string, steps int) (int, string, error) {
	n, v, ok := strings.Cut(spec, "=")
	i, err := strconv.Atoi(strings.TrimSpace(n))
	if !ok || err != nil || i < 1 || i > steps {
		return 0, "", fmt.Errorf("want %s N=<value> with N a step from 1 to %d", flag, steps)
	}
	return i - 1, v, nil
}

// parseNeeds reads "1,2" as step numbers and "" as none, which is not the
// same as leaving --needs out: that waits for every earlier step.
func parseNeeds(v string) ([]int, error) {
	out := []int{}
	for _, f := range splitList(v) {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, fmt.Errorf("%q is not a step number", f)
		}
		out = append(out, n)
	}
	return out, nil
}

// refuseStoredID is what `run --id` says about an id already stored: it
// overwrote the record and corrupted the trace of whatever was using it
// (#1168), and on a live one it started a second runner (#1162).
func refuseStoredID(id string) error {
	stored, err := workflow.Exists(id)
	if err != nil || !stored {
		return err
	}
	if w, lerr := workflow.Load(id); lerr == nil && w.Observed() == workflow.Running {
		return fmt.Errorf("workflow %s is already running; `hyctl workflow resume %s` continues it", id, id)
	}
	return fmt.Errorf("workflow %s already exists; continue it with `hyctl workflow resume %s`, or replace it with `hyctl workflow rm %s`",
		id, id, id)
}

func cmdWorkflowResume() *cobra.Command {
	var system string
	var localOnly bool
	var maxCost float64
	cmd := &cobra.Command{
		Use:   "resume <id>",
		Short: "Continue a workflow from its first incomplete step",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			w, err := workflow.Load(args[0])
			if err != nil {
				return err
			}
			// The stored settings are what the workflow started under; a flag
			// given here overrides one. Resume read neither, so a run started
			// with --system carried none from the resume on (#1168).
			if cmd.Flags().Changed("system") {
				w.System = system
			}
			if cmd.Flags().Changed("local") {
				w.LocalOnly = localOnly
			}
			if cmd.Flags().Changed("max-cost") {
				w.MaxCostUSD = &maxCost
			}
			// First, so nothing below writes to a record another process owns,
			// and so a refused resume opens no dispatcher and declares no run.
			// workflow.Run claims the heartbeat exclusively as the backstop,
			// which closes the gap between this read and acting on it (#1162).
			if w.Observed() == workflow.Running {
				return fmt.Errorf("%w: %s is being run by another process; wait for it to finish, or resume once its heartbeat has stopped",
					workflow.ErrAlreadyRunning, w.ID)
			}
			if _, ok := w.Next(); !ok {
				// Nothing is left, so the record is finished whatever status
				// the last writer stored. Left alone it read `interrupted` for
				// ever and only `rm` cleared it (#1168).
				if w.Status != workflow.Done {
					w.Status = workflow.Done
					if err := workflow.Save(w); err != nil {
						return err
					}
				}
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("nothing left to run; every step is done"))
				return nil
			}
			return runWorkflow(cmd.Context(), w)
		},
	}
	cmd.Flags().StringVar(&system, "system", "", "system prompt applied to every step (default: what it started with)")
	cmd.Flags().BoolVar(&localOnly, "local", false, "force local-only heads (default: what it started with)")
	cmd.Flags().Float64Var(&maxCost, "max-cost", 0, "per-step cost ceiling in USD (default: what it started with)")
	return cmd
}

// dryRunWorkflow prints the chain each step would route to and runs nothing.
// Nothing is stored either: a preview that saved a record would leave behind a
// workflow nobody started.
//
// A later step is previewed on its own prompt, since the prior output it would
// carry does not exist yet.
func dryRunWorkflow(ctx context.Context, w workflow.Workflow) error {
	d, err := dispatch.New(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	fmt.Fprintf(stdout, "\n  %s %s\n", cortexStyle.Render("▶ WORKFLOW · dry run"), w.ID)
	fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render(w.Task))

	r := routerFor(d, w)
	for _, s := range w.Steps {
		hint := s.Enum
		if hint == "" {
			hint = "auto"
		}
		fmt.Fprintf(stdout, "  %s %s %s\n",
			dimStyle.Render(fmt.Sprintf("[%d/%d]", s.N, len(w.Steps))), s.Title, dimStyle.Render("· "+hint))
		opts, _, err := r.options(s.Prompt, s.Enum)
		if err != nil {
			return err
		}
		opts.DryRun, opts.Domain = true, s.Kind
		res, err := d.Dispatch(ctx, s.Prompt, opts)
		if err != nil {
			return err
		}
		if opts.MaxCostUSD > 0 {
			fmt.Fprintf(stdout, "      %s\n", dimStyle.Render(fmt.Sprintf("ceiling $%.4f (%s)", opts.MaxCostUSD, opts.MaxCostSource)))
		}
		fmt.Fprintf(stdout, "      %s %s (score %d, %s)\n", cortexStyle.Render("→"), res.Head.Name, res.Head.CapScore, res.Head.Source)
		for j, f := range res.Fallbacks {
			fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("        %d. %-28s score %d  %s", j+1, f.Name, f.CapScore, f.Source)))
		}
	}
	fmt.Fprintln(stdout)
	return nil
}

// runWorkflow executes and renders one workflow.
func runWorkflow(ctx context.Context, w workflow.Workflow) error {
	d, err := dispatch.New(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	fmt.Fprintf(stdout, "\n  %s %s\n", cortexStyle.Render("▶ WORKFLOW"), w.ID)
	fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render(w.Task))

	// The workflow's task is what this run is about. Without it the cockpit
	// fell back to the first step's routing enum and listed the run as
	// "GRUNT" (#910).
	taskID := runid.New()
	runlog.DeclareRun(w.RunID, taskID, w.Task)
	defer runlog.FinishRun(w.RunID, taskID)
	// Declared, or the steps would name a parent no event writes.
	rl := runlog.New(w.RunID)
	_ = rl.Append(runlog.Event{Kind: runlog.KindTaskStarted, Agent: "workflow",
		SpanID: runlog.RequestSpanID(w.RunID), Detail: w.ID})
	defer func() {
		_ = rl.Append(runlog.Event{Kind: runlog.KindTaskFinished, Agent: "workflow",
			SpanID: runlog.RequestSpanID(w.RunID)})
	}()

	coupleFiles(&w)
	r := routerFor(d, w)
	// Progress is printed from the saver rather than a separate hook: Run
	// already saves the moment a step goes Running, which is exactly the
	// transition worth announcing, so a long workflow does not go quiet.
	total := len(w.Steps)
	announced := map[int]bool{}
	save := func(x workflow.Workflow) error {
		for _, s := range x.Steps {
			if s.Status == workflow.Running && !announced[s.N] {
				announced[s.N] = true
				hint := s.Enum
				if hint == "" {
					hint = "auto"
				}
				fmt.Fprintf(stdout, "  %s %s %s\n",
					dimStyle.Render(fmt.Sprintf("[%d/%d]", s.N, total)),
					s.Title, dimStyle.Render("· "+hint))
			}
		}
		return workflow.Save(x)
	}
	done, err := workflow.Run(ctx, w, r, save)
	if errors.Is(err, workflow.ErrAlreadyRunning) {
		// Nothing ran, so there is no table to print and no progress to claim.
		return err
	}
	printWorkflow(done)
	if last := lastOutput(done); last != "" {
		fmt.Fprintln(stdout, last)
		fmt.Fprintln(stdout)
	}
	if err != nil {
		return err
	}
	return nil
}

// coupleFiles lets the code graph in the working directory keep edits to two
// linked files apart, when any step writes a file and a graph is there.
func coupleFiles(w *workflow.Workflow) {
	for _, s := range w.Steps {
		for _, k := range s.Writes {
			if strings.HasPrefix(handoff.Key(k), "file:") {
				// A missing graph loads empty; an unreadable one only loses the coupling.
				if g, err := graph.Load(graph.DefaultPath(".")); err == nil {
					w.Coupled = g.Coupled
				}
				return
			}
		}
	}
}

// padCell pads s to n display cells, and rpadCell right-aligns in them.
//
// fmt's %-10s counts an ANSI escape as width, so every styled cell pushed the
// columns after it left on a colour terminal (#1168). lipgloss.Width is the
// same measurement internal/tui's own pad uses.
func padCell(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

func rpadCell(s string, n int) string {
	if w := lipgloss.Width(s); w < n {
		return strings.Repeat(" ", n-w) + s
	}
	return s
}

// workflowLine is the step table's one column definition, so a row cannot
// drift from the header it sits under.
func workflowLine(n, title, status, tier, head, took, cost string) string {
	return "  " + strings.Join([]string{
		padCell(n, 3),
		padCell(title, 28),
		padCell(status, 17),
		padCell(tier, 5),
		padCell(head, 18),
		rpadCell(took, 8),
		rpadCell(cost, 9),
	}, " ")
}

func workflowHeader() string {
	return workflowLine("#", "STEP", "STATUS", "TIER", "HEAD", "TIME", "COST")
}

// Cells arrive already styled and already truncated: measuring is ANSI-aware,
// cutting is not, and a half-cut escape corrupts the frame.
func workflowRow(n int, title, status, tier, head, took, cost string) string {
	return workflowLine(strconv.Itoa(n), title, status, tier, head, took, cost)
}

// The same pairing for `hyctl workflow list`, whose STATUS column is styled too.
func workflowListHeader() string {
	return "  " + padCell("ID", 22) + " " + padCell("STATUS", 10) + " " + padCell("STEPS", 8) +
		" " + rpadCell("COST", 9) + "  TASK"
}

func workflowListRow(id, status, steps, cost, task string) string {
	return "  " + padCell(id, 22) + " " + padCell(status, 10) + " " + padCell(steps, 8) +
		" " + rpadCell(cost, 9) + "  " + task
}

func printWorkflow(w workflow.Workflow) {
	// Resolved once: a run recorded as running whose process is gone is
	// interrupted, and its in-flight step is not running either (#898).
	observed := w.Observed()
	width := lipgloss.Width(workflowHeader()) - 2
	sep := dimStyle.Render("  " + strings.Repeat("─", width))
	fmt.Fprintln(stdout, sep)
	// TIER has its own column: appended to HEAD it was the first thing the
	// 18-char truncation cut, and which tier answered is the most informative
	// part of the row.
	fmt.Fprintln(stdout, workflowHeader())
	fmt.Fprintln(stdout, sep)
	for _, s := range w.Steps {
		head := dimStyle.Render("—")
		if s.Model != "" {
			head = truncLabel(s.Model, 18)
		}
		took := dimStyle.Render("—")
		if s.DurationMS > 0 {
			took = fmt.Sprintf("%.1fs", float64(s.DurationMS)/1000)
		}
		tier := dimStyle.Render("—")
		if s.Tier > 0 {
			tier = fmt.Sprintf("T%d", s.Tier)
		}
		// Only a step that answered has a cost row to agree with (#1177).
		spent := "—"
		if s.Status == workflow.Done {
			spent = fmt.Sprintf("$%.4f", s.CostUSD)
		}
		fmt.Fprintln(stdout, workflowRow(s.N, truncLabel(s.Title, 28),
			stepStatus(s, observed), tier, head, took, spent))
		if s.Escalated {
			fmt.Fprintf(stdout, "      %s\n", dimStyle.Render("↳ rerun after a failed check on "+s.FirstHead))
		}
		if s.Err != "" {
			fmt.Fprintf(stdout, "      %s\n", warnStyle.Render("↳ "+oneLine(s.Err)))
		}
		if needs := needsLabel(w, s.N-1); needs != "" {
			fmt.Fprintf(stdout, "      %s\n", dimStyle.Render("↳ "+needs))
		}
		if len(s.Writes) > 0 {
			fmt.Fprintf(stdout, "      %s\n", dimStyle.Render("↳ writes "+truncLabel(strings.Join(s.Writes, ", "), 60)))
		}
	}
	fmt.Fprintln(stdout, sep)
	done, total := w.Progress()
	fmt.Fprintf(stdout, "  %s %s  ·  %d/%d steps  ·  $%.4f\n",
		dimStyle.Render("Workflow →"), cortexStyle.Render(string(observed)), done, total, w.CostUSD())
	if done > 0 {
		checked := 0
		for _, s := range w.Steps {
			if s.Status == workflow.Done && s.Checked {
				checked++
			}
		}
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf("%d of %d done steps checked", checked, done)))
	}
	fmt.Fprintln(stdout)
	if observed == workflow.Interrupted {
		fmt.Fprintf(stdout, "  %s\n\n", warnStyle.Render(
			"the process running this is gone; continue it with `hyctl workflow resume "+w.ID+"`"))
	}
}

// needsLabel says what step i waits for, and nothing for a plain chain, where
// each step waits for every earlier one and a line per step would only repeat it.
func needsLabel(w workflow.Workflow, i int) string {
	if w.Chain() {
		return ""
	}
	n := w.Needs(i)
	if len(n) == 0 {
		return "needs nothing"
	}
	parts := make([]string, len(n))
	for j, x := range n {
		parts[j] = strconv.Itoa(x)
	}
	return "needs " + strings.Join(parts, ", ")
}

// printStepOutputs prints every completed step's output under its step, head,
// tier and cost: a run that went wrong at step 2 of 4 must be readable (#1177).
func printStepOutputs(w workflow.Workflow) {
	for _, s := range w.Steps {
		if s.Status != workflow.Done || s.Output == "" {
			continue
		}
		head := fmt.Sprintf("── step %d · %s", s.N, truncLabel(s.Title, 40))
		meta := fmt.Sprintf("%s · T%d · $%.4f", s.Model, s.Tier, s.CostUSD)
		fmt.Fprintf(stdout, "  %s\n", cortexStyle.Render(head))
		fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render(meta))
		fmt.Fprintf(stdout, "%s\n\n", s.Output)
	}
}

// lastOutput is the final completed step's output, which is the workflow's
// answer. Printing every step's output would bury it.
func lastOutput(w workflow.Workflow) string {
	for i := len(w.Steps) - 1; i >= 0; i-- {
		if w.Steps[i].Status == workflow.Done && w.Steps[i].Output != "" {
			return w.Steps[i].Output
		}
	}
	return ""
}

// stepStatus marks a done step that no check ran on, so "done" is never read as verified.
func stepStatus(s workflow.Step, observed workflow.Status) string {
	st := workflow.ObservedStep(s.Status, observed)
	switch {
	case st != workflow.Done:
		return statusLabel(st)
	case s.Checked:
		return okStyle.Render("done, checked")
	}
	return okStyle.Render("done") + warnStyle.Render(", not checked")
}

func statusLabel(s workflow.Status) string {
	switch s {
	case workflow.Done:
		return okStyle.Render("done")
	case workflow.Failed:
		return warnStyle.Render("failed")
	case workflow.Running:
		return cortexStyle.Render("running")
	case workflow.Interrupted:
		return warnStyle.Render("interrupted")
	default:
		return dimStyle.Render("pending")
	}
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return truncLabel(s, 60)
}

func cmdWorkflowList() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List stored workflows, newest first",
		RunE: func(_ *cobra.Command, _ []string) error {
			list, err := workflow.List()
			if err != nil {
				return err
			}
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(list)
			}
			if len(list) == 0 {
				fmt.Fprintf(stdout, "\n  %s\n\n", dimStyle.Render("no workflows yet; start one with `hyctl workflow run --step ...`"))
				return nil
			}
			sep := dimStyle.Render("  " + strings.Repeat("─", 66))
			fmt.Fprintln(stdout)
			fmt.Fprintln(stdout, workflowListHeader())
			fmt.Fprintln(stdout, sep)
			for _, w := range list {
				done, total := w.Progress()
				fmt.Fprintln(stdout, workflowListRow(truncLabel(w.ID, 22), statusLabel(w.Observed()),
					fmt.Sprintf("%d/%d", done, total),
					fmt.Sprintf("$%.4f", w.CostUSD()),
					truncLabel(oneLine(w.Task), 30)))
			}
			fmt.Fprintln(stdout)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

func cmdWorkflowShow() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show one workflow's steps, heads, per-step cost and every step's output",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			w, err := workflow.Load(args[0])
			if err != nil {
				return err
			}
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(w)
			}
			fmt.Fprintf(stdout, "\n  %s %s  ·  %s\n", cortexStyle.Render("▶ WORKFLOW"), w.ID,
				dimStyle.Render(createdAge(w.Created)))
			fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render(w.Task))
			printWorkflow(w)
			printStepOutputs(w)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

func cmdWorkflowRemove() *cobra.Command {
	return &cobra.Command{
		Use:   "rm <id>",
		Short: "Delete a stored workflow",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := workflow.Delete(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  %s %s\n", dimStyle.Render("removed"), args[0])
			return nil
		},
	}
}

// createdAge renders a stored RFC3339Nano timestamp as an age, falling back to
// the raw value rather than hiding a timestamp it cannot parse. The rendering
// itself is humanAge, already in main.go.
func createdAge(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return humanAge(time.Since(t))
}
