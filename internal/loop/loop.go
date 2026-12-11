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
)

// DefaultMaxSteps bounds a run that names no cap.
const DefaultMaxSteps = 30

// Config is one run's model, tools and caps.
type Config struct {
	Client     *Client
	Tools      []Tool
	MaxSteps   int     // 0 means DefaultMaxSteps
	MaxCostUSD float64 // 0 means no cap
}

// Result is how a run ended and the history that got it there.
type Result struct {
	Answer  string
	Stop    Stop
	Steps   int
	CostUSD float64
	History []Message
}

// Run works on task until the model stops calling tools or a cap ends it.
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
	for res.Steps < maxSteps {
		if ctx.Err() != nil {
			res.Stop = Canceled
			return res, ctx.Err()
		}
		reply, usage, err := cfg.Client.Chat(ctx, withPinned(res.History, pinned), defs)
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
			return res, nil
		}
		if cfg.MaxCostUSD > 0 && res.CostUSD >= cfg.MaxCostUSD {
			res.Stop = CostCap
			return res, nil
		}
		for _, call := range reply.ToolCalls {
			res.History = append(res.History, Message{
				Role: "tool", ToolCallID: call.ID, Content: runTool(ctx, tools, call),
			})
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
