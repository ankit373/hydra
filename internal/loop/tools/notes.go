// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/store"
	"github.com/ankit373/hydra/internal/util"
)

// NotesCap bounds the notes, so they stay a plan and not a second history.
const NotesCap = 2 << 10

type notesTool struct {
	path string
	mu   sync.Mutex
	text string
}

// Notes is text the model keeps across steps: each call replaces it, the loop
// shows it with the system turn every step, and it is saved beside the run.
func Notes(env Env) loop.Tool {
	return &notesTool{path: NotesPath(runid.ResolveRun(env.RunID))}
}

// NotesPath is where a run's notes are saved.
func NotesPath(runID string) string { return filepath.Join(runlog.Dir(), runID+".notes.md") }

func (*notesTool) Def() loop.ToolDef {
	return def("notes", fmt.Sprintf("Replace your notes: the plan, what is done, what is next. "+
		"They are shown to you on every step. At most %d bytes.", NotesCap),
		`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)
}

func (n *notesTool) Call(_ context.Context, args json.RawMessage) (string, error) {
	var a struct{ Text string }
	if err := json.Unmarshal(args, &a); err != nil {
		return "", errors.New(`notes needs {"text": "..."}`)
	}
	if len(a.Text) > NotesCap {
		return "", fmt.Errorf("notes are %d bytes, over the %d byte cap; shorten them", len(a.Text), NotesCap)
	}
	if err := os.MkdirAll(filepath.Dir(n.path), 0o700); err != nil {
		return "", err
	}
	if err := store.WriteThrough(n.path, []byte(a.Text)); err != nil {
		return "", err
	}
	n.mu.Lock()
	n.text = a.Text
	n.mu.Unlock()
	return "notes saved", nil
}

func (n *notesTool) Pinned() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.text == "" {
		return ""
	}
	// Fenced: notes can carry text the model copied from a file it read.
	return "Your notes so far:\n" + util.WrapUntrusted("notes", n.text)
}
