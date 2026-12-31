// SPDX-License-Identifier: MIT

package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/ankit373/hydra/internal/util"
)

// Update kinds, the sessionUpdate discriminator. Others pass through with
// only Kind and Raw set.
const (
	UpdateAgentMessage   = "agent_message_chunk"
	UpdateAgentThought   = "agent_thought_chunk"
	UpdateUserMessage    = "user_message_chunk"
	UpdateToolCall       = "tool_call"
	UpdateToolCallUpdate = "tool_call_update"
)

// Permission option kinds.
const (
	OptionAllowOnce    = "allow_once"
	OptionAllowAlways  = "allow_always"
	OptionRejectOnce   = "reject_once"
	OptionRejectAlways = "reject_always"
)

// Update is one session/update notification.
type Update struct {
	Kind     string
	Text     string    // text of a *_chunk whose content block is text
	ToolCall *ToolCall // set for tool_call and tool_call_update
	Raw      json.RawMessage
}

// ToolCall is a tool call or an update to one. On an update, empty fields
// mean unchanged.
type ToolCall struct {
	ID        string          `json:"toolCallId"`
	Title     string          `json:"title"`
	Kind      string          `json:"kind"`
	Status    string          `json:"status"`
	Locations []Location      `json:"locations"`
	RawInput  json.RawMessage `json:"rawInput"`
	Diffs     []Diff          `json:"-"`
}

// Location is a file a tool call touches.
type Location struct {
	Path string `json:"path"`
	Line *int   `json:"line"`
}

// Diff is a file edit a tool call reports. OldText nil means a new file.
type Diff struct {
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText string  `json:"newText"`
}

// PermissionRequest is the agent asking before it runs a tool call.
type PermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCall           `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// PermissionOption is one answer the agent offers.
type PermissionOption struct {
	ID   string `json:"optionId"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Option is the id of the first offered option of any of kinds, in the
// order kinds are given, or "" when none is offered.
func (r PermissionRequest) Option(kinds ...string) string {
	for _, k := range kinds {
		for _, o := range r.Options {
			if o.Kind == k {
				return o.ID
			}
		}
	}
	return ""
}

func (t *ToolCall) UnmarshalJSON(b []byte) error {
	type plain ToolCall
	var w struct {
		plain
		Content []struct {
			Type string `json:"type"`
			Diff
		} `json:"content"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*t = ToolCall(w.plain)
	for _, c := range w.Content {
		if c.Type == "diff" {
			t.Diffs = append(t.Diffs, c.Diff)
		}
	}
	return nil
}

func parseUpdate(raw json.RawMessage) (Update, error) {
	var head struct {
		Kind    string          `json:"sessionUpdate"`
		Content json.RawMessage `json:"content"` // a block on a chunk, a list on a tool call
	}
	if err := json.Unmarshal(raw, &head); err != nil || head.Kind == "" {
		return Update{}, fmt.Errorf("%w: session/update has no sessionUpdate", ErrMalformed)
	}
	u := Update{Kind: head.Kind, Raw: raw}
	switch head.Kind {
	case UpdateAgentMessage, UpdateAgentThought, UpdateUserMessage:
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(head.Content, &block); err != nil {
			return Update{}, fmt.Errorf("%w: %s content: %v", ErrMalformed, head.Kind, err)
		}
		if block.Type == "text" {
			u.Text = block.Text
		}
	case UpdateToolCall, UpdateToolCallUpdate:
		var tc ToolCall
		if err := json.Unmarshal(raw, &tc); err != nil || tc.ID == "" {
			return Update{}, fmt.Errorf("%w: %s without a toolCallId", ErrMalformed, head.Kind)
		}
		u.ToolCall = &tc
	}
	return u, nil
}

// Result is everything one prompt turn produced.
type Result struct {
	Text        string // the agent's message chunks, joined
	Truncated   bool
	StopReason  string
	ToolCalls   []ToolCall // in the order reported, updates included
	Permissions []PermissionRequest
	Stderr      string // what the agent logged, capped at 64 KiB
}

// Run starts the agent, runs one prompt in a new session rooted at cwd and
// returns what it produced. h may observe updates and answer permissions;
// Run records both either way. An empty cwd is the working directory.
func Run(ctx context.Context, cfg Config, cwd, prompt string, h Handler) (res Result, err error) {
	if cwd == "" {
		if cwd, err = os.Getwd(); err != nil {
			return res, err
		}
	}
	text := util.NewAccumulator(0)
	var mu sync.Mutex
	wrapped := Handler{
		OnUpdate: func(u Update) {
			if u.Kind == UpdateAgentMessage {
				_, _ = text.Write([]byte(u.Text))
			}
			if u.ToolCall != nil {
				mu.Lock()
				res.ToolCalls = append(res.ToolCalls, *u.ToolCall)
				mu.Unlock()
			}
			if h.OnUpdate != nil {
				h.OnUpdate(u)
			}
		},
		OnPermission: func(ctx context.Context, req PermissionRequest) string {
			mu.Lock()
			res.Permissions = append(res.Permissions, req)
			mu.Unlock()
			if h.OnPermission == nil {
				return req.Option(OptionRejectOnce, OptionRejectAlways)
			}
			return h.OnPermission(ctx, req)
		},
	}

	c, err := Start(cfg, wrapped)
	if err != nil {
		return res, err
	}
	stop, err := runTurn(ctx, c, cwd, prompt)
	_ = c.Close() // after this no callback runs, so res is ours alone
	res.StopReason, res.Text, res.Truncated = stop, text.String(), text.Truncated()
	res.Stderr = c.Stderr()
	return res, err
}

func runTurn(ctx context.Context, c *Client, cwd, prompt string) (string, error) {
	if _, err := c.Initialize(ctx); err != nil {
		return "", err
	}
	sid, err := c.NewSession(ctx, cwd)
	if err != nil {
		return "", err
	}
	return c.Prompt(ctx, sid, prompt)
}
