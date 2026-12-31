// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"

	"github.com/ankit373/hydra/internal/acp"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/pending"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/runid"
)

// acpActions maps an ACP tool kind to the ledger action it is. A kind not
// listed (think, switch_mode, other, or a new one) is treated as exec, the
// action a policy is most likely to guard.
var acpActions = map[string]ledger.Action{
	"read":   ledger.Read,
	"search": ledger.Read,
	"edit":   ledger.Write,
	"delete": ledger.Write,
	"move":   ledger.Write,
	"fetch":  ledger.Network,
}

// ledgerPermission answers an agent's permission requests from the ledger
// policy (#1905). Allow selects allow_once, never allow_always, so the next
// call is asked again. Deny and Ask reject. An Ask is also parked for
// `hyctl ask`, so the question reaches a person, and never reads as consent.
func ledgerPermission(h provider.Head, prompt string) func(context.Context, acp.PermissionRequest) string {
	return func(_ context.Context, req acp.PermissionRequest) string {
		reject := req.Option(acp.OptionRejectOnce, acp.OptionRejectAlways)
		action, resources := acpAccess(req.ToolCall)
		params := map[string]any{"toolCallId": req.ToolCall.ID, "title": req.ToolCall.Title,
			"kind": req.ToolCall.Kind, "rawInput": req.ToolCall.RawInput}
		pol, err := ledger.LoadPolicy(ledger.DefaultPolicyPath())
		if err != nil {
			return reject
		}
		// One option answers the whole call, so every file it touches has to pass.
		for _, resource := range resources {
			decision, err := ledger.Check(ledger.DefaultPath(), pol, ledger.CheckRequest{
				Agent: h.ID, Tool: acpTool(req.ToolCall), Resource: resource, Action: action, Params: params,
			})
			if err == nil && decision == ledger.Allow {
				continue
			}
			if err == nil && decision == ledger.Ask {
				_ = pending.Save(pending.Question{
					TaskID: runid.New(), Head: h.ID, Prompt: prompt, Resource: resource,
					Question: fmt.Sprintf("%s asks to %s: %s (%s %s). It was refused for this run.",
						h.ID, action, resource, acpTool(req.ToolCall), req.ToolCall.Title),
				})
			}
			return reject
		}
		return req.Option(acp.OptionAllowOnce)
	}
}

// acpTool is the tool name a ledger rule matches: the ACP kind, else "other".
func acpTool(tc acp.ToolCall) string {
	if tc.Kind == "" {
		return "other"
	}
	return tc.Kind
}

// acpAccess is the ledger action of a tool call and what it acts on: every path
// it names, else the command or URL in its input, else its title.
func acpAccess(tc acp.ToolCall) (ledger.Action, []string) {
	action, ok := acpActions[tc.Kind]
	if !ok {
		action = ledger.Exec
	}
	var paths []string
	add := func(p string) {
		if p == "" {
			return
		}
		// Cleaned, or "/w/../etc" would match a rule for "/w/**".
		if p = path.Clean(p); !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	for _, l := range tc.Locations {
		add(l.Path)
	}
	for _, d := range tc.Diffs {
		add(d.Path)
	}
	if len(paths) > 0 {
		return action, paths
	}
	var in struct {
		Command any    `json:"command"`
		URL     string `json:"url"`
	}
	_ = json.Unmarshal(tc.RawInput, &in)
	switch c := in.Command.(type) {
	case string:
		if c != "" {
			return action, []string{c}
		}
	case []any:
		if b, err := json.Marshal(c); err == nil && len(c) > 0 {
			return action, []string{string(b)}
		}
	}
	if in.URL != "" {
		return action, []string{in.URL}
	}
	return action, []string{tc.Title}
}
