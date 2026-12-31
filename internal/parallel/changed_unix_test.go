// SPDX-License-Identifier: MIT

//go:build !windows

package parallel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEdit_UnreadableFileIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		return // root reads it anyway
	}
	repo := editSandbox(t, marked("private\n", "replacement"))
	file := filepath.Join(repo, "a.txt")
	if err := os.WriteFile(file, []byte("private\n"), 0o200); err != nil {
		t.Fatal(err)
	}

	got := runEdit(t, Task{Label: "x", Enum: "MODERATE", File: file, Prompt: "x"})
	if got.Status != "fail" || !strings.HasPrefix(got.Error, "read_failed: ") {
		t.Errorf("result = %+v, want read_failed", got)
	}
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(file); string(raw) != "private\n" {
		t.Errorf("file = %q, want it untouched", raw)
	}
}

// lockingValidator fails every file after making it and its folder read-only,
// so nothing can put the file back.
func lockingValidator(t *testing.T, repo string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "lock.sh")
	body := "#!/bin/sh\n/bin/chmod 444 \"$1\"\n/bin/chmod 555 \"${1%/*}\"\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(repo, 0o755) })
	return script + " {file}"
}

func TestEdit_FailedRollbackIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		return // root can put it back
	}
	original := "package main\n"
	repo := editSandbox(t, marked(original, "rejected"))
	writeWorkspaceYAML(t, repo, lockingValidator(t, repo))
	file := filepath.Join(repo, "a.go")
	if err := os.WriteFile(file, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	got := runEdit(t, Task{Label: "x", Enum: "MODERATE", File: file, Prompt: "x"})
	if got.RolledBack || !strings.Contains(got.Error, "rollback_failed") {
		t.Errorf("result = %+v, want the failed rollback reported", got)
	}
	if raw, _ := os.ReadFile(file + ".hydra-bak"); string(raw) != original {
		t.Errorf("backup = %q, want the original: it is the only copy left", raw)
	}
}
