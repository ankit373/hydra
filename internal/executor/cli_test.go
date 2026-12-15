// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// cliHead plants a fake CLI binary that always prints stdout, regardless of
// the args the executor's template builds, same technique as fakeAgy.
func cliHead(t *testing.T, s *testutil.Sandbox, id, provName, stdout string) provider.Head {
	t.Helper()
	body := "#!/bin/sh\nprintf '%s' " + shellQuote(stdout) + "\n"
	if runtime.GOOS == "windows" {
		body = "@echo off\r\necho " + stdout + "\r\n"
	}
	return provider.Head{
		ID: id, Name: id, Provider: provName, Source: "cli",
		Executable: s.FakeBinary(t, id, body),
	}
}

// CLI tools (claude, codex, cursor, ...) never report real token usage. Without
// an estimate here, dispatch's logDispatch/recordBudget gate on InputTokens>0
// and silently drop every CLI-driven dispatch from cost.jsonl and the budget
// registry (#502).
func TestCLIExecute_TokensAreEstimatedAndLabelled(t *testing.T) {
	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "codex", "openai", "0123456789012345678901234567890123456789")

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{
		Prompt: strings.Repeat("a", 400), Head: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.TokensEstimated {
		t.Error("TokensEstimated = false; CLI heads report no usage, so these are " +
			"char/4 guesses and must never be booked as measured spend")
	}
	if resp.InputTokens != 100 {
		t.Errorf("InputTokens = %d, want 400/4", resp.InputTokens)
	}
	if resp.OutputTokens != 10 {
		t.Errorf("OutputTokens = %d, want 40/4", resp.OutputTokens)
	}
}

func TestCLIExecute_OutputAndModelAreSet(t *testing.T) {
	s := testutil.NewSandbox(t)
	head := cliHead(t, s, "codex", "openai", "the answer")

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{
		Prompt: "hello", Head: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "the answer" {
		t.Errorf("Output = %q", resp.Output)
	}
	if resp.Model != "codex" {
		t.Errorf("Model = %q, want head ID", resp.Model)
	}
}

// withParsedTemplate registers a template whose parser reads only the exact
// stdout "STRUCTURED", so a test controls the parse by what the fake prints.
func withParsedTemplate(t *testing.T, provName string) {
	t.Helper()
	cliTemplates[provName] = cliTemplate{args: []string{""}, parse: func(b []byte) (cliParsed, error) {
		switch string(b) {
		case "STRUCTURED":
			return cliParsed{Answer: " the parsed answer\n", InputTokens: 1200, OutputTokens: 34,
				CacheReadTokens: 1000, CostUSD: 0.0123}, nil
		case "FAILED":
			return cliParsed{}, fmt.Errorf("%w: rate limited", errCLIFailed)
		}
		return cliParsed{}, errors.New("not structured")
	}}
	t.Cleanup(func() { delete(cliTemplates, provName) })
}

func TestCLI_ParserUsedWhenSet(t *testing.T) {
	s := testutil.NewSandbox(t)
	withParsedTemplate(t, "parsed-cli")
	head := cliHead(t, s, "parsed", "parsed-cli", "STRUCTURED")

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "the parsed answer" {
		t.Errorf("Output = %q, want the parser's answer, trimmed", resp.Output)
	}
	if resp.InputTokens != 1200 || resp.OutputTokens != 34 || resp.CacheReadTokens != 1000 {
		t.Errorf("tokens = %d in / %d out / %d cached, want 1200/34/1000",
			resp.InputTokens, resp.OutputTokens, resp.CacheReadTokens)
	}
	if resp.CostUSD != 0.0123 {
		t.Errorf("CostUSD = %v, want the reported 0.0123", resp.CostUSD)
	}
	if resp.Model != "parsed" {
		t.Errorf("Model = %q, want head ID", resp.Model)
	}
}

// A CLI upgrade that changes its output must never cost the answer: the text
// comes back as it did before parsers existed, with estimated tokens.
func TestCLI_ParserFailureFallsBackToText(t *testing.T) {
	s := testutil.NewSandbox(t)
	withParsedTemplate(t, "parsed-cli")
	head := cliHead(t, s, "parsed", "parsed-cli", "an older CLI printing plain text")

	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: strings.Repeat("a", 40), Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Output != "an older CLI printing plain text" {
		t.Errorf("Output = %q, want the plain text", resp.Output)
	}
	if !resp.TokensEstimated || resp.InputTokens != 10 || resp.CostUSD != 0 {
		t.Errorf("estimated=%v in=%d cost=%v, want the char/4 estimate and no cost",
			resp.TokensEstimated, resp.InputTokens, resp.CostUSD)
	}
	if !strings.Contains(logged.String(), "parsed output not parsed (not structured)") {
		t.Errorf("log = %q, want one line naming the head and why", logged.String())
	}
}

func TestCLI_ReportedTokensNotEstimated(t *testing.T) {
	s := testutil.NewSandbox(t)
	withParsedTemplate(t, "parsed-cli")
	head := cliHead(t, s, "parsed", "parsed-cli", "STRUCTURED")
	sidecar := filepath.Join(t.TempDir(), "sidecar.json")
	t.Setenv("HYDRA_TOKEN_SIDECAR", sidecar)

	resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if resp.TokensEstimated {
		t.Error("TokensEstimated = true for counts the CLI reported")
	}
	raw, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	var sc tokenSidecar
	if err := json.Unmarshal(raw, &sc); err != nil {
		t.Fatal(err)
	}
	if sc.Source != "reported" || sc.PromptTokens != 1200 || sc.ResponseTokens != 34 {
		t.Errorf("sidecar = %+v, want source reported with 1200/34", sc)
	}
}

// A parse that read the CLI's own failure has no answer to fall back to: the
// call fails, so a fallback chain moves on instead of taking the JSON as text.
func TestCLI_ParserReportedFailureIsAnError(t *testing.T) {
	s := testutil.NewSandbox(t)
	withParsedTemplate(t, "parsed-cli")
	head := cliHead(t, s, "parsed", "parsed-cli", "FAILED")

	_, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
	var ce *CLIError
	if !errors.As(err, &ce) || !errors.Is(err, errCLIFailed) {
		t.Fatalf("err = %v, want a CLIError wrapping errCLIFailed", err)
	}
}

// A structured answer exists only once the output is whole, so streaming
// sends the parsed answer as one delta, never the raw JSON.
func TestCLIStream_ParsedAnswerArrivesAsOneDelta(t *testing.T) {
	s := testutil.NewSandbox(t)
	withParsedTemplate(t, "parsed-cli")
	head := cliHead(t, s, "parsed", "parsed-cli", "STRUCTURED")

	var got []string
	resp, err := (&CLIExecutor{}).ExecuteStream(context.Background(),
		Request{Prompt: "hello", Head: head}, func(d string) { got = append(got, d) })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "the parsed answer" {
		t.Errorf("deltas = %q, want the parsed answer once", got)
	}
	if resp.TokensEstimated || resp.InputTokens != 1200 || resp.TTFT == 0 {
		t.Errorf("estimated=%v in=%d ttft=%v, want reported tokens and a TTFT",
			resp.TokensEstimated, resp.InputTokens, resp.TTFT)
	}
}
