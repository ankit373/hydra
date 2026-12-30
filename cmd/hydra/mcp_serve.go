// SPDX-License-Identifier: MIT

package main

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/ankit373/hydra/internal/build"
	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/mcpserve"
	"github.com/ankit373/hydra/internal/runid"
)

func cmdMCPServe() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Serve hydra's checks to any MCP harness over stdio, as the hydra_check tool",
		Long: "Serve hydra's checks to any MCP harness over stdio, as the hydra_check tool.\n\n" +
			"A harness starts this as a subprocess and asks it whether an answer passes a named\n" +
			"check, for example ground against a source. No model is called. Only ground,\n" +
			"match:pattern= and sum: are taken. Each call is its own run with a check span.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s := &mcpserve.Server{Check: mcpCheck, Version: build.Version}
			return s.Serve(cmd.Context(), cmd.InOrStdin(), stdout)
		},
	}
}

func mcpCheck(ctx context.Context, c mcpserve.Call) (checks.Verdict, error) {
	return runNamedCheck(ctx, namedCheck{Spec: c.Check, Answer: c.Answer, Source: c.Source, RunID: runid.New(),
		Model: c.Model, Kind: c.Kind, Harness: c.Harness})
}
