// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClaudeJSON_ParsesFixture(t *testing.T) {
	p, err := parseClaudeJSON(readFixture(t, "claude-print-json.json"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Answer != "The release notes are ready: three fixes and one new flag." {
		t.Errorf("Answer = %q", p.Answer)
	}
	// modelUsage summed over both models, the subagent's included; cached
	// reads and writes are parts of the input.
	if p.InputTokens != 12+18230+2051+640 || p.OutputTokens != 410+95 {
		t.Errorf("tokens = %d in / %d out, want %d / %d", p.InputTokens, p.OutputTokens, 12+18230+2051+640, 410+95)
	}
	if p.CacheReadTokens != 18230 || p.CacheWriteTokens != 2051 {
		t.Errorf("cache = %d read / %d write, want 18230 / 2051", p.CacheReadTokens, p.CacheWriteTokens)
	}
	if p.CostUSD != 0.04213 {
		t.Errorf("CostUSD = %v, want total_cost_usd 0.04213", p.CostUSD)
	}
}

// With no modelUsage, the top-level usage is what there is.
func TestClaudeJSON_UsageWhenNoModelUsage(t *testing.T) {
	p, err := parseClaudeJSON([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"ok",
		"usage":{"input_tokens":5,"output_tokens":7,"cache_read_input_tokens":100,"cache_creation_input_tokens":20}}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.InputTokens != 125 || p.OutputTokens != 7 || p.CacheReadTokens != 100 || p.CacheWriteTokens != 20 {
		t.Errorf("parsed %+v, want 125 in, 7 out, 100 read, 20 written", p)
	}
}

func TestClaudeJSON_ErrorResultIsAnError(t *testing.T) {
	_, err := parseClaudeJSON(readFixture(t, "claude-print-json-error.json"))
	if !errors.Is(err, errCLIFailed) {
		t.Fatalf("err = %v, want errCLIFailed", err)
	}
	if !strings.Contains(err.Error(), "Reached maximum number of turns") {
		t.Errorf("err = %v, want the CLI's own reason", err)
	}

	_, err = parseClaudeJSON([]byte(`{"type":"result","subtype":"success","is_error":true,"result":"API Error: 529 overloaded"}`))
	if !errors.Is(err, errCLIFailed) || !strings.Contains(err.Error(), "529") {
		t.Errorf("is_error on a success subtype: err = %v, want errCLIFailed with the result text", err)
	}
}

func TestClaudeJSON_UnknownFieldsIgnored(t *testing.T) {
	p, err := parseClaudeJSON([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"hi",
		"a_field_from_a_newer_cli":{"nested":[1,2]},"usage":{"input_tokens":3,"output_tokens":4}}`))
	if err != nil || p.Answer != "hi" || p.InputTokens != 3 {
		t.Errorf("parsed %+v, err %v; unknown fields must not break the parse", p, err)
	}
}

func TestClaudeJSON_ExecuteReportsTokensAndCost(t *testing.T) {
	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "claude", "anthropic", strings.TrimSpace(string(readFixture(t, "claude-print-json.json"))))

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "write the release notes", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.TokensEstimated || resp.CostUSD != 0.04213 || resp.OutputTokens != 505 {
		t.Errorf("estimated=%v cost=%v out=%d, want reported tokens and cost", resp.TokensEstimated, resp.CostUSD, resp.OutputTokens)
	}
	if !strings.HasPrefix(resp.Output, "The release notes are ready") {
		t.Errorf("Output = %q, want the result field, not the JSON", resp.Output)
	}
}

// An older claude without --output-format, or one that prints an error as
// text, still answers through the plain-text path.
func TestClaudeJSON_NonJSONFallsBackToText(t *testing.T) {
	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "claude", "anthropic", "error: unknown option --output-format")

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "error: unknown option --output-format" || !resp.TokensEstimated {
		t.Errorf("Output %q estimated=%v, want the text kept and tokens estimated", resp.Output, resp.TokensEstimated)
	}
}

// Claude Code 0.2.66 to 0.2.116 print a JSON shape with no type and no
// token counts (#2217). The answer is the result field, not the JSON.
func TestClaudeJSON_OldShapeGivesTheAnswer(t *testing.T) {
	resp, err := cliTemplates["anthropic"].finish("claude", "summarise the meeting notes",
		string(readFixture(t, "claude-print-json-0.2.116.json")))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "The meeting notes are summarised in three bullet points." {
		t.Errorf("Output = %q, want the result field", resp.Output)
	}
	if resp.CostUSD != 0.01873 {
		t.Errorf("CostUSD = %v, want cost_usd 0.01873", resp.CostUSD)
	}
	if !resp.TokensEstimated || resp.InputTokens == 0 || resp.OutputTokens == 0 {
		t.Errorf("no token counts in this shape, want estimates: %+v", resp)
	}
}
