// SPDX-License-Identifier: MIT

package acp

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/acp/acptest"
)

func TestMain(m *testing.M) {
	acptest.Main()
	os.Exit(m.Run())
}

func fake(t *testing.T, mode string) Config {
	cmd, args, env := acptest.Command(t, mode)
	return Config{Command: cmd, Args: args, Env: env}
}

func TestClient_InitializeAndPrompt(t *testing.T) {
	res, err := Run(t.Context(), fake(t, acptest.Basic), t.TempDir(), "add a line to notes.md", Handler{})
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != "end_turn" {
		t.Errorf("StopReason = %q, want end_turn", res.StopReason)
	}
	// No handler rejects: silence is never consent.
	if res.Text != "hello world [selected:no]" {
		t.Errorf("Text = %q, want the message chunks with the permission rejected", res.Text)
	}
	if len(res.ToolCalls) != 2 || res.ToolCalls[0].ID != "call-1" || res.ToolCalls[1].Status != "completed" {
		t.Fatalf("ToolCalls = %+v, want call-1 and its completed update", res.ToolCalls)
	}
	d := res.ToolCalls[0].Diffs
	if len(d) != 1 || d[0].Path != "/w/notes.md" || d[0].OldText == nil || *d[0].OldText != "a\n" || d[0].NewText != "a\nb\n" {
		t.Errorf("Diffs = %+v, want the notes.md edit", d)
	}
	if len(res.Permissions) != 1 || res.Permissions[0].ToolCall.Title != "Run make test" {
		t.Errorf("Permissions = %+v, want the make test request", res.Permissions)
	}
}

func TestClient_StreamsUpdatesInOrder(t *testing.T) {
	var kinds []string
	h := Handler{OnUpdate: func(u Update) { kinds = append(kinds, u.Kind) }}
	if _, err := Run(t.Context(), fake(t, acptest.Basic), t.TempDir(), "p", h); err != nil {
		t.Fatal(err)
	}
	want := []string{UpdateAgentThought, UpdateAgentMessage, UpdateToolCall, UpdateToolCallUpdate,
		UpdateAgentMessage, UpdateAgentMessage}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Errorf("updates = %v, want %v", kinds, want)
	}
}

func TestClient_PermissionRequestCallsBack(t *testing.T) {
	var got PermissionRequest
	h := Handler{OnPermission: func(_ context.Context, req PermissionRequest) string {
		got = req
		return req.Option(OptionAllowOnce)
	}}
	res, err := Run(t.Context(), fake(t, acptest.Basic), t.TempDir(), "p", h)
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionID != "sess-1" || got.ToolCall.ID != "call-2" || got.ToolCall.Kind != "execute" || len(got.Options) != 2 {
		t.Errorf("callback saw %+v", got)
	}
	if !strings.HasSuffix(res.Text, "[selected:yes]") {
		t.Errorf("Text = %q, want the agent to have received the allow", res.Text)
	}
}

func TestClient_PermissionEmptyChoiceIsCancelled(t *testing.T) {
	h := Handler{OnPermission: func(context.Context, PermissionRequest) string { return "" }}
	res, err := Run(t.Context(), fake(t, acptest.Basic), t.TempDir(), "p", h)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(res.Text, "[cancelled:]") {
		t.Errorf("Text = %q, want the cancelled outcome", res.Text)
	}
}

func TestClient_CancelStopsAgent(t *testing.T) {
	for _, mode := range []string{acptest.CancelOK, acptest.CancelIgnore} {
		t.Run(mode, func(t *testing.T) {
			defer func(g time.Duration) { cancelGrace = g }(cancelGrace)
			cancelGrace = 200 * time.Millisecond

			ctx, cancel := context.WithCancel(t.Context())
			var once sync.Once
			h := Handler{OnUpdate: func(Update) { once.Do(cancel) }} // cancel once the turn is running
			start := time.Now()
			res, err := Run(ctx, fake(t, mode), t.TempDir(), "p", h)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
			if mode == acptest.CancelOK && res.StopReason != "cancelled" {
				t.Errorf("StopReason = %q, want the agent's cancelled", res.StopReason)
			}
			if el := time.Since(start); el > 10*time.Second {
				t.Errorf("Run took %v after cancel; the agent was not stopped", el)
			}
		})
	}
}

func TestClient_MalformedMessageIsAnError(t *testing.T) {
	_, err := Run(t.Context(), fake(t, acptest.Malformed), t.TempDir(), "p", Handler{})
	if !errors.Is(err, ErrMalformed) {
		t.Errorf("err = %v, want ErrMalformed", err)
	}
}

// The client offers no file system, so the agent must hear method not found
// rather than wait forever.
func TestClient_UnofferedMethodIsRefused(t *testing.T) {
	res, err := Run(t.Context(), fake(t, acptest.AsksFS), t.TempDir(), "p", Handler{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "-32601" {
		t.Errorf("agent got %q, want error -32601", res.Text)
	}
}

func TestClient_AgentThatIsNotThere(t *testing.T) {
	if _, err := Run(t.Context(), Config{Command: "hydra-acp-agent-that-does-not-exist"}, "", "p", Handler{}); err == nil {
		t.Error("Run succeeded with no agent")
	}
}
