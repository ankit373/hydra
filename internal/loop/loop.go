// SPDX-License-Identifier: MIT

// Package loop is hydra's thin agent loop. It imports nothing from hydra and
// reaches the router only through hyctl serve, so it can move to its own repo.
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Tool is one thing the model may call. An error from Call goes back to the
// model as the result, so it can try again; it does not end the run.
type Tool interface {
	Def() ToolDef
	Call(ctx context.Context, args json.RawMessage) (string, error)
}

// Pinner is a tool whose text joins the system turn on every step, such as
// notes the model keeps. It is never part of the history, so nothing masks it.
type Pinner interface {
	Pinned() string
}

// Stop is why a run ended.
type Stop string

const (
	Answered Stop = "answered" // the model replied with no tool call
	StepCap  Stop = "step_cap" // MaxSteps model turns, still calling tools
	CostCap  Stop = "cost_cap" // spend reached MaxCostUSD
	Canceled Stop = "canceled" // the context ended
	Checked  Stop = "checked"  // Check judged an answer and the run ends on its verdict
)

// DefaultMaxSteps bounds a run that names no cap.
const DefaultMaxSteps = 30

// Config is one run's model, tools and caps.
type Config struct {
	Client     *Client
	Tools      []Tool
	MaxSteps   int     // 0 means DefaultMaxSteps
	MaxCostUSD float64 // 0 means no cap

	// Compact shortens what each request sends; the history keeps every turn whole. Nil sends it all.
	Compact func([]Message) []Message
	// OnStep hears about each step once its tools have run.
	OnStep func(Step)

	// Check judges each answer. A fail goes back to the model as Verdict.Feedback,
	// at most Retries times; nil ends the run on the first answer, unchecked.
	Check   func(ctx context.Context, answer string, history []Message) Verdict
	Retries int
}

// Verdict is what Check made of one answer.
type Verdict struct {
	Checked  bool // false: the check could not run, which the model cannot fix, so the run ends
	Passed   bool
	Feedback string // the user turn sent after a fail; the checker fences what the model wrote
}

// Step is one model turn: the calls it made, what their results weigh, and
// how many bytes Compact kept out of the request.
type Step struct {
	N           int
	Calls       []ToolCall
	ResultBytes int
	SavedBytes  int
}

// stallAfter identical calls in a row get StallNotice once.
const stallAfter = 3

// StallNotice is the turn a model repeating one call is sent.
const StallNotice = "You have made the same tool call with the same arguments three times in a row. " +
	"It will not give a different result. Try something else, or answer with what you have."

// Result is how a run ended and the history that got it there.
type Result struct {
	Answer  string
	Stop    Stop
	Steps   int
	CostUSD float64
	History []Message
	Verdict *Verdict // the last answer's, nil when nothing was checked
	Retried int      // failed checks sent back to the model
}

// Run works on task until the model stops calling tools or a cap ends it.
// With a Check, an answer ends the run only once it passes or the retries run out.
func Run(ctx context.Context, cfg Config, system, task string) (Result, error) {
	tools := make(map[string]Tool, len(cfg.Tools))
	defs := make([]ToolDef, 0, len(cfg.Tools))
	var pinned []Pinner
	for _, t := range cfg.Tools {
		d := t.Def()
		tools[d.Function.Name] = t
		defs = append(defs, d)
		if p, ok := t.(Pinner); ok {
			pinned = append(pinned, p)
		}
	}
	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = DefaultMaxSteps
	}

	var res Result
	if system != "" {
		res.History = append(res.History, Message{Role: "system", Content: system})
	}
	res.History = append(res.History, Message{Role: "user", Content: task})
	var lastCall string
	repeats := 0
	for res.Steps < maxSteps {
		if ctx.Err() != nil {
			res.Stop = Canceled
			return res, ctx.Err()
		}
		send, saved := res.History, 0
		if cfg.Compact != nil {
			send = cfg.Compact(res.History)
			saved = size(res.History) - size(send)
		}
		reply, usage, err := cfg.Client.Chat(ctx, withPinned(send, pinned), defs)
		if err != nil {
			if ctx.Err() != nil {
				res.Stop = Canceled
				return res, ctx.Err()
			}
			return res, err
		}
		res.Steps++
		res.CostUSD += usage.Cost
		reply.Role = "assistant"
		res.History = append(res.History, reply)
		if len(reply.ToolCalls) == 0 {
			res.Answer, res.Stop = reply.Content, Answered
			if cfg.Check == nil {
				return res, nil
			}
			v := cfg.Check(ctx, reply.Content, res.History)
			res.Verdict, res.Stop = &v, Checked
			if !v.Checked || v.Passed || res.Retried >= cfg.Retries {
				return res, nil
			}
			res.Retried++
			res.History = append(res.History, Message{Role: "user", Content: v.Feedback})
		}
		if cfg.MaxCostUSD > 0 && res.CostUSD >= cfg.MaxCostUSD {
			res.Stop = CostCap
			return res, nil
		}
		if len(reply.ToolCalls) == 0 {
			continue
		}
		step := Step{N: res.Steps, Calls: reply.ToolCalls, SavedBytes: saved}
		stalled := false
		for _, call := range reply.ToolCalls {
			out := runTool(ctx, tools, call)
			step.ResultBytes += len(out)
			res.History = append(res.History, Message{Role: "tool", ToolCallID: call.ID, Content: out})

			if key := call.Function.Name + "\x00" + call.Function.Arguments; key == lastCall {
				repeats++
			} else {
				lastCall, repeats = key, 1
			}
			stalled = stalled || repeats == stallAfter
		}
		if stalled {
			res.History = append(res.History, Message{Role: "user", Content: StallNotice})
		}
		if cfg.OnStep != nil {
			cfg.OnStep(step)
		}
	}
	res.Stop = StepCap
	return res, nil
}

// withPinned returns history with each pinner's text added to the system turn,
// copying only that turn so the history itself stays as the model wrote it.
func withPinned(history []Message, pinned []Pinner) []Message {
	var extra strings.Builder
	for _, p := range pinned {
		if text := p.Pinned(); text != "" {
			extra.WriteString("\n\n" + text)
		}
	}
	if extra.Len() == 0 {
		return history
	}
	if len(history) > 0 && history[0].Role == "system" {
		out := slices.Clone(history)
		out[0].Content += extra.String()
		return out
	}
	return append([]Message{{Role: "system", Content: strings.TrimPrefix(extra.String(), "\n\n")}}, history...)
}

// size is what the history's text weighs, the part Compact can shrink.
func size(history []Message) int {
	n := 0
	for _, m := range history {
		n += len(m.Content)
	}
	return n
}

func runTool(ctx context.Context, tools map[string]Tool, call ToolCall) string {
	t, ok := tools[call.Function.Name]
	if !ok {
		return fmt.Sprintf("error: no tool named %q", call.Function.Name)
	}
	out, err := t.Call(ctx, json.RawMessage(call.Function.Arguments))
	if err != nil {
		return "error: " + err.Error()
	}
	return out
}
