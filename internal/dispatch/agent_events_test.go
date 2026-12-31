// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/testutil"
	"github.com/ankit373/hydra/internal/waterfall"
)

// codexStream is a `codex exec --json` run that ran one command, with an
// escape sequence and a long tail in it, and changed one file.
var codexStream = strings.Join([]string{
	`{"type":"thread.started","thread_id":"t"}`,
	`{"type":"turn.started"}`,
	`{"type":"item.completed","item":{"id":"i0","type":"command_execution","command":"cat a.txt\u001b[2K` + strings.Repeat("x", 500) + `","aggregated_output":"","exit_code":0,"status":"completed"}}`,
	`{"type":"item.completed","item":{"id":"i1","type":"file_change","changes":[{"path":"CHANGELOG.md","kind":"update"}],"status":"completed"}}`,
	`{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"done"}}`,
	`{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":2}}`,
}, "\n") + "\n"

func codexHead(t *testing.T, s *testutil.Sandbox) provider.Head {
	t.Helper()
	stream := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(stream, []byte(codexStream), 0o600); err != nil {
		t.Fatal(err)
	}
	// Shell builtins only: the sandbox PATH has no cat.
	body := "#!/bin/sh\nwhile IFS= read -r l; do printf '%s\\n' \"$l\"; done < '" + stream + "'\n"
	if runtime.GOOS == "windows" {
		body = "@echo off\r\ntype \"" + stream + "\"\r\n"
	}
	return provider.Head{
		ID: "codex", Name: "codex", Provider: "openai", Source: "cli",
		CapScore: 90, AuthReady: true,
		Executable: s.FakeBinary(t, "codex", body),
	}
}

// A dispatch to an agent head logs the commands it ran and the files it
// changed, each as a span under the dispatch span, cleaned and cut short.
func TestDispatch_LogsAgentToolCallsAndEdits(t *testing.T) {
	s := testutil.NewSandbox(t)
	if _, err := liveDispatcher(codexHead(t, s)).Dispatch(context.Background(), "edit the changelog",
		Options{RunID: "run-agent", TaskID: "task-agent"}); err != nil {
		t.Fatal(err)
	}
	events, err := runlog.Load("run-agent")
	if err != nil {
		t.Fatal(err)
	}
	var finished, call, edit *runlog.Event
	for i := range events {
		switch events[i].Kind {
		case runlog.KindDispatchFinished:
			finished = &events[i]
		case runlog.KindToolCall:
			call = &events[i]
		case runlog.KindEdit:
			edit = &events[i]
		}
	}
	if finished == nil || call == nil || edit == nil {
		t.Fatalf("want dispatch_finished, tool_call and edit events, got %+v", events)
	}
	if call.ParentSpanID != finished.SpanID || edit.ParentSpanID != finished.SpanID {
		t.Errorf("parents = %q, %q, want the dispatch span %q", call.ParentSpanID, edit.ParentSpanID, finished.SpanID)
	}
	if !strings.HasPrefix(call.Detail, "command: cat a.txt") || call.Status != "ok" {
		t.Errorf("tool call = %+v, want the command and an ok status", call)
	}
	if strings.ContainsRune(call.Detail, 0x1b) {
		t.Errorf("tool call detail kept an escape byte: %q", call.Detail)
	}
	if n := len([]rune(call.Detail)); n > len("command: ")+maxArgsRunes+1 {
		t.Errorf("tool call detail is %d runes, want it cut near %d", n, maxArgsRunes)
	}
	if edit.File != "CHANGELOG.md" || edit.Detail != "update" {
		t.Errorf("edit = %+v, want CHANGELOG.md, update", edit)
	}

	tr := waterfall.Build(events)
	var dispatch *waterfall.Span
	for _, sp := range tr.Flatten() {
		if sp.ID == finished.SpanID {
			dispatch = sp
		}
	}
	if dispatch == nil {
		t.Fatal("no dispatch span in the waterfall")
	}
	kinds := map[runlog.Kind]bool{}
	for _, c := range dispatch.Children {
		kinds[c.Kind] = true
	}
	if !kinds[runlog.KindToolCall] || !kinds[runlog.KindEdit] {
		t.Errorf("dispatch span children = %v, want the tool call and the edit", kinds)
	}
}

// An agent that runs more than the cap logs the cap and counts the rest.
func TestLogAgentEvents_CapsAndCounts(t *testing.T) {
	testutil.NewSandbox(t)
	evs := make([]executor.AgentEvent, maxAgentEvents+5)
	for i := range evs {
		evs[i] = executor.AgentEvent{Kind: executor.AgentToolCall, Tool: "command", Args: "ls"}
	}
	logAgentEvents(runlog.New("run-cap"), "task", "parent", evs)
	got, err := runlog.Load("run-cap")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != maxAgentEvents {
		t.Errorf("logged %d events, want %d", len(got), maxAgentEvents)
	}
	if m := dispatchMeta(Options{}, &executor.Response{AgentEvents: evs}); m["agent_events_omitted"] != 5 {
		t.Errorf("meta = %v, want agent_events_omitted 5", m)
	}
}

// An edit that came with its content carries its line counts in the trace.
func TestLogAgentEvents_EditLineCounts(t *testing.T) {
	testutil.NewSandbox(t)
	rl := runlog.New("run-counts")
	logAgentEvents(rl, "task", "parent", []executor.AgentEvent{
		{Kind: executor.AgentEdit, File: "notes.md", Change: "update", Status: "completed", Added: 3, Removed: 1},
		{Kind: executor.AgentEdit, File: "b.md", Change: "update"},
	})
	events, err := runlog.Load("run-counts")
	if err != nil || len(events) != 2 {
		t.Fatalf("events %+v (%v)", events, err)
	}
	if events[0].Detail != "update +3/-1" || events[1].Detail != "update" {
		t.Errorf("details %q, %q, want counts only where they were sent", events[0].Detail, events[1].Detail)
	}
}
