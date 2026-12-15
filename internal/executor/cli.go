// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/sandbox"
	"github.com/ankit373/hydra/internal/util"
)

// CLIExecutor runs a prompt via a subprocess CLI tool.
type CLIExecutor struct{}

func (e *CLIExecutor) Execute(ctx context.Context, req Request) (*Response, error) {
	tmpl, ok := cliTemplates[req.Head.Provider]
	if !ok {
		tmpl, ok = cliTemplates[req.Head.ID]
	}
	if !ok {
		return nil, fmt.Errorf("no CLI template for head %q (provider %q)", req.Head.ID, req.Head.Provider)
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

	stdout := util.NewAccumulator(0)
	stderr := util.NewAccumulator(64 << 10)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	if err := cmd.Run(); err != nil {
		return nil, &CLIError{Head: req.Head.ID, Err: err, Stderr: stderr.String()}
	}

	resp, err := tmpl.finish(req.Head.ID, req.Prompt, stdout.String())
	if err != nil {
		return nil, &CLIError{Head: req.Head.ID, Err: err, Stderr: stderr.String()}
	}
	resp.Duration = measured(time.Since(start))
	resp.Model = req.Head.ID
	resp.Truncated = stdout.Truncated()
	return resp, nil
}

// errCLIFailed marks a parse that read the CLI's own report of a failed run.
// There is no answer to fall back to, so the call fails like a non-zero exit.
var errCLIFailed = errors.New("the CLI reported a failed run")

// cliParsed is what a template's parser reads out of a CLI's structured output.
// InputTokens is the whole prompt; the cache counts are parts of it.
type cliParsed struct {
	Answer           string
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	CostUSD          float64 // 0 when the CLI reports no cost
	Events           []cliEvent
}

// cliEvent is something the agent did on its own: a command it ran or a file
// it changed. Parsed here; logging them is #1906.
type cliEvent struct {
	Kind   string // "command" or "file_change"
	Detail string
}

// finish turns a CLI's stdout into a Response. A parser's answer and reported
// usage replace the char/4 estimate; when it cannot read the output, the
// output is kept as plain text, so a CLI upgrade never loses the answer.
func (t cliTemplate) finish(headID, prompt, stdout string) (*Response, error) {
	output := strings.TrimSpace(stdout)
	if t.parse != nil {
		p, err := t.parse([]byte(output))
		if err == nil {
			writeTokenSidecar(headID, "cli", "reported", p.InputTokens, p.OutputTokens)
			return &Response{
				Output:           strings.TrimSpace(p.Answer),
				InputTokens:      p.InputTokens,
				OutputTokens:     p.OutputTokens,
				CacheReadTokens:  p.CacheReadTokens,
				CacheWriteTokens: p.CacheWriteTokens,
				CostUSD:          p.CostUSD,
			}, nil
		}
		if errors.Is(err, errCLIFailed) {
			return nil, err
		}
		log.Printf("warning: %s output not parsed (%v), reading it as plain text", headID, err)
	}

	promptTokens := EstimateTokens(prompt)
	responseTokens := EstimateTokens(output)
	writeTokenSidecar(headID, "cli", "estimate", promptTokens, responseTokens)
	return &Response{
		Output:       output,
		InputTokens:  promptTokens,
		OutputTokens: responseTokens,
		// The CLI reported no usage, or none we could read: char/4 estimates,
		// same heuristic as the agy executor.
		TokensEstimated: true,
	}, nil
}

// cliTemplate describes how to invoke a specific AI CLI tool.
type cliTemplate struct {
	args        []string // positional args before the prompt; use "" as prompt placeholder
	stdinPrompt bool     // if true, prompt is passed via stdin instead of args
	// parse reads the CLI's structured output, nil for plain text.
	parse func(stdout []byte) (cliParsed, error)
}

func (t cliTemplate) buildArgs(prompt string) []string {
	var out []string
	for _, a := range t.args {
		if a == "" {
			out = append(out, prompt)
		} else {
			out = append(out, a)
		}
	}
	return out
}

// cliTemplates maps provider ID (or head ID) to invocation template.
// To add a new CLI tool, add an entry here and in capabilities/data.json.
var cliTemplates = map[string]cliTemplate{
	// claude --print --output-format json "<prompt>"
	// (https://code.claude.com/docs/en/cli-reference, https://code.claude.com/docs/en/headless).
	"anthropic": {args: []string{"--print", "--output-format", "json", ""}, parse: parseClaudeJSON},
	// codex exec --json "<prompt>": bare codex opens its TUI (#491). exec refuses to run outside a
	// git repo unless told; it stays read-only (https://learn.chatgpt.com/docs/non-interactive-mode).
	"openai": {args: []string{"exec", "--json", "--skip-git-repo-check", ""}, parse: parseCodexJSON},
	// gemini --output-format json --prompt "<prompt>": --prompt forces headless mode
	// (google-gemini/gemini-cli docs/cli/headless.md, docs/cli/cli-reference.md). Needs
	// v0.6.0 or newer: an older gemini rejects the flag and the call fails.
	"google":      {args: []string{"--output-format", "json", "--prompt", ""}, parse: parseGeminiJSON},
	"antigravity": {args: []string{"--print", ""}}, // agy --print "<prompt>", bare agy launches its interactive TUI and, unlike codex, still exits 0 (#492)
	"cursor":      {args: []string{"--stdio"}, stdinPrompt: true},
	"amazon":      {args: []string{""}},                       // kiro "<prompt>"
	"codeium":     {args: []string{""}},                       // windsurf "<prompt>"
	"github":      {args: []string{"copilot", "suggest", ""}}, // gh-copilot
	"sourcegraph": {args: []string{"ask", ""}},                // cody ask "<prompt>"
	"continue":    {stdinPrompt: true},
	"amp":         {args: []string{""}},
}
