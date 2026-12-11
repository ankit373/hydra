// SPDX-License-Identifier: MIT

package tools

import (
	"github.com/ankit373/hydra/internal/idle"
	"github.com/ankit373/hydra/internal/loop"
)

// DefaultKeepResults is how many recent tool results a request keeps whole.
const DefaultKeepResults = 3

// Masker is loop.Config.Compact over idle.Mask, the same code served
// conversations use: every turn before the last keep tool results is cut to
// one line naming its size and call, and system and user turns stay whole.
func Masker(keep int) func([]loop.Message) []loop.Message {
	return func(history []loop.Message) []loop.Message {
		turns := idle.Turns{Turns: make([]idle.Turn, len(history))}
		tail, seen := len(history), 0
		for i, m := range history {
			turns.Turns[i] = idle.Turn{Role: m.Role, Text: m.Content}
			if m.ToolCallID != "" {
				turns.Turns[i].Ref = "call " + m.ToolCallID
			}
		}
		for i := len(history) - 1; i >= 0 && seen < keep; i-- {
			if history[i].Role == "tool" {
				tail, seen = i, seen+1
			}
		}
		if seen < keep {
			return history
		}
		masked := idle.Mask(turns, len(history)-tail)
		out := make([]loop.Message, len(history))
		for i, m := range history {
			// A short turn, such as an assistant turn that only called tools, would grow.
			if t := masked.Turns[i].Text; len(t) < len(m.Content) {
				m.Content = t
			}
			out[i] = m
		}
		return out
	}
}
