// SPDX-License-Identifier: MIT

// Package acp discovers the agents listed under [[acp]] in config.toml, one
// head each, when the command is on PATH.
package acp

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"

	"github.com/ankit373/hydra/internal/capabilities"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/provider"
)

// MetaArgs carries the agent's arguments to the executor, JSON encoded.
const MetaArgs = "acp_args"

func init() { provider.Register(&Provider{}) }

// Provider reads [[acp]] from config.toml.
type Provider struct {
	agents func() []config.ACPAgent // nil reads config.toml; set by tests
}

func (p *Provider) ID() string { return "acp" }

func (p *Provider) Discover(context.Context) ([]provider.Head, error) {
	caps, err := capabilities.Load(capabilities.DefaultOverlayPath())
	if err != nil {
		return nil, err
	}
	list := config.ACPAgents
	if p.agents != nil {
		list = p.agents
	}
	var heads []provider.Head
	seen := map[string]bool{}
	for _, a := range list() {
		id, cmd := strings.TrimSpace(a.ID), strings.TrimSpace(a.Command)
		if id == "" || cmd == "" || seen[id] {
			continue
		}
		path, err := exec.LookPath(cmd)
		if err != nil {
			continue
		}
		seen[id] = true
		args, _ := json.Marshal(a.Args)
		prov := strings.TrimSpace(a.Provider)
		if prov == "" {
			prov = "acp"
		}
		heads = append(heads, provider.Head{
			ID:         id,
			Name:       id + " (ACP)",
			Provider:   prov,
			Source:     "acp",
			Executable: path,
			CapScore:   caps.Score(id),
			AuthReady:  true,
			Meta:       map[string]string{MetaArgs: string(args), "model_source": caps.Source(id)},
		})
	}
	return heads, nil
}
