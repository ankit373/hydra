// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/loop/tools"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/sandbox"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/util"
)

// ServeURLEnv points `hyctl run --agent` at a running `hyctl serve`.
const ServeURLEnv = "HYDRA_SERVE_URL"

func cmdRun() *cobra.Command {
	var (
		agent      bool
		dir, kind  string
		toolSpec   string
		maxSteps   int
		maxCost    float64
		localOnly  bool
		net        bool
		keepResult int
		checkSpecs []string
		protect    []string
		retries    int
	)
	cmd := &cobra.Command{
		Use:   "run --agent \"<task>\"",
		Short: "Work on a task in a loop of tool calls, through hyctl serve",
		Long: "Runs hydra's thin agent loop: the model reads files, runs commands or edits, one\n" +
			"step at a time, until it answers with no tool call or a cap ends the run.\n\n" +
			"It talks to the router only through hyctl serve: the one at $" + ServeURLEnv + "\n" +
			"(token in HYDRA_SERVE_TOKEN), or else one it starts on a loopback port with a\n" +
			"fresh token and stops at the end. --local keeps that server to local models.\n\n" +
			"--tools takes a profile, `read` (read, list, search, notes) or `code` (run, read,\n" +
			"edit, notes), or tool names joined by commas. With none, --kind picks: extraction,\n" +
			"summary, answer and writing get `read`, anything else `code`. Commands are asked\n" +
			"of the MCP ledger first and run with no credential variables or network; edits are\n" +
			"checked and rolled back on a failed check. Old tool results are masked once more\n" +
			"than --keep-results are in.\n\n" +
			"--net gives those commands the network back, for work such as go mod download or\n" +
			"tests that open a local port. Where a machine cannot cut it, the run says so and\n" +
			"goes on. A cmd: check gets the same, since it can run code the model wrote.\n\n" +
			"--check judges each answer, with the specs hyctl dispatch --check takes. A cmd:\n" +
			"check runs in --dir and need not name {answer} or {file}. A failed check goes\n" +
			"back to the model, at most --retries times, before the run ends not verified.\n" +
			"Such a cmd: check also runs once before the first step: if it passes then, a\n" +
			"later pass is marked weak.\n\n" +
			"--protect names the files the check reads. If one changed by the time an answer\n" +
			"is judged, the run ends \"not verified: check files changed\".",
		Example: "  hyctl run --agent \"make the tests in ./pkg pass\" --local\n" +
			"  hyctl run --agent \"make the tests in ./pkg pass\" --check 'cmd:go test ./pkg'\n" +
			"  hyctl run --agent \"fix the parser\" --check 'cmd:go test ./parser' --protect 'parser/*_test.go'\n" +
			"  hyctl run --agent --kind summary \"summarise the reports in ./q3\" --dir ./q3\n" +
			"  hyctl run --agent --tools run,read \"why does make build fail?\" --max-steps 10",
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if !agent {
				return errors.New("hyctl run needs --agent; it is the only mode so far")
			}
			ctx := c.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if toolSpec == "" {
				toolSpec = tools.ProfileFor(kind)
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			return runAgent(ctx, stdout, agentRun{
				task: args[0], dir: abs, tools: toolSpec, maxSteps: maxSteps,
				maxCost: maxCost, localOnly: localOnly, net: net, keep: keepResult,
				checks: checkSpecs, protect: protect, retries: retries,
			})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&agent, "agent", false, "run the thin agent loop on the task")
	f.StringVar(&dir, "dir", ".", "task directory; tools cannot reach outside it")
	f.StringVar(&kind, "kind", "", "kind of work, which picks the default tools")
	f.StringVar(&toolSpec, "tools", "", "profile (read, code) or tool names: run,read,edit,list,search,notes")
	f.IntVar(&maxSteps, "max-steps", loop.DefaultMaxSteps, "most model turns")
	f.Float64Var(&maxCost, "max-cost", 0, "stop once the run has cost this many USD (0 for no cap)")
	f.BoolVar(&localOnly, "local", false, "only local models answer (the server this command starts)")
	f.BoolVar(&net, "net", false, "let the model's commands and cmd: checks use the network")
	f.IntVar(&keepResult, "keep-results", tools.DefaultKeepResults, "recent tool results each request keeps whole")
	f.StringArrayVar(&checkSpecs, "check", nil, "check each answer must pass (repeatable): "+strings.Join(checks.Specs, ", "))
	f.StringArrayVar(&protect, "protect", nil, "files the --check reads, as a glob under --dir; a change to one ends the run not verified (repeatable)")
	f.IntVar(&retries, "retries", 1, "failed checks sent back to the model before the run ends")
	return cmd
}

type agentRun struct {
	task, dir, tools string
	maxSteps, keep   int
	maxCost          float64
	localOnly, net   bool
	checks, protect  []string
	retries          int
}

const agentSystem = "You work on the task in the directory you are given, with the tools offered. " +
	"Call one tool at a time and read its result before the next. " +
	"When the task is done, reply with the answer and no tool call."

func runAgent(ctx context.Context, w io.Writer, a agentRun) error {
	// The local user typed these, so cmd: is allowed; it runs in the task directory.
	// It can run code the model wrote, so it gets the network only when the model's commands do.
	opt := checks.Options{Cmd: true, Dir: a.dir, Offline: !a.net}
	for _, spec := range a.checks {
		if _, err := checks.Parse(spec, "", opt); err != nil {
			return fmt.Errorf("--check %q: %w", spec, err)
		}
	}
	if len(a.protect) > 0 {
		if len(a.checks) == 0 {
			return errors.New("--protect guards what a --check reads, so it needs one")
		}
		// Before the check runs, so a bad glob costs nothing.
		if _, err := checks.Protect(a.dir, a.protect); err != nil {
			return fmt.Errorf("--protect: %w", err)
		}
	}
	client, stop, err := agentClient(ctx, a.localOnly)
	if err != nil {
		return err
	}
	defer stop()

	runID, taskID := runid.New(), runid.New()
	runlog.DeclareRun(runID, taskID, a.task)
	defer runlog.FinishRun(runID, taskID)
	ts, err := tools.Select(tools.Env{Dir: a.dir, Net: a.net, RunID: runID, TaskID: taskID}, a.tools)
	if err != nil {
		return err
	}
	judge := &agentChecks{specs: a.checks, opt: opt, runID: runID, taskID: taskID}
	cfg := loop.Config{
		Client: client, Tools: ts, MaxSteps: a.maxSteps, MaxCostUSD: a.maxCost,
		Compact: tools.Masker(a.keep), Retries: a.retries,
		OnStep: func(s loop.Step) {
			line := stepLine(s)
			fmt.Fprintf(w, "step %d  %s\n", s.N, line)
			_ = runlog.New(runID).Append(runlog.Event{Kind: runlog.KindLoopStep, TaskID: taskID, Detail: line,
				Meta: map[string]any{"step": s.N, "result_bytes": s.ResultBytes, "saved_bytes": s.SavedBytes}})
		},
	}
	if len(a.checks) > 0 {
		cfg.Check = judge.check
	}
	if slices.ContainsFunc(ts, func(t loop.Tool) bool { return t.Def().Function.Name == "run" }) ||
		slices.ContainsFunc(a.checks, isCmdCheck) {
		fmt.Fprintln(w, networkLine(a.net, sandbox.NetworkIsolation()))
	}
	judge.before(ctx, w)
	task := "Task directory: " + a.dir + "\n\n" + a.task
	if len(a.protect) > 0 {
		// After the first check, so files it writes itself are not a change.
		if judge.protected, err = checks.Protect(a.dir, a.protect); err != nil {
			return fmt.Errorf("--protect: %w", err)
		}
		task += "\n\nDo not add, change or remove files matching " + strings.Join(a.protect, ", ") +
			". If you do, the work counts as not verified."
	}
	res, err := loop.Run(ctx, cfg, agentSystem, task)
	if err != nil {
		return fmt.Errorf("after %d steps: %w", res.Steps, err)
	}
	if res.Answer != "" {
		fmt.Fprintf(w, "\n%s\n\n", res.Answer)
	}
	fmt.Fprintf(w, "stopped: %s after %d steps, $%.4f  verdict: %s  run %s\n",
		res.Stop, res.Steps, res.CostUSD, judge.verdict(res), runID)
	return nil
}

func isCmdCheck(spec string) bool { return strings.HasPrefix(spec, "cmd:") }

// networkLine says whether the model's commands and cmd: checks can reach the network.
// isolation is why this machine cannot cut it, nil when it can.
func networkLine(net bool, isolation error) string {
	switch {
	case net:
		return "network: on for the model's commands and cmd: checks (--net)"
	case isolation != nil:
		return util.SafeTerminal(fmt.Sprintf("network: ON for the model's commands and cmd: checks, this machine cannot turn it off (%v)", isolation))
	}
	return "network: off for the model's commands and cmd: checks, --net turns it on"
}

// agentChecks judges each answer with every --check and keeps the last verdicts.
type agentChecks struct {
	specs         []string
	opt           checks.Options
	runID, taskID string
	protected     *checks.Protected // nil without --protect

	weak    map[string]bool // specs that passed before the first step
	seen    map[string]bool // specs whose output went back to the model
	attempt int
	cut     bool   // a check that failed had no network
	changed string // the protected files that changed, "" when none did
	last    verified
}

const checkFailedNotice = "The check failed, so the task is not done yet. Fix what it reports, then answer again."

const checkFilesChanged = "check files changed"

const offlineHint = " (it had no network, --net allows it)"

// offline reports whether spec ran with the network cut, which can be why it failed.
func (c *agentChecks) offline(spec string) bool {
	return c.opt.Offline && isCmdCheck(spec) && sandbox.NetworkIsolation() == nil
}

// before runs each check that needs no answer once, ahead of the first step.
// One that passes already says little when it passes again.
func (c *agentChecks) before(ctx context.Context, w io.Writer) {
	c.weak, c.seen = map[string]bool{}, map[string]bool{}
	for _, spec := range c.specs {
		if checks.ReadsAnswer(spec) {
			continue
		}
		v := c.run(ctx, spec, "", "")
		state := "fails"
		if c.offline(spec) {
			state += offlineHint
		}
		switch {
		case !v.Checked:
			state = "could not run: " + oneLine(v.Detail)
		case v.Passed:
			c.weak[spec] = true
			state = "already passes, so a later pass is weak evidence"
		}
		fmt.Fprintln(w, util.SafeTerminal(fmt.Sprintf("before the first step, %s %s", v.Source, state)))
	}
}

func (c *agentChecks) run(ctx context.Context, spec, answer, prompt string) checks.Verdict {
	v, err := checks.Run(ctx, spec, answer, prompt, c.opt)
	if err != nil {
		return checks.Verdict{Source: spec, Detail: err.Error()}
	}
	return v
}

// check runs every spec on the answer, grounded in what the run has seen, and
// files each verdict as a check span in the run.
func (c *agentChecks) check(ctx context.Context, answer string, history []loop.Message) loop.Verdict {
	var seen []string
	for _, m := range history {
		if m.Role != "assistant" {
			seen = append(seen, m.Content)
		}
	}
	prompt := strings.Join(seen, "\n\n")
	c.attempt++
	c.last, c.cut = verified{}, false
	c.changed = c.changedFiles()
	var failed []string
	for _, spec := range c.specs {
		var v checks.Verdict
		if c.changed != "" {
			// Its verdict would mean nothing, and it might run what the model wrote over it.
			parsed, _ := checks.Parse(spec, "", c.opt)
			v = checks.Verdict{Source: parsed.Source, Detail: checkFilesChanged + ": " + c.changed}
		} else {
			v = c.run(ctx, spec, answer, prompt)
		}
		logCheckMeta(c.runID, c.taskID, v, map[string]any{
			"attempt": c.attempt, "saw_output": c.seen[spec], "weak": c.weak[spec]})
		c.last.add(v.Source, v.Checked, v.Passed, v.Detail)
		if v.Checked && !v.Passed {
			line := v.Source + ": " + v.Detail
			if c.offline(spec) {
				c.cut = true
				line += "\n" + tools.OfflineNote
			}
			failed = append(failed, line)
			c.seen[spec] = true
		}
	}
	v := loop.Verdict{Checked: len(c.last.unchecked) == 0, Passed: len(failed) == 0}
	if !v.Passed {
		// The detail can quote what the model wrote, so it goes back fenced.
		v.Feedback = checkFailedNotice + "\n\n" + util.WrapUntrusted("CHECK RESULT", strings.Join(failed, "\n"))
	}
	return v
}

// changedFiles names the protected files that changed. Not being able to look counts as a change.
func (c *agentChecks) changedFiles() string {
	if c.protected == nil {
		return ""
	}
	files, err := c.protected.Changed()
	if err != nil {
		return err.Error()
	}
	const show = 5
	if n := len(files) - show; n > 0 {
		files = append(files[:show], fmt.Sprintf("and %d more", n))
	}
	return strings.Join(files, ", ")
}

// verdict is the closing line's verdict: not checked without --check or an answer.
func (c *agentChecks) verdict(res loop.Result) string {
	switch {
	case len(c.specs) == 0:
		return "not checked"
	case res.Verdict == nil:
		return "not checked: no answer to check"
	case c.changed != "":
		return util.SafeTerminal("not verified: " + checkFilesChanged + " (" + c.changed + ")")
	}
	switch c.last.status() {
	case groundUnsupported:
		hint := ""
		if c.cut {
			hint = offlineHint
		}
		return util.SafeTerminal("not verified, failed " + c.last.why() + hint)
	case groundNotChecked:
		return util.SafeTerminal("not checked: " + c.last.why())
	}
	out := "passed " + strings.Join(c.last.passed, ", ")
	if c.attempt > 1 {
		out += fmt.Sprintf(" on attempt %d, after a failed check was sent back", c.attempt)
	}
	// Every check passed, so passed lines up with specs.
	var weak []string
	for i, spec := range c.specs {
		if c.weak[spec] {
			weak = append(weak, c.last.passed[i])
		}
	}
	if len(weak) > 0 {
		out += " (weak: " + strings.Join(weak, ", ") + " already passed before the first step)"
	}
	return util.SafeTerminal(out)
}

// stepLine is one step for a person: each call with its arguments cut short, and the result size.
func stepLine(s loop.Step) string {
	calls := make([]string, len(s.Calls))
	for i, c := range s.Calls {
		args := []rune(c.Function.Arguments)
		if len(args) > 60 {
			args = append(args[:57], []rune("...")...)
		}
		// The model wrote these, so no escape sequence reaches the terminal.
		calls[i] = util.SafeTerminal(c.Function.Name + " " + string(args))
	}
	line := fmt.Sprintf("%s  -> %d bytes", strings.Join(calls, ", "), s.ResultBytes)
	if s.SavedBytes > 0 {
		line += fmt.Sprintf(" (%d masked)", s.SavedBytes)
	}
	return line
}

// agentClient is the serve at ServeURLEnv, or one started here and stopped by the returned func.
func agentClient(ctx context.Context, localOnly bool) (*loop.Client, func(), error) {
	if url := os.Getenv(ServeURLEnv); url != "" {
		if localOnly {
			return nil, nil, fmt.Errorf("--local cannot reach the server at %s; start that one with --local", ServeURLEnv)
		}
		return &loop.Client{URL: url, Token: os.Getenv("HYDRA_SERVE_TOKEN"), Model: "hydra"}, func() {}, nil
	}
	return startServe(ctx, localOnly)
}

// startServe runs hyctl serve in this process on a loopback port with a token
// nobody else has, and stops it, waiting for it to drain, when stop is called.
func startServe(ctx context.Context, localOnly bool) (*loop.Client, func(), error) {
	d, err := dispatch.New(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("dispatcher init: %w", err)
	}
	if err := restrictServeHeads(d, nil, false, localOnly); err != nil {
		d.Close()
		return nil, nil, err
	}
	token := rand.Text()
	ln, err := serve.Listen("127.0.0.1:0", token)
	if err != nil {
		d.Close()
		return nil, nil, err
	}
	r := serveRouter{d: d, defaultEnum: dispatch.ServedDefaultEnum, localOnly: localOnly}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = serve.Serve(ctx, ln, serve.Handler(r, nil, nil, token), token)
	}()
	stop := func() {
		cancel()
		<-done
		d.Close()
	}
	return &loop.Client{URL: "http://" + ln.Addr().String(), Token: token, Model: "hydra"}, stop, nil
}
