// SPDX-License-Identifier: MIT

//go:build !windows

// The validator is a shell script.

package parallel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The same rule as `hyctl edit`: a change saved while the validator runs stays (#2415).
func TestEdit_UndoKeepsAChangeSavedDuringValidation(t *testing.T) {
	repo := editSandbox(t, "unused")
	anthropicReply(t, marked("package main\n", "rejected"), "end_turn")
	script := filepath.Join(t.TempDir(), "save.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'my new line' > \"$1\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceYAML(t, repo, script+" {file}")
	file := filepath.Join(repo, "a.go")
	if err := os.WriteFile(file, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := runEdit(t, Task{Label: "x", Enum: "EXPERT", File: file, Prompt: "x"})
	if raw, _ := os.ReadFile(file); string(raw) != "my new line\n" {
		t.Errorf("file = %q, want the saved change kept", raw)
	}
	if got.RolledBack || !strings.Contains(got.Error, "rollback_failed") {
		t.Errorf("result = %+v, want the edit reported as not undone", got)
	}
}
