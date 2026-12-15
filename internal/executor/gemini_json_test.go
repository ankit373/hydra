// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

func TestGeminiJSON_ParsesFixture(t *testing.T) {
	p, err := parseGeminiJSON(readFixture(t, "gemini-json.json"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Answer != "The README describes a CLI that routes each prompt to the model best suited to it." {
		t.Errorf("Answer = %q", p.Answer)
	}
	// Both models summed: prompt (cached part included) plus tool results in,
	// candidates plus thoughts out.
	in, out := 850+0+9600+200, 12+28+310+736
	if p.InputTokens != in || p.OutputTokens != out || p.CacheReadTokens != 7200 {
		t.Errorf("tokens = %d in / %d out / %d cached, want %d / %d / 7200",
			p.InputTokens, p.OutputTokens, p.CacheReadTokens, in, out)
	}
	if p.CostUSD != 0 {
		t.Errorf("CostUSD = %v; gemini reports no cost", p.CostUSD)
	}
}

func TestGeminiJSON_ErrorIsAnError(t *testing.T) {
	_, err := parseGeminiJSON(readFixture(t, "gemini-json-error.json"))
	if !errors.Is(err, errCLIFailed) || !strings.Contains(err.Error(), "FatalAuthenticationError") {
		t.Errorf("err = %v, want errCLIFailed with the CLI's error type", err)
	}
}

// Without a response or per-model stats there is nothing to book, so the hook
// keeps the text rather than log zero tokens as reported.
func TestGeminiJSON_MissingStatsFallsBack(t *testing.T) {
	for _, out := range []string{
		`{"response":"hi"}`,
		`{"response":"hi","stats":{"models":{}}}`,
		`{"stats":{"models":{"m":{"tokens":{"prompt":1}}}}}`,
	} {
		if _, err := parseGeminiJSON([]byte(out)); err == nil || errors.Is(err, errCLIFailed) {
			t.Errorf("err = %v for %s, want a parse failure the hook falls back on", err, out)
		}
	}
}

func TestGeminiJSON_TemplateAsksForJSON(t *testing.T) {
	got := cliTemplates["google"].buildArgs("the prompt")
	want := []string{"--output-format", "json", "--prompt", "the prompt"}
	if !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
}

func TestGeminiJSON_ExecuteReportsTokens(t *testing.T) {
	var one bytes.Buffer
	if err := json.Compact(&one, readFixture(t, "gemini-json.json")); err != nil {
		t.Fatal(err)
	}
	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "gemini", "google", one.String())

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "summarize the README", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.TokensEstimated || resp.InputTokens != 10650 || resp.OutputTokens != 1086 || resp.CacheReadTokens != 7200 {
		t.Errorf("estimated=%v in=%d out=%d cached=%d, want reported 10650/1086/7200",
			resp.TokensEstimated, resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens)
	}
	if !strings.HasPrefix(resp.Output, "The README describes") {
		t.Errorf("Output = %q, want the response field, not the JSON", resp.Output)
	}
}

// A gemini that prints text instead of JSON still answers. One too old to know
// the flag exits non-zero instead and never reaches the fallback.
func TestGeminiJSON_FallsBackOnText(t *testing.T) {
	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "gemini", "google", "plain text from an older gemini")

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "plain text from an older gemini" || !resp.TokensEstimated {
		t.Errorf("Output %q estimated=%v, want the text kept and tokens estimated", resp.Output, resp.TokensEstimated)
	}
}
