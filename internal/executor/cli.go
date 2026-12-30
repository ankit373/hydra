// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"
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

	env, closeGate, err := gateIfLocalOnly(ctx, req.Head, headEnv(req.Head))
	if err != nil {
		return nil, err
	}
	defer closeGate()

	start := time.Now()
	stdout, stderr, err := tmpl.run(ctx, req, env)
	if stdout == nil {
		return nil, err
	}
	if err != nil && tmpl.rejectedFlag(stderr.String()) {
		// The CLI stopped at argument parsing, so nothing ran and the rerun cannot repeat a paid call.
		log.Printf("warning: %s CLI is too old for its JSON output flag, running it without", req.Head.ID)
		tmpl = cliTemplate{args: tmpl.plainArgs}
		if stdout, stderr, err = tmpl.run(ctx, req, env); stdout == nil {
			return nil, err
		}
	}
	if err != nil {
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

// run starts the CLI once with the template's args and waits for it. Nil
// buffers mean the command could not be set up.
func (t cliTemplate) run(ctx context.Context, req Request, env []string) (stdout, stderr *util.Accumulator, err error) {
	cmd := sandbox.Harden(exec.CommandContext(ctx, req.Head.Executable, t.buildArgs(req.Prompt)...))
	cmd.Env = env
	if err := sandbox.WithLimits(cmd, req.MaxMemoryMB, req.MaxCPUSeconds); err != nil {
		return nil, nil, err
	}
	if t.stdinPrompt {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}
	stdout = util.NewAccumulator(0)
	stderr = util.NewAccumulator(64 << 10)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return stdout, stderr, cmd.Run()
}

// ansiEscape matches terminal colour codes, which clap can wrap around the rejected flag.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// rejectedFlag reports whether stderr is the CLI's argument parser refusing the
// JSON flag: some line holds every string in t.rejected.
func (t cliTemplate) rejectedFlag(stderr string) bool {
	if len(t.rejected) == 0 || t.plainArgs == nil {
		return false
	}
	for _, line := range strings.Split(ansiEscape.ReplaceAllString(stderr, ""), "\n") {
		if containsAll(line, t.rejected) {
			return true
		}
	}
	return false
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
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
	Events           []AgentEvent
	NoUsage          bool // the output has no token counts, so finish estimates them
}

// finish turns a CLI's stdout into a Response. A parser's answer and reported
// usage replace the char/4 estimate; when it cannot read the output, the
// output is kept as plain text, so a CLI upgrade never loses the answer.
func (t cliTemplate) finish(headID, prompt, stdout string) (*Response, error) {
	output := strings.TrimSpace(stdout)
	if t.parse != nil {
		p, err := t.parse([]byte(output))
		if err == nil {
			answer, source := strings.TrimSpace(p.Answer), "reported"
			if p.NoUsage {
				p.InputTokens, p.OutputTokens, source = EstimateTokens(prompt), EstimateTokens(answer), "estimate"
			}
			writeTokenSidecar(headID, "cli", source, p.InputTokens, p.OutputTokens)
			return &Response{
				Output:           answer,
				InputTokens:      p.InputTokens,
				OutputTokens:     p.OutputTokens,
				CacheReadTokens:  p.CacheReadTokens,
				CacheWriteTokens: p.CacheWriteTokens,
				CostUSD:          p.CostUSD,
				AgentEvents:      p.Events,
				TokensEstimated:  p.NoUsage,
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
	// args is the argv. "" is the prompt, and must follow "--"; a flag ending
	// in "=" takes the prompt as its value instead. Either way a prompt that
	// starts with "-" cannot be read as a flag.
	args        []string
	stdinPrompt bool // if true, prompt is passed via stdin instead of args
	// parse reads the CLI's structured output, nil for plain text.
	parse func(stdout []byte) (cliParsed, error)
	// rejected is what a CLI too old for the JSON flag prints on one stderr
	// line; Execute then reruns it once with plainArgs.
	rejected  []string
	plainArgs []string
}

func (t cliTemplate) buildArgs(prompt string) []string {
	var out []string
	for _, a := range t.args {
		switch {
		case a == "":
			out = append(out, prompt)
		case strings.HasSuffix(a, "="):
			out = append(out, a+prompt)
		default:
			out = append(out, a)
		}
	}
	return out
}

// cliTemplates maps provider ID (or head ID) to invocation template.
// To add a new CLI tool, add an entry here and in capabilities/data.json.
var cliTemplates = map[string]cliTemplate{
	// claude --print --output-format json -- "<prompt>"
	// (https://code.claude.com/docs/en/cli-reference, https://code.claude.com/docs/en/headless).
	// --output-format arrived in 0.2.66; older builds fail in commander with this line.
	"anthropic": {
		args: []string{"--print", "--output-format", "json", "--", ""}, parse: parseClaudeJSON,
		rejected:  []string{"error: unknown option '--output-format'"},
		plainArgs: []string{"--print", "--", ""},
	},
	// codex exec --json -- "<prompt>": bare codex opens its TUI (#491). exec refuses to run outside a
	// git repo unless told; it stays read-only (https://learn.chatgpt.com/docs/non-interactive-mode).
	// exec --json arrived in rust-v0.8.0 (openai/codex#1603); older builds fail in clap with this line.
	"openai": {
		args: []string{"exec", "--json", "--skip-git-repo-check", "--", ""}, parse: parseCodexJSON,
		rejected:  []string{"unexpected argument '--json' found"},
		plainArgs: []string{"exec", "--skip-git-repo-check", "--", ""},
	},
	// gemini --output-format json --prompt="<prompt>": --prompt forces headless mode
	// (google-gemini/gemini-cli docs/cli/headless.md, docs/cli/cli-reference.md). --output-format
	// arrived in v0.6.0; older builds fail in strict yargs with "Unknown arguments: output-format, outputFormat".
	"google": {
		args: []string{"--output-format", "json", "--prompt="}, parse: parseGeminiJSON,
		rejected:  []string{"Unknown argument", "output-format"},
		plainArgs: []string{"--", ""},
	},
	// agy --print="<prompt>": bare agy launches its TUI and still exits 0 (#492).
	// agy parses flags after "--", so the prompt goes in the flag's value.
	"antigravity": {args: []string{"--print="}},
	"cursor":      {args: []string{"--stdio"}, stdinPrompt: true},
	"amazon":      {args: []string{"--", ""}},                       // kiro -- "<prompt>"
	"codeium":     {args: []string{"--", ""}},                       // windsurf -- "<prompt>"
	"github":      {args: []string{"copilot", "suggest", "--", ""}}, // gh-copilot
	"sourcegraph": {args: []string{"ask", "--", ""}},                // cody ask -- "<prompt>"
	"continue":    {stdinPrompt: true},
	"amp":         {args: []string{"--", ""}},
}
