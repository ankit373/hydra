// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// codexEvent is one line of `codex exec --json`. Event and item shapes from
// https://learn.chatgpt.com/docs/non-interactive-mode#make-output-machine-readable,
// command and file_change fields from the SDK's types (openai/codex sdk/typescript/src/items.ts).
type codexEvent struct {
	Type    string       `json:"type"`
	Item    codexItem    `json:"item"`
	Usage   *codexUsage  `json:"usage"`
	Error   codexError   `json:"error"`
	Message string       `json:"message"`
	Msg     *codexOldMsg `json:"msg"`
}

// codexOldMsg is the payload of one line of the stream `codex exec --json`
// printed from rust-v0.8.0 until rust-v0.43.0 made the thread events above
// its --json: {"id":..., "msg":{"type":...}} (codex-rs core protocol.rs).
// token_count is one response's usage, flat up to rust-v0.30.0, then a
// running total under info.total_token_usage.
type codexOldMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	codexUsage
	Info *struct {
		Total codexUsage `json:"total_token_usage"`
	} `json:"info"`
}

type codexItem struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Command string `json:"command"`
	Status  string `json:"status"`
	Changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
}

// codexUsage is one turn's usage. cached_input_tokens is read as a part of
// input_tokens, the way OpenAI's API counts cached tokens; the docs don't say.
type codexUsage struct {
	InputTokens       int `json:"input_tokens"`
	CachedInputTokens int `json:"cached_input_tokens"`
	OutputTokens      int `json:"output_tokens"`
}

type codexError struct {
	Message string `json:"message"`
}

// parseCodexJSON reads a `codex exec --json` stream: the answer is the last
// agent message, usage is summed over turn.completed events, and the
// commands and file changes come back as events.
func parseCodexJSON(stdout []byte) (cliParsed, error) {
	var p cliParsed
	completed, fatal := false, ""
	var oldAnswer *string
	var oldUsage codexUsage
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return cliParsed{}, err
		}
		if ev.Msg != nil {
			switch ev.Msg.Type {
			case "agent_message":
				oldAnswer = &ev.Msg.Message
			case "token_count":
				if ev.Msg.Info != nil {
					oldUsage = ev.Msg.Info.Total
				} else {
					oldUsage.InputTokens += ev.Msg.InputTokens
					oldUsage.CachedInputTokens += ev.Msg.CachedInputTokens
					oldUsage.OutputTokens += ev.Msg.OutputTokens
				}
			case "error":
				fatal = ev.Msg.Message
			}
			continue
		}
		switch ev.Type {
		case "turn.failed":
			return cliParsed{}, fmt.Errorf("%w: %s", errCLIFailed, ev.Error.Message)
		case "turn.completed":
			if ev.Usage == nil {
				return cliParsed{}, errors.New("turn.completed carries no usage")
			}
			completed = true
			p.InputTokens += ev.Usage.InputTokens
			p.CacheReadTokens += ev.Usage.CachedInputTokens
			p.OutputTokens += ev.Usage.OutputTokens
		case "item.completed":
			p.addItem(ev.Item)
		case "error":
			fatal = ev.Message
		}
	}
	if !completed && oldAnswer != nil {
		return cliParsed{
			Answer:          *oldAnswer,
			InputTokens:     oldUsage.InputTokens,
			CacheReadTokens: oldUsage.CachedInputTokens,
			OutputTokens:    oldUsage.OutputTokens,
			NoUsage:         oldUsage == codexUsage{},
		}, nil
	}
	if !completed && fatal != "" {
		return cliParsed{}, fmt.Errorf("%w: %s", errCLIFailed, fatal)
	}
	if !completed {
		return cliParsed{}, errors.New("stream ended before turn.completed")
	}
	return p, nil
}

func (p *cliParsed) addItem(it codexItem) {
	switch it.Type {
	case "agent_message":
		p.Answer = it.Text
	case "command_execution":
		p.Events = append(p.Events, AgentEvent{
			Kind: AgentToolCall, Tool: "command", Args: it.Command, Status: it.Status,
		})
	case "file_change":
		for _, c := range it.Changes {
			p.Events = append(p.Events, AgentEvent{
				Kind: AgentEdit, File: c.Path, Change: c.Kind, Status: it.Status,
			})
		}
	}
}
