// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ankit373/hydra/internal/editor"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/workspace"
)

type editTool struct{ env Env }

// Edit replaces one exact match of old text in a file inside the task
// directory, then runs the check `hyctl edit` would and rolls back if it fails.
func Edit(env Env) loop.Tool { return editTool{env} }

func (editTool) Def() loop.ToolDef {
	return def("edit", "Replace old with new in a file, by its path relative to the task directory. "+
		"old must match exactly once. A failed syntax check undoes the edit and returns its output.",
		`{"type":"object","properties":{"path":{"type":"string"},"old":{"type":"string"},"new":{"type":"string"}},`+
			`"required":["path","old","new"]}`)
}

func (t editTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	var a struct{ Path, Old, New string }
	if err := json.Unmarshal(args, &a); err != nil || a.Path == "" || a.Old == "" {
		return "", errors.New(`edit needs {"path": "...", "old": "...", "new": "..."} with old not empty`)
	}
	root, err := os.OpenRoot(t.env.Dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	// Through the root first, so a path or symlink leading outside is refused before anything is written.
	// Stat before reading: opening a FIFO blocks until a writer shows up.
	if info, err := root.Stat(a.Path); err != nil {
		return "", fmt.Errorf("cannot read %q in the task directory: %w", a.Path, err)
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", a.Path)
	}
	scope, reg, err := t.env.scope()
	if err != nil {
		return "", err
	}
	if err := scope.CheckEdit(a.Path); err != nil {
		return "", err
	}
	before, err := root.ReadFile(a.Path)
	if err != nil {
		return "", fmt.Errorf("cannot read %q in the task directory: %w", a.Path, err)
	}
	file := editor.ResolveLink(filepath.Join(t.env.Dir, a.Path))
	if n := strings.Count(string(before), a.Old); n != 1 {
		return "", fmt.Errorf("old text matches %d times in %s; it must match exactly once", n, a.Path)
	}
	if err := t.env.ask("edit", file, ledger.Write, map[string]any{"file": file, "old": a.Old, "new": a.New}); err != nil {
		return "", err
	}
	after := strings.Replace(string(before), a.Old, a.New, 1)
	if err := editor.AtomicWrite(file, after); err != nil {
		return "", err
	}
	if vtmpl := editor.ValidatorFor(reg, file, workspace.GitRoot(file)); vtmpl != "" {
		out, rc, verr := editor.RunValidator(ctx, vtmpl, file, reg.ValidatorEnv())
		if verr != nil || rc != 0 {
			undone := "edit undone"
			if err := editor.Rollback(file, string(before), after, true); err != nil {
				undone = fmt.Sprintf("edit NOT undone (%v)", err)
			}
			c := newClip(t.env.cap())
			_, _ = c.Write([]byte(out))
			if verr != nil {
				return "", fmt.Errorf("%s, the check could not run: %w\n%s", undone, verr, c)
			}
			return "", fmt.Errorf("%s, the check failed (exit %d):\n%s", undone, rc, c)
		}
	}
	added, removed := strings.Count(a.New, "\n")+1, strings.Count(a.Old, "\n")+1
	runlog.LogEdit(runid.ResolveRun(t.env.RunID), runid.ResolveTask(t.env.TaskID), file,
		before, []byte(after), added, removed)
	return fmt.Sprintf("edited %s (+%d/-%d lines)", a.Path, added, removed), nil
}
