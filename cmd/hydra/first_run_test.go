// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/probe"
	"github.com/ankit373/hydra/internal/testutil"
	"github.com/ankit373/hydra/internal/tui"
)

const oneLocalModel = `{"models":[{"name":"qwen3:4b","capabilities":["completion"]}]}`

// mainModel is what `hyctl probe` names as the main model, in --json and on the splash.
func mainModel(t *testing.T) (name string, ids []string) {
	t.Helper()
	out, _, err := run(t, "probe", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Cortex string `json:"cortex"`
		Heads  []struct {
			ID       string `json:"id"`
			IsCortex bool   `json:"is_cortex"`
		} `json:"heads"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	for _, h := range got.Heads {
		if h.IsCortex {
			ids = append(ids, h.ID)
		}
	}
	text, _, err := run(t, "probe")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "main model "+got.Cortex) {
		t.Errorf("the splash and --json name different main models:\n%s", text)
	}
	return got.Cortex, ids
}

// With nothing installed, probe named an agy model as the main one and then
// said nothing could drive it (#2372).
func TestFirstRun_EmptyHomeHasNoMainModel(t *testing.T) {
	testutil.NewSandbox(t)
	if name, ids := mainModel(t); name != "none" || len(ids) != 0 {
		t.Errorf("main model = %q %v on a machine that can run nothing", name, ids)
	}
	m, notes := firstRunModel(probe.Run(context.Background()))
	if _, ok := m.(tui.InstallModel); !ok {
		t.Errorf("init opens %T, want the install guide", m)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "agy") {
		t.Errorf("notes = %q, want the one reason, once", notes)
	}
}

// Pressing Enter through init saved an agy model with only Ollama working.
func TestFirstRun_OnlyALocalServerPicksItsModel(t *testing.T) {
	testutil.NewSandbox(t)
	stubOllama(t, oneLocalModel)
	name, ids := mainModel(t)
	if len(ids) != 1 || ids[0] != "ollama/qwen3:4b" {
		t.Errorf("main model = %q %v, want the local model", name, ids)
	}

	m, _ := firstRunModel(probe.Run(context.Background()))
	if view := m.View().Content; strings.Contains(view, "Claude") {
		t.Errorf("init offers a model that cannot run:\n%s", view)
	}
	for range 7 {
		m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cortex != "ollama/qwen3:4b" {
		t.Errorf("Enter through init saved %q", cfg.Cortex)
	}
}
