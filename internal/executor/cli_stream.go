// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/sandbox"
	"github.com/ankit373/hydra/internal/util"
)

// ExecuteStream forwards the child's stdout as it arrives.
//
// The only difference from Execute is where cmd.Stdout points: exec already
// copies a non-*os.File Stdout through a pipe while the child runs, so the
// output was always arriving incrementally and simply had nowhere to go.
func (e *CLIExecutor) ExecuteStream(ctx context.Context, req Request, onDelta OnDelta) (*Response, error) {
	tmpl, ok := cliTemplates[req.Head.Provider]
	if !ok {
		tmpl, ok = cliTemplates[req.Head.ID]
	}
	if !ok {
		// Same refusal as Execute, and worded identically on purpose: a head
		// with no template is unrunnable either way, and two paths reporting
		// it differently is how a surface starts guessing.
		return nil, fmt.Errorf("no CLI template for head %q (provider %q)", req.Head.ID, req.Head.Provider)
	}

	// A structured answer only exists once the whole output is read, so it
	// arrives as one delta. Its first token is that moment, as with a tool
	// that block-buffers its stdout.
	if tmpl.parse != nil {
		resp, err := e.Execute(ctx, req)
		if err != nil {
			return nil, err
		}
		if resp.Output != "" && onDelta != nil {
			onDelta(resp.Output)
		}
		resp.TTFT = resp.Duration
		return resp, nil
	}

	args := tmpl.buildArgs(req.Prompt)
	cmd := sandbox.Harden(exec.CommandContext(ctx, req.Head.Executable, args...))
	env, closeGate, err := gateIfLocalOnly(ctx, req.Head, headEnv(req.Head))
	if err != nil {
		return nil, err
	}
	defer closeGate()
	cmd.Env = env
	if err := sandbox.WithLimits(cmd, req.MaxMemoryMB, req.MaxCPUSeconds); err != nil {
		return nil, err
	}
	if tmpl.stdinPrompt {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}

	start := time.Now()
	sink := newDeltaSink(onDelta, start)
	stderr := util.NewAccumulator(64 << 10)
	cmd.Stdout = sink
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		return nil, &CLIError{Head: req.Head.ID, Err: err, Stderr: stderr.String()}
	}

	// Trimmed for the Response the same way Execute trims it, while the deltas
	// already forwarded are untrimmed: a surface renders what arrived, and
	// trailing whitespace it already printed is not worth retracting.
	resp, err := tmpl.finish(req.Head.ID, req.Prompt, sink.output())
	if err != nil {
		return nil, &CLIError{Head: req.Head.ID, Err: err, Stderr: stderr.String()}
	}
	resp.Duration = measured(time.Since(start))
	resp.Model = req.Head.ID
	resp.Truncated = sink.truncated()
	// Measured here, unlike Execute which has no first-token moment to
	// observe. A tool that block-buffers its stdout reports its exit as
	// the first token, which is honest: that is when output appeared.
	resp.TTFT = sink.firstTokenAt()
	return resp, nil
}

var _ StreamingExecutor = (*CLIExecutor)(nil)
