// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// oldCLIHead plants a fake CLI that logs each run's args to a file, one line
// per run. When any arg is flag it prints stderr and exits with code, the way
// a build older than the flag does; otherwise it prints answer.
func oldCLIHead(t *testing.T, s *testutil.Sandbox, provName, flag, stderr string, code int) (provider.Head, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no portable arg-checking .bat")
	}
	runs := filepath.Join(t.TempDir(), "runs")
	body := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + shellQuote(runs) + "\n" +
		"for a in \"$@\"; do\n" +
		"  case \"$a\" in *" + shellQuote(flag) + ")\n" +
		"    printf '%s\\n' " + shellQuote(stderr) + " >&2\n" +
		"    exit " + itoa(code) + " ;;\n" +
		"  esac\n" +
		"done\n" +
		"printf '%s' 'the plain answer'\n"
	head := provider.Head{
		ID: provName + "-old", Name: provName, Provider: provName, Source: "cli",
		Executable: s.FakeBinary(t, provName+"-old", body),
	}
	return head, runs
}

func readRuns(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// Each stderr is what the version before the flag prints, taken from its source:
// commander in claude 0.2.65, clap 4.5 in codex rust-v0.7.0, strict yargs 17.7.2
// in gemini v0.5.5 (both spellings of the key are unknown to it).
func TestCLI_OldCLIRejectingJSONFlagFallsBackToPlainArgs(t *testing.T) {
	cases := []struct {
		provider, flag, stderr string
		code                   int
		plain                  string
	}{
		{"anthropic", "--output-format", "error: unknown option '--output-format'", 1, "--print -- hello"},
		{"openai", "--json", "error: unexpected argument '--json' found\n\n" +
			"  tip: to pass '--json' as a value, use '-- --json'\n\n" +
			"Usage: codex exec --skip-git-repo-check [PROMPT]", 2, "exec --skip-git-repo-check -- hello"},
		{"openai", "--json", "error: unexpected argument '\x1b[33m--json\x1b[0m' found", 2,
			"exec --skip-git-repo-check -- hello"},
		{"google", "--output-format", "Usage: gemini [options] [command]\n\n" +
			"Unknown arguments: output-format, outputFormat", 1, "-- hello"},
	}
	for _, c := range cases {
		t.Run(c.provider, func(t *testing.T) {
			s := testutil.NewSandbox(t)
			head, runs := oldCLIHead(t, s, c.provider, c.flag, c.stderr, c.code)

			resp, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
			if err != nil {
				t.Fatalf("a CLI older than its JSON flag must still answer: %v", err)
			}
			if resp.Output != "the plain answer" {
				t.Errorf("Output = %q", resp.Output)
			}
			if !resp.TokensEstimated || resp.InputTokens == 0 || resp.OutputTokens == 0 {
				t.Errorf("plain-text answer must carry estimated tokens, got %+v", resp)
			}
			got := readRuns(t, runs)
			if len(got) != 2 || got[1] != c.plain {
				t.Errorf("runs = %q, want the JSON run then %q", got, c.plain)
			}
		})
	}
}

// A run that failed for any other reason may have been a paid call, so it is
// never repeated, even when its stderr mentions the flag.
func TestCLI_OtherFailureIsNotRetried(t *testing.T) {
	cases := []struct{ provider, stderr string }{
		{"anthropic", "API Error: 429 rate limited"},
		{"anthropic", "Error: --output-format must be one of: text, json, stream-json"},
		{"openai", "ERROR: stream disconnected before completion"},
		{"google", "Error: quota exceeded for output-format json"},
	}
	for _, c := range cases {
		t.Run(c.provider, func(t *testing.T) {
			s := testutil.NewSandbox(t)
			// Every run fails: the fake rejects the prompt itself.
			head, runs := oldCLIHead(t, s, c.provider, "hello", c.stderr, 1)

			_, err := (&CLIExecutor{}).Execute(context.Background(), Request{Prompt: "hello", Head: head})
			var cliErr *CLIError
			if !errors.As(err, &cliErr) {
				t.Fatalf("err = %v, want a CLIError", err)
			}
			if !strings.Contains(cliErr.Stderr, c.stderr) {
				t.Errorf("Stderr = %q, want the failed run's own stderr", cliErr.Stderr)
			}
			if got := readRuns(t, runs); len(got) != 1 {
				t.Errorf("runs = %q, want exactly one", got)
			}
		})
	}
}

// The rerun has the args the head used before it asked for JSON.
func TestCLI_PlainArgsMatchThePreJSONTemplates(t *testing.T) {
	want := map[string]string{
		"anthropic": "--print|--|p",
		"openai":    "exec|--skip-git-repo-check|--|p",
		"google":    "--|p",
	}
	for prov, w := range want {
		got := strings.Join(cliTemplate{args: cliTemplates[prov].plainArgs}.buildArgs("p"), "|")
		if got != w {
			t.Errorf("%s plain args = %q, want %q", prov, got, w)
		}
	}
}
