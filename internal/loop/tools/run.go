// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"time"

	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/sandbox"
)

type runTool struct{ env Env }

// Run is a shell command in the task directory, asked of the ledger first, with
// no credential variables, no network unless Env.Net, and cut off at the env's timeout.
func Run(env Env) loop.Tool { return runTool{env} }

// OfflineNote goes with the result of a command that failed offline, since a
// missing network rarely says so itself.
const OfflineNote = "[commands run without network access; hyctl run --agent --net allows it]"

func (runTool) Def() loop.ToolDef {
	return def("run", "Run a shell command in the task directory. Returns the exit status and the output.",
		`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`)
}

func (t runTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var a struct{ Command string }
	if err := json.Unmarshal(args, &a); err != nil || a.Command == "" {
		return "", errors.New(`run needs {"command": "..."}`)
	}
	if err := t.env.ask("run", a.Command, ledger.Exec, map[string]any{"command": a.Command, "dir": t.env.Dir}); err != nil {
		return "", err
	}
	timeout := t.env.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := sandbox.FilterEnv(exec.CommandContext(ctx, shell[0], append(shell[1:], a.Command)...), nil)
	cmd.Dir = t.env.Dir
	if err := sandbox.WithLimits(cmd, t.env.MemMB, t.env.CPUSeconds); err != nil {
		return "", err
	}
	note := ""
	if !t.env.Net && sandbox.Offline(cmd) == nil {
		note = "\n" + OfflineNote
	}
	out := newClip(t.env.cap())
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("timed out after %s\n%s", timeout.Round(time.Second), out) + note, nil
	case errors.As(err, &exit):
		return fmt.Sprintf("exit %d\n%s", exit.ExitCode(), out) + note, nil
	case err != nil:
		return "", err
	}
	return "exit 0\n" + out.String(), nil
}

var shell = func() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd", "/C"}
	}
	return []string{"sh", "-c"}
}()
