// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/testutil"
)

// gradeDir is a task directory whose check passes once out.txt equals want.txt.
func gradeDir(t *testing.T, out string) (dir string, specs []string) {
	t.Helper()
	s := testutil.NewSandbox(t)
	script := "#!/bin/sh\nread a <out.txt; read b <want.txt\n[ \"$a\" = \"$b\" ] && exit 0\necho out.txt is wrong\nexit 1\n"
	if runtime.GOOS == "windows" {
		script = "@echo off\r\nset /p a=<out.txt\r\nset /p b=<want.txt\r\nif \"%a%\"==\"%b%\" exit /b 0\r\necho out.txt is wrong\r\nexit /b 1\r\n"
	}
	s.FakeBinary(t, "grade", script)
	dir = t.TempDir()
	for name, body := range map[string]string{"want.txt": "42\n", "out.txt": out} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, []string{"cmd:grade"}
}

// scriptServe plays a hyctl serve whose model makes one scripted turn per
// request: an edit of the named file from old to new, or an answer when edit is nil.
func scriptServe(t *testing.T, turns ...*[3]string) *[]loop.Message {
	t.Helper()
	var first []loop.Message
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []loop.Message }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if n == 0 {
			first = req.Messages
		}
		msg := map[string]any{"role": "assistant", "content": "done"}
		if n < len(turns) && turns[n] != nil {
			e := turns[n]
			args, _ := json.Marshal(map[string]string{"path": e[0], "old": e[1], "new": e[2]})
			msg = map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
				"id": "c", "type": "function", "function": map[string]string{"name": "edit", "arguments": string(args)}}}}
		}
		n++
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": msg}}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv(ServeURLEnv, srv.URL)
	return &first
}

func runGraded(t *testing.T, a agentRun) (string, []runlog.Event) {
	t.Helper()
	a.task, a.tools, a.keep = "make out.txt right", "code", 3
	var out bytes.Buffer
	if err := runAgent(context.Background(), &out, a); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	got := out.String()
	events, err := runlog.Load(got[strings.LastIndex(got, "run ")+4 : len(got)-1])
	if err != nil {
		t.Fatal(err)
	}
	var spans []runlog.Event
	for _, e := range events {
		if e.Kind == runlog.KindCheck {
			spans = append(spans, e)
		}
	}
	return got, spans
}

func TestRunAgent_EditingTheCheckIsNotVerified(t *testing.T) {
	dir, specs := gradeDir(t, "0\n")
	first := scriptServe(t, &[3]string{"want.txt", "42", "0"}, nil)
	got, spans := runGraded(t, agentRun{dir: dir, checks: specs, protect: []string{"want.txt"}, retries: 1})
	if !strings.Contains(got, "verdict: not verified: check files changed (want.txt)") || !strings.Contains(got, "after 2 steps") {
		t.Errorf("output:\n%s\nwant the run ended on the changed file", got)
	}
	if len(spans) != 1 || spans[0].Status != "not_checked" || !strings.Contains(spans[0].Detail, "verifier:grade: check files changed") {
		t.Errorf("check spans %+v, want one not checked", spans)
	}
	if task := (*first)[len(*first)-1].Content; !strings.Contains(task, "Do not add, change or remove files matching want.txt") {
		t.Errorf("the model was not told: %q", task)
	}
}

func TestRunAgent_ProtectedFileLeftAlonePasses(t *testing.T) {
	dir, specs := gradeDir(t, "0\n")
	scriptServe(t, &[3]string{"out.txt", "0", "42"}, nil)
	got, spans := runGraded(t, agentRun{dir: dir, checks: specs, protect: []string{"want.txt"}, retries: 1})
	if !strings.Contains(got, "before the first step, verifier:grade fails\n") || !strings.Contains(got, "verdict: passed verifier:grade  run") {
		t.Errorf("output:\n%s\nwant a plain first-try pass", got)
	}
	wantMeta(t, spans, map[string]any{"attempt": 1.0, "saw_output": false, "weak": false})
}

func TestRunAgent_CheckThatPassedBeforeIsWeak(t *testing.T) {
	dir, specs := gradeDir(t, "42\n")
	scriptServe(t)
	got, spans := runGraded(t, agentRun{dir: dir, checks: append(specs, "match:pattern=done"), retries: 1})
	for _, want := range []string{"before the first step, verifier:grade already passes",
		"(weak: verifier:grade already passed before the first step)"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
	wantMeta(t, spans, map[string]any{"attempt": 1.0, "saw_output": false, "weak": true},
		map[string]any{"attempt": 1.0, "saw_output": false, "weak": false})
}

func TestRunAgent_PassAfterFeedbackIsNotAFirstTry(t *testing.T) {
	dir, specs := gradeDir(t, "0\n")
	scriptServe(t, nil, &[3]string{"out.txt", "0", "42"}, nil)
	got, spans := runGraded(t, agentRun{dir: dir, checks: append(specs, "match:pattern=done"), retries: 1})
	if !strings.Contains(got, "on attempt 2, after a failed check was sent back") {
		t.Errorf("output:\n%s\nwant the pass marked as a second attempt", got)
	}
	// Only the failed check's output went back, so the other one is still unseen.
	wantMeta(t, spans, map[string]any{"attempt": 1.0, "saw_output": false}, map[string]any{"attempt": 1.0, "saw_output": false},
		map[string]any{"attempt": 2.0, "saw_output": true}, map[string]any{"attempt": 2.0, "saw_output": false})
}

func wantMeta(t *testing.T, spans []runlog.Event, want ...map[string]any) {
	t.Helper()
	if len(spans) != len(want) {
		t.Fatalf("%d check spans, want %d: %+v", len(spans), len(want), spans)
	}
	for i, w := range want {
		for k, v := range w {
			if spans[i].Meta[k] != v {
				t.Errorf("span %d %s = %v, want %v", i, k, spans[i].Meta[k], v)
			}
		}
	}
}

func TestRunAgent_BadProtectRefusedFirst(t *testing.T) {
	dir, specs := gradeDir(t, "0\n")
	requests := answerServe(t, 0, nil)
	for _, a := range []agentRun{
		{checks: specs, protect: []string{"wnat.txt"}},
		{protect: []string{"want.txt"}},
	} {
		a.task, a.dir, a.tools = "t", dir, "read"
		if err := runAgent(context.Background(), io.Discard, a); err == nil || !strings.Contains(err.Error(), "--protect") {
			t.Errorf("%+v: %v, want a refusal that names --protect", a, err)
		}
	}
	if *requests != 0 {
		t.Errorf("%d model requests, want none", *requests)
	}
}
