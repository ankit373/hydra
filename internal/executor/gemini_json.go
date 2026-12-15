// SPDX-License-Identifier: MIT

package executor

import (
	"encoding/json"
	"errors"
	"fmt"
)

// geminiResult is what `gemini --output-format json` prints. Shapes from
// JsonOutput and SessionMetrics in google-gemini/gemini-cli v0.73.0
// (packages/core/src/output/types.ts, packages/core/src/telemetry/uiTelemetry.ts);
// docs/cli/headless.md names the top-level fields only.
type geminiResult struct {
	Response *string      `json:"response"`
	Stats    *geminiStats `json:"stats"`
	Error    *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type geminiStats struct {
	Models map[string]struct {
		Tokens geminiTokens `json:"tokens"`
	} `json:"models"`
}

// geminiTokens sums the API's usageMetadata per model: prompt includes the
// cached part, and the total is prompt + candidates + tool + thoughts
// (GenerateContentResponseUsageMetadata in googleapis/go-genai types.go).
type geminiTokens struct {
	Prompt     int `json:"prompt"`
	Candidates int `json:"candidates"`
	Cached     int `json:"cached"`
	Thoughts   int `json:"thoughts"`
	Tool       int `json:"tool"`
}

// parseGeminiJSON reads the answer and usage summed over every model the run
// called. Tool results fed back count as input, thoughts as output. Gemini
// reports no cost, so the cost comes from the price table.
func parseGeminiJSON(stdout []byte) (cliParsed, error) {
	var r geminiResult
	if err := json.Unmarshal(stdout, &r); err != nil {
		return cliParsed{}, err
	}
	if r.Error != nil {
		return cliParsed{}, fmt.Errorf("%w: %s: %s", errCLIFailed, r.Error.Type, r.Error.Message)
	}
	if r.Response == nil || r.Stats == nil || len(r.Stats.Models) == 0 {
		return cliParsed{}, errors.New("no response or no per-model stats")
	}

	var p cliParsed
	p.Answer = *r.Response
	for _, m := range r.Stats.Models {
		t := m.Tokens
		p.InputTokens += t.Prompt + t.Tool
		p.CacheReadTokens += t.Cached
		p.OutputTokens += t.Candidates + t.Thoughts
	}
	return p, nil
}
