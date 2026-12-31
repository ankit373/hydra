// SPDX-License-Identifier: MIT

package acp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/testutil"
)

func TestDiscover_ACPFromConfig(t *testing.T) {
	testutil.NewSandbox(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := `[[acp]]
id = "fake-agent"
command = "` + filepath.ToSlash(self) + `"
args = ["--acp"]
provider = "anthropic"

[[acp]]
id = "missing"
command = "hydra-acp-command-that-is-not-installed"
`
	if err := os.MkdirAll(filepath.Dir(config.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.Path(), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	heads, err := (&Provider{}).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 1 {
		t.Fatalf("heads = %+v, want only the agent whose command is on PATH", heads)
	}
	h := heads[0]
	if h.ID != "fake-agent" || h.Source != "acp" || h.Provider != "anthropic" ||
		filepath.ToSlash(h.Executable) != filepath.ToSlash(self) {
		t.Errorf("head = %+v", h)
	}
	if h.Meta[MetaArgs] != `["--acp"]` {
		t.Errorf("args = %q, want the configured args", h.Meta[MetaArgs])
	}
}

func TestDiscover_ACPSkipsIncompleteAndDuplicateEntries(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{agents: func() []config.ACPAgent {
		return []config.ACPAgent{
			{ID: "", Command: self},
			{ID: "no-command"},
			{ID: "a", Command: self},
			{ID: "a", Command: self, Args: []string{"second"}},
		}
	}}
	heads, err := p.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(heads) != 1 || heads[0].ID != "a" || heads[0].Meta[MetaArgs] != "null" || heads[0].Provider != "acp" {
		t.Errorf("heads = %+v, want one head a with the first entry's args and provider acp", heads)
	}
}

func TestDiscover_NoConfigIsNoHeads(t *testing.T) {
	testutil.NewSandbox(t)
	heads, err := (&Provider{}).Discover(context.Background())
	if err != nil || len(heads) != 0 {
		t.Errorf("heads = %+v, err = %v; want none", heads, err)
	}
}
