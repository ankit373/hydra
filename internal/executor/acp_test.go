// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/acp"
	"github.com/ankit373/hydra/internal/acp/acptest"
	"github.com/ankit373/hydra/internal/provider"
	acpprov "github.com/ankit373/hydra/internal/provider/acp"
	"github.com/ankit373/hydra/internal/testutil"
)

func TestMain(m *testing.M) {
	acptest.Main()
	os.Exit(m.Run())
}

func acpHead(t *testing.T, mode string) provider.Head {
	cmd, args := acptest.Command(t, mode)
	raw, _ := json.Marshal(args)
	return provider.Head{ID: "fake-agent", Source: "acp", Provider: "acp", Executable: cmd,
		Meta: map[string]string{acpprov.MetaArgs: string(raw)}}
}

func TestFor_ACPSource(t *testing.T) {
	h := provider.Head{ID: "a", Source: "acp", Executable: "/bin/agent"}
	if _, ok := For(h).(*ACPExecutor); !ok {
		t.Errorf("For(acp head) = %T, want *ACPExecutor", For(h))
	}
	if r := Unroutable(h); r != "" {
		t.Errorf("Unroutable = %q, want routable", r)
	}
}

func TestACPExecutor_ReturnsFinalText(t *testing.T) {
	testutil.NewSandbox(t)
	resp, err := (&ACPExecutor{}).Execute(context.Background(), Request{Head: acpHead(t, acptest.Basic), Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	// No policy is configured, so the ledger's default allows the command.
	if resp.Output != "hello world [selected:yes]" {
		t.Errorf("Output = %q", resp.Output)
	}
	if resp.FinishReason != "end_turn" || !resp.TokensEstimated || resp.OutputTokens == 0 || resp.Model != "fake-agent" {
		t.Errorf("resp = %+v", resp)
	}
}

func TestACPExecutor_ProtocolErrorFails(t *testing.T) {
	testutil.NewSandbox(t)
	_, err := (&ACPExecutor{}).Execute(context.Background(), Request{Head: acpHead(t, acptest.Malformed), Prompt: "p"})
	var ce *CLIError
	if err == nil || !errors.As(err, &ce) {
		t.Errorf("err = %v, want a CLIError", err)
	}
}

func TestACPExecutor_LogsToolCallsAndEdits(t *testing.T) {
	testutil.NewSandbox(t)
	resp, err := (&ACPExecutor{}).Execute(context.Background(), Request{Head: acpHead(t, acptest.Basic), Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	ev := resp.AgentEvents
	if len(ev) != 2 {
		t.Fatalf("AgentEvents = %+v, want the edit call and its file edit", ev)
	}
	if c := ev[0]; c.Kind != AgentToolCall || c.Tool != "edit" || c.Args != "/w/notes.md" || c.Status != "completed" {
		t.Errorf("tool call = %+v, want the completed edit of notes.md", c)
	}
	if e := ev[1]; e.Kind != AgentEdit || e.File != "/w/notes.md" || e.Change != "update" || e.Added != 1 || e.Removed != 0 {
		t.Errorf("edit = %+v, want notes.md updated +1/-0", e)
	}
}

func TestACPEvents_FoldsUpdatesAndTimesTheCall(t *testing.T) {
	e := newACPEvents()
	clock := time.Unix(0, 0)
	e.now = func() time.Time { clock = clock.Add(time.Second); return clock }
	e.OnUpdate(acp.Update{ToolCall: &acp.ToolCall{ID: "1", Title: "Run tests", Kind: "execute", Status: "pending",
		RawInput: json.RawMessage(`{"command":"go test ./..."}`)}})
	e.OnUpdate(acp.Update{ToolCall: &acp.ToolCall{ID: "1", Status: "in_progress"}})
	e.OnUpdate(acp.Update{ToolCall: &acp.ToolCall{ID: "1", Status: "failed"}})
	e.OnUpdate(acp.Update{Kind: acp.UpdateAgentMessage, Text: "x"})
	ev := e.Events()
	if len(ev) != 1 || ev[0].Args != "go test ./..." || ev[0].Status != "failed" || ev[0].Duration != time.Second {
		t.Errorf("events = %+v, want one failed go test call that took 1s", ev)
	}
}

func TestLineDelta(t *testing.T) {
	cases := []struct {
		before, after  string
		added, removed int
	}{
		{"", "a\nb\n", 2, 0},
		{"a\nb\n", "a\nc\n", 1, 1},
		{"a\na\n", "a\n", 0, 1},
		{"a\n", "a\n", 0, 0},
	}
	for _, c := range cases {
		if a, r := lineDelta(c.before, c.after); a != c.added || r != c.removed {
			t.Errorf("lineDelta(%q, %q) = +%d/-%d, want +%d/-%d", c.before, c.after, a, r, c.added, c.removed)
		}
	}
}
