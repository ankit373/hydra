// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/util"
)

type readTool struct{ env Env }

// Read is a file inside the task directory, fenced as untrusted. os.Root
// refuses a path, or a symlink, that resolves outside it.
func Read(env Env) loop.Tool { return readTool{env} }

func (readTool) Def() loop.ToolDef {
	return def("read", "Read a file by its path relative to the task directory. Long files come back with the middle cut.",
		`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)
}

func (t readTool) Call(_ context.Context, args json.RawMessage) (string, error) {
	var a struct{ Path string }
	if err := json.Unmarshal(args, &a); err != nil || a.Path == "" {
		return "", errors.New(`read needs {"path": "..."}`)
	}
	root, err := os.OpenRoot(t.env.Dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	// Stat before Open: opening a FIFO blocks until a writer shows up.
	if info, err := root.Stat(a.Path); err != nil {
		return "", fmt.Errorf("cannot read %q in the task directory: %w", a.Path, err)
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", a.Path)
	}
	scope, _, err := t.env.scope()
	if err != nil {
		return "", err
	}
	if err := scope.CheckRead(a.Path); err != nil {
		return "", err
	}
	f, err := root.Open(a.Path)
	if err != nil {
		return "", fmt.Errorf("cannot read %q in the task directory: %w", a.Path, err)
	}
	defer f.Close()
	limit := t.env.cap()
	if info, err := f.Stat(); err == nil && info.Size() > int64(limit) {
		// Read the two ends only, so a large file costs the cap, not its size.
		head, tail := make([]byte, limit/2), make([]byte, limit-limit/2)
		if _, err := f.ReadAt(head, 0); err != nil {
			return "", err
		}
		if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil {
			return "", err
		}
		return util.WrapUntrusted("file "+a.Path, joinCut(head, tail, int(info.Size())-limit)), nil
	}
	out := newClip(limit)
	if _, err := io.Copy(out, f); err != nil {
		return "", err
	}
	return util.WrapUntrusted("file "+a.Path, out.String()), nil
}
