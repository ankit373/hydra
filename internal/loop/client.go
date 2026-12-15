// SPDX-License-Identifier: MIT

package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Message is one turn on the OpenAI chat wire.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// ToolCall is the model asking for one call; Arguments is a JSON string, as the wire has it.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names the tool and carries its arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolDef is a tool offered to the model; Parameters is its JSON Schema.
type ToolDef struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Function describes a tool by name.
type Function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Usage is what one reply cost. Cost is in USD, as hyctl serve reports it.
type Usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
}

// Harness is the name this loop gives serve in X-Hydra-Harness, so its answers
// are recorded apart from those of other harnesses.
const Harness = "hydra-loop"

// Client talks to hyctl serve, and only to it, so the loop can live in its own repo.
type Client struct {
	URL   string // base URL, for example http://127.0.0.1:8787
	Token string
	Model string // "hydra" routes; a head id pins
	HTTP  *http.Client
}

type chatReply struct {
	Choices []struct {
		Message Message `json:"message"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
}

// Chat sends the history and the tools and returns the model's turn.
func (c *Client) Chat(ctx context.Context, history []Message, tools []ToolDef) (Message, Usage, error) {
	body, err := json.Marshal(map[string]any{"model": c.Model, "messages": history, "tools": tools})
	if err != nil {
		return Message{}, Usage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.URL, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Message{}, Usage{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hydra-Harness", Harness)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Message{}, Usage{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return Message{}, Usage{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Message{}, Usage{}, fmt.Errorf("serve answered %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	var out chatReply
	if err := json.Unmarshal(raw, &out); err != nil {
		return Message{}, Usage{}, fmt.Errorf("serve reply is not JSON: %w", err)
	}
	if len(out.Choices) == 0 {
		return Message{}, Usage{}, errors.New("serve reply has no choices")
	}
	return out.Choices[0].Message, out.Usage, nil
}
