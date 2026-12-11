// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/runlog"
)

// A harness's grounding check through `hyctl mcp serve` comes back on stdout and lands in a run.
func TestMCPServe_CommandAnswersAndLogsASpan(t *testing.T) {
	cliSandbox(t)
	root := rootCmd()
	root.SetIn(strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"codex"}}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hydra_check","arguments":{"check":"ground","answer":"Due on 9 May.","source":"Payment is due on 3 March."}}}` + "\n"))
	root.SetArgs([]string{"mcp", "serve"})
	var err error
	out := captureStdout(t, func() { err = root.Execute() })
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var call struct {
		Result struct {
			StructuredContent struct{ Checked, Passed bool } `json:"structuredContent"`
		}
	}
	if len(lines) != 2 || json.Unmarshal([]byte(lines[1]), &call) != nil || !call.Result.StructuredContent.Checked || call.Result.StructuredContent.Passed {
		t.Fatalf("stdout %q, want initialize and a failed grounding verdict, nothing else", out)
	}
	runs, err := runlog.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %v (%v), want the one check run", runs, err)
	}
	events, _ := runlog.Load(runs[0])
	if len(events) != 1 || events[0].Kind != runlog.KindCheck || events[0].Status != "failed" {
		t.Errorf("events %+v, want one failed check span", events)
	}
}
