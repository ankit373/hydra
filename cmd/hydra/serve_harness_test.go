// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/testutil"
)

// servedHarness sends one chat through serve to a stub Ollama head and returns
// the harness its task span and its attempt span recorded.
func servedHarness(t *testing.T, header http.Header) (task, attempt any) {
	t.Helper()
	testutil.NewSandbox(t)
	if err := config.Save(&config.Config{}); err != nil {
		t.Fatal(err)
	}
	stubOllamaHeads(t)
	ctx := context.Background()
	d, err := dispatch.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := restrictServeHeads(d, []string{"ollama/alpha:1b"}, true, false); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(serve.Handler(serveRouter{d: d, defaultEnum: "GRUNT"}, nil, nil, ""))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"ollama/alpha:1b","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header.Clone()
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}

	runs, err := runlog.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %v, err %v; want the one served request", runs, err)
	}
	events, err := runlog.Load(runs[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		switch e.Kind {
		case runlog.KindTaskStarted:
			task = e.Meta[dispatch.MetaHarness]
		case runlog.KindHeadSelected:
			attempt = e.Meta[dispatch.MetaHarness]
			if spanHarness(e) != attempt {
				t.Errorf("an oracle verdict on this span would file harness %q, want %v", spanHarness(e), attempt)
			}
		}
	}
	return task, attempt
}

func TestServe_HarnessHeaderRecorded(t *testing.T) {
	task, attempt := servedHarness(t, http.Header{serve.HarnessHeader: {"Claude Code"}})
	if task != "claude-code" || attempt != "claude-code" {
		t.Errorf("task span harness %v, attempt span %v; want claude-code on both", task, attempt)
	}
}

func TestServe_UserAgentMapsToHarness(t *testing.T) {
	for ua, want := range map[string]string{
		"codex_cli_rs/0.46.0 (Mac OS 15.0.1; arm64) iTerm.app/3.5.10": "codex",
		"opencode/latest/1.2.3/cli":                                   "opencode",
		"python-requests/2.32.3":                                      evalset.HarnessUnknown,
	} {
		task, attempt := servedHarness(t, http.Header{"User-Agent": {ua}})
		if task != want || attempt != want {
			t.Errorf("User-Agent %q: task span harness %v, attempt span %v; want %s", ua, task, attempt, want)
		}
	}
}

// A candidate scored with no span, or on a span logged before #1893, came from
// a loop hydra cannot name, so it is filed unknown rather than direct.
func TestSpanHarness_UnknownWithoutARecord(t *testing.T) {
	if got := spanHarness(runlog.Event{}); got != evalset.HarnessUnknown {
		t.Errorf("no span: %q, want unknown", got)
	}
	old := runlog.Event{Kind: runlog.KindHeadSelected, Head: "cody", Meta: map[string]any{"attempt": 1}}
	if got := spanHarness(old); got != evalset.HarnessUnknown {
		t.Errorf("span from before the field: %q, want unknown", got)
	}
}
