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
	"strings"

	"github.com/spf13/cobra"

	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/loop/tools"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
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
		keepResult int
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
			"of the MCP ledger first and run confined; edits are checked and rolled back on a\n" +
			"failed check. Old tool results are masked once more than --keep-results are in.",
		Example: "  hyctl run --agent \"make the tests in ./pkg pass\" --local\n" +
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
				maxCost: maxCost, localOnly: localOnly, keep: keepResult,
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
	f.IntVar(&keepResult, "keep-results", tools.DefaultKeepResults, "recent tool results each request keeps whole")
	return cmd
}

type agentRun struct {
	task, dir, tools string
	maxSteps, keep   int
	maxCost          float64
	localOnly        bool
}

const agentSystem = "You work on the task in the directory you are given, with the tools offered. " +
	"Call one tool at a time and read its result before the next. " +
	"When the task is done, reply with the answer and no tool call."

func runAgent(ctx context.Context, w io.Writer, a agentRun) error {
	client, stop, err := agentClient(ctx, a.localOnly)
	if err != nil {
		return err
	}
	defer stop()

	runID, taskID := runid.New(), runid.New()
	runlog.DeclareRun(runID, taskID, a.task)
	defer runlog.FinishRun(runID, taskID)
	ts, err := tools.Select(tools.Env{Dir: a.dir, RunID: runID, TaskID: taskID}, a.tools)
	if err != nil {
		return err
	}
	cfg := loop.Config{
		Client: client, Tools: ts, MaxSteps: a.maxSteps, MaxCostUSD: a.maxCost,
		Compact: tools.Masker(a.keep),
		OnStep: func(s loop.Step) {
			line := stepLine(s)
			fmt.Fprintf(w, "step %d  %s\n", s.N, line)
			_ = runlog.New(runID).Append(runlog.Event{Kind: runlog.KindLoopStep, TaskID: taskID, Detail: line,
				Meta: map[string]any{"step": s.N, "result_bytes": s.ResultBytes, "saved_bytes": s.SavedBytes}})
		},
	}
	res, err := loop.Run(ctx, cfg, agentSystem, "Task directory: "+a.dir+"\n\n"+a.task)
	if err != nil {
		return fmt.Errorf("after %d steps: %w", res.Steps, err)
	}
	if res.Answer != "" {
		fmt.Fprintf(w, "\n%s\n\n", res.Answer)
	}
	fmt.Fprintf(w, "stopped: %s after %d steps, $%.4f  verdict: not checked  run %s\n",
		res.Stop, res.Steps, res.CostUSD, runID)
	return nil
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
		_ = serve.Serve(ctx, ln, serve.Handler(r, nil, nil, token))
	}()
	stop := func() {
		cancel()
		<-done
		d.Close()
	}
	return &loop.Client{URL: "http://" + ln.Addr().String(), Token: token, Model: "hydra"}, stop, nil
}
