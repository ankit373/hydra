// SPDX-License-Identifier: MIT

//go:build !windows

// The validator is a shell script.

package editor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A change saved while the validator runs is not the edit's to undo (#2415).
func TestEdit_UndoKeepsAChangeSavedDuringValidation(t *testing.T) {
	original := "package main\n"
	repo := editSandbox(t, marked(original, "rejected"))
	script := filepath.Join(t.TempDir(), "save.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'my new line' > \"$1\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceYAML(t, repo, script+" {file}")
	file := filepath.Join(repo, "a.go")
	writeFileMode(t, file, original, 0o644)

	res, err := Edit(context.Background(), Request{File: file, Enum: "MODERATE", Prompt: "x", Validate: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, file); got != "my new line\n" {
		t.Errorf("file = %q, want the saved change kept", got)
	}
	if res.RolledBack || !strings.Contains(res.Error, "rollback_failed") {
		t.Errorf("result = %+v, want the edit reported as not undone", res)
	}
	if got := readBack(t, BackupPath(file)); got != original {
		t.Errorf("backup = %q, want the original kept", got)
	}
}
