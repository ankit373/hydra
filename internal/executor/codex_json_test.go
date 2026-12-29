// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

func codexFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCodexJSON_ParsesFixture(t *testing.T) {
	p, err := parseCodexJSON(codexFixture(t, "codex-exec-json.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Answer != "Repo contains docs, sdk, and examples directories." {
		t.Errorf("Answer = %q", p.Answer)
	}
	if p.InputTokens != 24763 || p.CacheReadTokens != 24448 || p.OutputTokens != 122 {
		t.Errorf("tokens = %d in / %d cached / %d out, want 24763/24448/122", p.InputTokens, p.CacheReadTokens, p.OutputTokens)
	}
	if p.CostUSD != 0 {
		t.Errorf("CostUSD = %v; codex reports no cost", p.CostUSD)
	}
}

// Over two turns the answer is the final agent message, not the first one,
// usage is summed, and commands and edits come back as events.
func TestCodexJSON_LastMessageIsAnswer(t *testing.T) {
	p, err := parseCodexJSON(codexFixture(t, "codex-exec-json-edits.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Answer != "Added the 1.3.0 notes to CHANGELOG.md and docs/notes.md." {
		t.Errorf("Answer = %q, want the last agent message", p.Answer)
	}
	if p.InputTokens != 3900 || p.CacheReadTokens != 2900 || p.OutputTokens != 150 {
		t.Errorf("tokens = %d in / %d cached / %d out, want both turns summed: 3900/2900/150",
			p.InputTokens, p.CacheReadTokens, p.OutputTokens)
	}
	want := []AgentEvent{
		{Kind: AgentToolCall, Tool: "command", Args: "bash -lc 'cat CHANGELOG.md'", Status: "completed"},
		{Kind: AgentEdit, File: "CHANGELOG.md", Change: "update", Status: "completed"},
		{Kind: AgentEdit, File: "docs/notes.md", Change: "add", Status: "completed"},
	}
	if !slices.Equal(p.Events, want) {
		t.Errorf("Events = %+v, want %+v", p.Events, want)
	}
}

// A stream cut off before turn.completed has no usage to report, so the hook
// keeps the text rather than book a half-read call.
func TestCodexJSON_TruncatedStreamFallsBack(t *testing.T) {
	full := codexFixture(t, "codex-exec-json.jsonl")
	cut := full[:bytes.LastIndex(bytes.TrimSpace(full), []byte("\n"))]
	if _, err := parseCodexJSON(cut); err == nil || errors.Is(err, errCLIFailed) {
		t.Fatalf("err = %v, want a parse failure the hook falls back on", err)
	}

	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "codex", "openai", "a codex too old for --json printing plain text")
	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "a codex too old for --json printing plain text" || !resp.TokensEstimated {
		t.Errorf("Output %q estimated=%v, want the text kept and tokens estimated", resp.Output, resp.TokensEstimated)
	}
}

func TestCodexJSON_FailedTurnIsAnError(t *testing.T) {
	for _, stream := range []string{
		`{"type":"turn.started"}` + "\n" + `{"type":"turn.failed","error":{"message":"usage limit reached"}}`,
		`{"type":"thread.started","thread_id":"t"}` + "\n" + `{"type":"error","message":"stream disconnected"}`,
	} {
		if _, err := parseCodexJSON([]byte(stream)); !errors.Is(err, errCLIFailed) {
			t.Errorf("err = %v for %q, want errCLIFailed", err, stream)
		}
	}
}

// The events the parser reads must reach the Response, or dispatch has
// nothing to log (#1906).
func TestCLIFinish_CodexEventsReachResponse(t *testing.T) {
	resp, err := cliTemplates["openai"].finish("codex", "p", string(codexFixture(t, "codex-exec-json-edits.jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.AgentEvents) != 3 {
		t.Fatalf("AgentEvents = %+v, want the command and both edits", resp.AgentEvents)
	}
	if e := resp.AgentEvents[0]; e.Kind != AgentToolCall || e.Args != "bash -lc 'cat CHANGELOG.md'" {
		t.Errorf("first event = %+v, want the command", e)
	}
}

// Codex rust-v0.8.0 to v0.42 print the older {"id","msg"} stream under --json
// (#2217): token_count is flat per response up to v0.30, then a running total.
func TestCodexJSON_OldStreamGivesTheAnswer(t *testing.T) {
	for _, name := range []string{"codex-exec-json-v0.30.jsonl", "codex-exec-json-v0.42.jsonl"} {
		t.Run(name, func(t *testing.T) {
			resp, err := cliTemplates["openai"].finish("codex", "summarise the notes", string(codexFixture(t, name)))
			if err != nil {
				t.Fatal(err)
			}
			if resp.Output != "The notes cover the launch date, the budget and two open risks." {
				t.Errorf("Output = %q, want the last agent message", resp.Output)
			}
			if resp.TokensEstimated || resp.InputTokens != 2700 || resp.CacheReadTokens != 1900 || resp.OutputTokens != 100 {
				t.Errorf("tokens = %d in / %d cached / %d out (estimated=%v), want 2700/1900/100 reported",
					resp.InputTokens, resp.CacheReadTokens, resp.OutputTokens, resp.TokensEstimated)
			}
		})
	}
}

func TestCodexJSON_OldStreamErrorsAndMissingUsage(t *testing.T) {
	failed := `{"prompt":"p"}` + "\n" + `{"id":"0","msg":{"type":"error","message":"stream disconnected"}}`
	if _, err := parseCodexJSON([]byte(failed)); !errors.Is(err, errCLIFailed) {
		t.Errorf("err = %v, want errCLIFailed", err)
	}

	noUsage := `{"prompt":"p"}` + "\n" + `{"id":"0","msg":{"type":"agent_message","message":"done"}}`
	resp, err := cliTemplates["openai"].finish("codex", "p", noUsage)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "done" || !resp.TokensEstimated {
		t.Errorf("Output %q estimated=%v, want the answer with estimated tokens", resp.Output, resp.TokensEstimated)
	}
}
