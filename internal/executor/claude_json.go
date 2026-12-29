// SPDX-License-Identifier: MIT

package executor

import (
	"encoding/json"
	"fmt"
	"strings"
)

// claudeResult is the result message `claude --print --output-format json`
// prints. Fields from SDKResultMessage, ModelUsage and Usage in
// https://code.claude.com/docs/en/agent-sdk/typescript#sdkresultmessage
type claudeResult struct {
	Type         string                      `json:"type"`
	Role         string                      `json:"role"`
	CostUSD      float64                     `json:"cost_usd"`
	Subtype      string                      `json:"subtype"`
	IsError      bool                        `json:"is_error"`
	Result       string                      `json:"result"`
	Errors       []string                    `json:"errors"`
	TotalCostUSD float64                     `json:"total_cost_usd"`
	Usage        claudeUsage                 `json:"usage"`
	ModelUsage   map[string]claudeModelUsage `json:"modelUsage"`
}

type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

type claudeModelUsage struct {
	InputTokens              int `json:"inputTokens"`
	OutputTokens             int `json:"outputTokens"`
	CacheReadInputTokens     int `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int `json:"cacheCreationInputTokens"`
}

// parseClaudeJSON reads the answer, usage and cost out of a result message.
// modelUsage is the whole call, subagents included; usage counts only the
// top-level loop, so it is read only when modelUsage is absent. Anthropic's
// input_tokens leaves out the cached part, which InputTokens here includes
// (https://code.claude.com/docs/en/agent-sdk/cost-tracking).
func parseClaudeJSON(stdout []byte) (cliParsed, error) {
	var r claudeResult
	if err := json.Unmarshal(stdout, &r); err != nil {
		return cliParsed{}, err
	}
	if r.Type == "" && r.Role == "system" {
		// 0.2.66 to 0.2.116 print {role, cost_usd, duration_ms, duration_api_ms,
		// result}, with no type and no token counts.
		return cliParsed{Answer: r.Result, CostUSD: r.CostUSD, NoUsage: true}, nil
	}
	if r.Type != "result" {
		return cliParsed{}, fmt.Errorf("type %q, want a result message", r.Type)
	}
	if r.IsError || r.Subtype != "success" {
		why := strings.Join(r.Errors, "; ")
		if why == "" {
			why = r.Result
		}
		return cliParsed{}, fmt.Errorf("%w: %s: %s", errCLIFailed, r.Subtype, why)
	}

	u := claudeModelUsage{
		InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens,
		CacheReadInputTokens: r.Usage.CacheReadInputTokens, CacheCreationInputTokens: r.Usage.CacheCreationInputTokens,
	}
	if len(r.ModelUsage) > 0 {
		u = claudeModelUsage{}
		for _, m := range r.ModelUsage {
			u.InputTokens += m.InputTokens
			u.OutputTokens += m.OutputTokens
			u.CacheReadInputTokens += m.CacheReadInputTokens
			u.CacheCreationInputTokens += m.CacheCreationInputTokens
		}
	}
	return cliParsed{
		Answer:           r.Result,
		InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
		CostUSD:          r.TotalCostUSD,
	}, nil
}
