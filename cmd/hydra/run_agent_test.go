// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/testutil"
)

// stubToolHead is a local Ollama model that reads notes.txt on its first turn
// and answers on its second.
func stubToolHead(t *testing.T) {
	t.Helper()
	if err := config.Save(&config.Config{Cortex: "cody"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	turns := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"tooly:1b","capabilities":["completion","tools"]}]}`))
		case "/v1/chat/completions":
			mu.Lock()
			turns++
			n := turns
			mu.Unlock()
			msg := `{"role":"assistant","content":"the notes say ship friday"}`
			if n == 1 {
				msg = `{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function",` +
					`"function":{"name":"read","arguments":"{\"path\":\"notes.txt\"}"}}]}`
			}
			_, _ = w.Write([]byte(`{"model":"tooly:1b","choices":[{"message":` + msg +
				`}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OLLAMA_HOST", srv.URL)
}

func TestRunAgent_PrintsSteps(t *testing.T) {
	testutil.NewSandbox(t)
	t.Setenv(ServeURLEnv, "")
	stubToolHead(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ship friday"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runAgent(context.Background(), &out, agentRun{task: "when do we ship?", dir: dir, tools: "read",
		maxSteps: 5, localOnly: true, keep: 3})
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	got := out.String()
	for _, want := range []string{`step 1  read {"path":"notes.txt"}  -> `, "the notes say ship friday",
		"stopped: answered after 2 steps", "verdict: not checked"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	runID := got[strings.LastIndex(got, "run ")+4 : len(got)-1]
	events, err := runlog.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	steps := 0
	for _, e := range events {
		if e.Kind == runlog.KindLoopStep {
			steps++
		}
	}
	if steps != 1 {
		t.Errorf("run %s has %d loop steps, want 1: %+v", runID, steps, events)
	}
}

func TestRunAgent_StartsAndStopsServe(t *testing.T) {
	testutil.NewSandbox(t)
	stubToolHead(t)
	client, stop, err := startServe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(client.URL, "http://127.0.0.1:") || len(client.Token) < 20 {
		t.Errorf("server at %s with token %q, want loopback and a fresh token", client.URL, client.Token)
	}
	if _, _, err := (&loop.Client{URL: client.URL, Model: "hydra"}).Chat(context.Background(),
		[]loop.Message{{Role: "user", Content: "hi"}}, nil); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a request without the token got %v, want 401", err)
	}
	if _, _, err := client.Chat(context.Background(), []loop.Message{{Role: "user", Content: "hi"}}, nil); err != nil {
		t.Fatalf("the started server did not answer: %v", err)
	}
	stop()
	if _, err := http.Get(client.URL + "/v1/models"); err == nil {
		t.Error("the server still answers after stop")
	}
}

func TestRunAgent_UsesServeURL(t *testing.T) {
	testutil.NewSandbox(t)
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]string{"role": "assistant", "content": "done"}}}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv(ServeURLEnv, srv.URL)
	t.Setenv("HYDRA_SERVE_TOKEN", "given")
	var out bytes.Buffer
	if err := runAgent(context.Background(), &out, agentRun{task: "t", dir: t.TempDir(), tools: "read", keep: 3}); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer given" || !strings.Contains(out.String(), "stopped: answered after 1 steps") {
		t.Errorf("auth %q, output %q; want the running server used with its token", auth, out.String())
	}
	err := runAgent(context.Background(), &out, agentRun{task: "t", dir: t.TempDir(), tools: "read", localOnly: true})
	if err == nil || !strings.Contains(err.Error(), "--local") {
		t.Errorf("--local with a running server: %v, want a refusal", err)
	}
}

func TestStepLine_StripsEscapesAndCutsOnRunes(t *testing.T) {
	args := `{"cmd":"\u001b[2K\r` + strings.Repeat("é", 80) + `"}`
	s := loop.Step{N: 1, Calls: []loop.ToolCall{{Function: loop.FunctionCall{Name: "run\x1b[2K", Arguments: "\x1b]0;x\x07" + args}}}}
	line := stepLine(s)
	if strings.ContainsAny(line, "\x1b\x07\r") || !utf8.ValidString(line) || !strings.Contains(line, "...") {
		t.Errorf("stepLine = %q, want no control characters, valid UTF-8 and a cut", line)
	}
}
