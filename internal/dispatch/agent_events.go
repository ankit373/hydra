// SPDX-License-Identifier: MIT

package dispatch

import (
	"fmt"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/util"
)

const (
	// maxAgentEvents caps what one dispatch logs; an agent can run hundreds of
	// commands, and the rest is counted on the dispatch span.
	maxAgentEvents = 200
	maxArgsRunes   = 120
	maxFileRunes   = 300
)

// logAgentEvents writes the tool calls and edits an agent head reported, each
// as its own span under the dispatch span. The text came from the agent, so it
// is cleaned for a terminal and cut short here, once, for every reader.
func logAgentEvents(rl *runlog.Logger, taskID, parent string, events []executor.AgentEvent) {
	for _, ae := range events[:min(len(events), maxAgentEvents)] {
		e := runlog.Event{
			TaskID: taskID, SpanID: runlog.NewSpanID(), ParentSpanID: parent,
			Status:     agentStatus(ae.Status),
			DurationMS: ae.Duration.Milliseconds(),
		}
		switch ae.Kind {
		case executor.AgentToolCall:
			e.Kind = runlog.KindToolCall
			e.Detail = agentText(ae.Tool, 40)
			if args := agentText(ae.Args, maxArgsRunes); args != "" {
				e.Detail += ": " + args
			}
		case executor.AgentEdit:
			// The agent reported no content, so there is no snapshot and no
			// line counts; Detail is the kind of change.
			e.Kind = runlog.KindEdit
			e.File = agentText(ae.File, maxFileRunes)
			e.Detail = agentText(ae.Change, 20)
			if ae.Added > 0 || ae.Removed > 0 {
				e.Detail += fmt.Sprintf(" +%d/-%d", ae.Added, ae.Removed)
			}
		default:
			continue
		}
		_ = rl.Append(e)
	}
}

// agentStatus reads an agent's "completed" as ok, so the trace marks it the
// way it marks a head that answered.
func agentStatus(s string) string {
	if s == "completed" {
		return "ok"
	}
	return agentText(s, 20)
}

// agentText makes agent text safe to print on one line and at most n runes long.
func agentText(s string, n int) string {
	r := []rune(util.SafeTerminal(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}
