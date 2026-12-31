// SPDX-License-Identifier: MIT

// Package acptest is a scripted ACP agent for tests. A test binary runs it
// from TestMain when started with Arg, then starts itself as the agent.
package acptest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"
)

// Arg, followed by a script name, makes the test binary the agent. An
// argument rather than an env var, since a head's environment is scrubbed.
const Arg = "hydra-acp-fake-agent"

// Scripts.
const (
	// Basic streams a thought, text, an edit tool call and its update, asks
	// permission for a command, reports the answer as text, then ends the turn.
	Basic = "basic"
	// CancelOK answers session/cancel with stopReason cancelled.
	CancelOK = "cancel-ok"
	// CancelIgnore never answers once the prompt starts, so only a kill ends it.
	CancelIgnore = "cancel-ignore"
	// Malformed writes a line that is not JSON once the prompt starts.
	Malformed = "malformed"
	// AsksFS calls fs/read_text_file, which the client did not offer, and
	// reports the error code it got back as text.
	AsksFS = "asks-fs"
)

// Main runs the script named after Arg and exits, or returns when the binary
// was not started with Arg. Call it first in TestMain.
func Main() {
	// go test always passes flags, so this is a head started without its args.
	// Going on would run the whole suite, which starts itself again.
	if len(os.Args) == 1 {
		fmt.Fprintln(os.Stderr, "acptest: started without "+Arg)
		os.Exit(2)
	}
	if len(os.Args) != 3 || os.Args[1] != Arg {
		return
	}
	if err := Serve(os.Args[2], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Command is the current test binary and the args that make it run script
// mode as an agent.
func Command(t testing.TB, mode string) (string, []string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return self, []string{Arg, mode}
}

type msg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error,omitempty"`
}

type agent struct {
	in  *bufio.Scanner
	out io.Writer
}

// Serve speaks the script over in and out until the client closes in.
func Serve(mode string, in io.Reader, out io.Writer) error {
	a := &agent{in: bufio.NewScanner(in), out: out}
	for {
		m, ok := a.read()
		if !ok {
			return nil
		}
		switch m.Method {
		case "initialize":
			a.reply(m.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}, "authMethods": []any{}})
		case "session/new":
			a.reply(m.ID, map[string]any{"sessionId": "sess-1"})
		case "session/prompt":
			if err := a.prompt(mode, m.ID); err != nil {
				return err
			}
		}
	}
}

func (a *agent) prompt(mode string, id json.RawMessage) error {
	switch mode {
	case Basic:
		a.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": text("thinking")})
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": text("hello ")})
		a.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "call-1", "title": "Edit notes.md", "kind": "edit",
			"status": "pending", "locations": []any{map[string]any{"path": "/w/notes.md"}},
			"content": []any{map[string]any{"type": "diff", "path": "/w/notes.md", "oldText": "a\n", "newText": "a\nb\n"}},
		})
		a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "call-1", "status": "completed"})
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": text("world")})
		a.send(map[string]any{"jsonrpc": "2.0", "id": 900, "method": "session/request_permission", "params": map[string]any{
			"sessionId": "sess-1",
			"toolCall":  map[string]any{"toolCallId": "call-2", "title": "Run make test", "kind": "execute"},
			"options": []any{
				map[string]any{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "no", "name": "Reject", "kind": "reject_once"},
			},
		}})
		r, ok := a.read()
		if !ok {
			return nil
		}
		var res struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		_ = json.Unmarshal(r.Result, &res)
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk",
			"content": text(" [" + res.Outcome.Outcome + ":" + res.Outcome.OptionID + "]")})
		a.reply(id, map[string]any{"stopReason": "end_turn"})
	case CancelOK, CancelIgnore:
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": text("working")})
		for {
			m, ok := a.read()
			if !ok {
				return nil
			}
			if m.Method == "session/cancel" && mode == CancelOK {
				a.reply(id, map[string]any{"stopReason": "cancelled"})
				return nil
			}
		}
	case Malformed:
		_, _ = io.WriteString(a.out, "this is not json\n")
	case AsksFS:
		a.send(map[string]any{"jsonrpc": "2.0", "id": 901, "method": "fs/read_text_file",
			"params": map[string]any{"sessionId": "sess-1", "path": "/etc/hosts"}})
		r, _ := a.read()
		code := 0
		if r.Error != nil {
			code = r.Error.Code
		}
		a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": text(fmt.Sprint(code))})
		a.reply(id, map[string]any{"stopReason": "end_turn"})
	}
	return nil
}

func text(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func (a *agent) read() (msg, bool) {
	var m msg
	if !a.in.Scan() {
		return m, false
	}
	_ = json.Unmarshal(a.in.Bytes(), &m)
	return m, true
}

func (a *agent) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *agent) update(u map[string]any) {
	a.send(map[string]any{"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": "sess-1", "update": u}})
}

func (a *agent) send(m map[string]any) {
	b, _ := json.Marshal(m)
	_, _ = a.out.Write(append(b, '\n'))
}
