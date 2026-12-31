// SPDX-License-Identifier: MIT

package executor

import (
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/acp"
	"github.com/ankit373/hydra/internal/util"
)

// acpEvents folds an ACP session's tool_call and tool_call_update stream into
// one AgentEvent per call plus one per file it edited (#1906). OnUpdate runs
// on the client's read loop, one update at a time.
type acpEvents struct {
	now   func() time.Time
	order []string
	calls map[string]*acpCall
}

type acpCall struct {
	tc         acp.ToolCall
	start, end time.Time
}

func newACPEvents() *acpEvents {
	return &acpEvents{now: time.Now, calls: map[string]*acpCall{}}
}

func (e *acpEvents) OnUpdate(u acp.Update) {
	if u.ToolCall == nil {
		return
	}
	in := *u.ToolCall
	c, ok := e.calls[in.ID]
	if !ok {
		c = &acpCall{start: e.now()}
		e.calls[in.ID] = c
		e.order = append(e.order, in.ID)
	}
	mergeToolCall(&c.tc, in)
	if c.tc.Status == "completed" || c.tc.Status == "failed" {
		c.end = e.now()
	}
}

// mergeToolCall applies an update: a field it carries replaces the old one.
func mergeToolCall(dst *acp.ToolCall, in acp.ToolCall) {
	dst.ID = in.ID
	for _, f := range [][2]*string{{&dst.Title, &in.Title}, {&dst.Kind, &in.Kind}, {&dst.Status, &in.Status}} {
		if *f[1] != "" {
			*f[0] = *f[1]
		}
	}
	if len(in.Locations) > 0 {
		dst.Locations = in.Locations
	}
	if len(in.RawInput) > 0 {
		dst.RawInput = in.RawInput
	}
	if len(in.Diffs) > 0 {
		dst.Diffs = in.Diffs
	}
}

// Events is the record in the order the calls began.
func (e *acpEvents) Events() []AgentEvent {
	var out []AgentEvent
	for _, id := range e.order {
		c := e.calls[id]
		_, resources := acpAccess(c.tc)
		ev := AgentEvent{Kind: AgentToolCall, Tool: acpTool(c.tc), Args: strings.Join(resources, " "), Status: c.tc.Status}
		if !c.end.IsZero() {
			ev.Duration = c.end.Sub(c.start)
		}
		out = append(out, ev)
		for _, d := range c.tc.Diffs {
			change, old := "update", ""
			if d.OldText == nil {
				change = "add"
			} else {
				old = *d.OldText
			}
			added, removed := lineDelta(old, d.NewText)
			out = append(out, AgentEvent{Kind: AgentEdit, File: d.Path, Change: change,
				Status: c.tc.Status, Added: added, Removed: removed})
		}
	}
	return out
}

// lineDelta counts lines only in after (added) and only in before (removed),
// matching equal lines as a multiset: O(n), and exact for the common edit.
func lineDelta(before, after string) (added, removed int) {
	seen := map[string]int{}
	for _, l := range util.SplitLines(before) {
		seen[l]++
	}
	for _, l := range util.SplitLines(after) {
		if seen[l] > 0 {
			seen[l]--
			continue
		}
		added++
	}
	for _, n := range seen {
		removed += n
	}
	return added, removed
}
