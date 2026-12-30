// SPDX-License-Identifier: MIT

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/serve"
)

func filed(t *testing.T) []evalset.Example {
	t.Helper()
	ex, err := evalset.Load(evalset.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	return ex
}

// A check run through hydra_check, with the model and kind named, is a verdict on
// that model in that client's harness.
func TestMCPServe_FilesVerdictWithHarness(t *testing.T) {
	cliSandbox(t)
	root := rootCmd()
	root.SetIn(strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"Claude Code"}}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hydra_check","arguments":{"check":"ground",` +
			`"answer":"Due on 9 May.","source":"Payment is due on 3 March.","model":"anthropic/claude-sonnet-4.5","kind":"writing"}}}` + "\n"))
	root.SetArgs([]string{"mcp", "serve"})
	var err error
	_ = captureStdout(t, func() { err = root.Execute() })
	if err != nil {
		t.Fatal(err)
	}
	ex := filed(t)
	if len(ex) != 1 {
		t.Fatalf("eval set holds %d examples, want the one verdict", len(ex))
	}
	e := ex[0]
	if e.Head != "anthropic/claude-sonnet-4.5" || e.Harness != "claude-code" || e.Domain != "writing.general" ||
		e.Passed || e.Source != "verifier:grounding" || e.Candidate != "Due on 9 May." {
		t.Errorf("example %+v, want a failed ground verdict on that model in claude-code", e)
	}
}

func TestMCPServe_BadKindIsAToolError(t *testing.T) {
	cliSandbox(t)
	_, err := runNamedCheck(t.Context(), namedCheck{Spec: "ground", Answer: "a", Model: "m", Kind: "not-a-kind"})
	if err == nil {
		t.Error("a kind of work that does not exist was accepted")
	}
	if len(filed(t)) != 0 {
		t.Error("a refused call filed a verdict")
	}
}

func postCheck(t *testing.T, body string, header http.Header) {
	t.Helper()
	srv := httptest.NewServer(serve.Handler(serveRouter{}, nil, serveRouter{}, ""))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/check", strings.NewReader(body))
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestCheckEndpoint_NoModelFilesNothing(t *testing.T) {
	cliSandbox(t)
	postCheck(t, `{"check":"ground","answer":"The total is 450 dollars.","source":"The invoice total is 120 dollars.","kind":"writing"}`, nil)
	if n := len(filed(t)); n != 0 {
		t.Errorf("eval set holds %d examples, want none without a model", n)
	}
}

func TestCheckEndpoint_FilesVerdictWithHarnessHeader(t *testing.T) {
	cliSandbox(t)
	postCheck(t, `{"check":"ground","answer":"The total is 120 dollars.","source":"The invoice total is 120 dollars.",`+
		`"model":"openai/gpt-5","kind":"writing"}`, http.Header{serve.HarnessHeader: {"opencode"}})
	ex := filed(t)
	if len(ex) != 1 || ex[0].Head != "openai/gpt-5" || ex[0].Harness != "opencode" || !ex[0].Passed {
		t.Errorf("examples %+v, want one passed verdict on openai/gpt-5 in opencode", ex)
	}
}
