// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/acp"
	acpprov "github.com/ankit373/hydra/internal/provider/acp"
)

// ACPExecutor runs one ACP session per request against an [[acp]] agent and
// returns its final text. The ledger policy answers its permission requests.
type ACPExecutor struct{}

func (e *ACPExecutor) Execute(ctx context.Context, req Request) (*Response, error) {
	h := req.Head
	var args []string
	if raw := h.Meta[acpprov.MetaArgs]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return nil, fmt.Errorf("acp exec %s: args: %w", h.ID, err)
		}
	}
	env, closeGate, err := gateIfLocalOnly(ctx, h, headEnv(h))
	if err != nil {
		return nil, err
	}
	defer closeGate()

	prompt := req.Prompt
	if req.System != "" {
		prompt = req.System + "\n\n" + prompt
	}
	start := time.Now()
	events := newACPEvents()
	res, err := acp.Run(ctx, acp.Config{Command: h.Executable, Args: args, Env: env}, "", prompt,
		acp.Handler{OnUpdate: events.OnUpdate, OnPermission: ledgerPermission(h, req.Prompt)})
	if err != nil {
		return nil, &CLIError{Head: h.ID, Err: err, Stderr: res.Stderr}
	}
	answer := strings.TrimSpace(res.Text)
	return &Response{
		Output:          answer,
		Model:           h.ID,
		InputTokens:     EstimateTokens(prompt),
		OutputTokens:    EstimateTokens(answer),
		TokensEstimated: true,
		Duration:        measured(time.Since(start)),
		Truncated:       res.Truncated,
		FinishReason:    res.StopReason,
		AgentEvents:     events.Events(),
	}, nil
}
