// SPDX-License-Identifier: MIT

//go:build !windows

// The check is a shell script.

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The model must not be told an edit was undone when the file still holds it (#2415).
func TestEdit_FailedUndoIsReported(t *testing.T) {
	env := editEnv(t)
	script := filepath.Join(t.TempDir(), "save.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '// saved' >> \"$1\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(os.Getenv("HYDRA_HOME"), "registry")
	if err := os.MkdirAll(registry, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(registry, "workspace.yaml"), "version: \"1.0\"\nworkspaces:\n  test:\n    root: "+env.Dir+
		"\n    git: \"false\"\n    allowed_globs: [\"**\"]\nvalidators:\n  go: \""+script+" {file}\"\n")
	path := filepath.Join(env.Dir, "p.go")
	writeFile(t, path, goSrc)

	_, err := Edit(env).Call(context.Background(), editArgs(t, "p.go", "return 1", "return 2"))
	if err == nil || strings.Contains(err.Error(), "edit undone") || !strings.Contains(err.Error(), "NOT undone") {
		t.Errorf("err = %v, want the failed undo reported", err)
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "// saved") {
		t.Errorf("file = %q, want the saved change kept", got)
	}
}
