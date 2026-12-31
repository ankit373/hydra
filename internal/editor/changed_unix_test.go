// SPDX-License-Identifier: MIT

//go:build !windows

package editor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An unreadable file used to count as a missing one, so the edit replaced it.
func TestEdit_UnreadableFileIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		return // root reads it anyway
	}
	repo := editSandbox(t, marked(newFileBlock, "replacement"))
	file := filepath.Join(repo, "a.txt")
	writeFileMode(t, file, "private\n", 0o200)

	res, err := Edit(context.Background(), Request{File: file, Enum: "MODERATE", Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "fail" || !strings.HasPrefix(res.Error, "read_failed: ") {
		t.Errorf("result = %+v, want read_failed", res)
	}
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, file); got != "private\n" {
		t.Errorf("file = %q, want it untouched", got)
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
	writeFileMode(t, file, original, 0o644)

	res, err := Edit(context.Background(), Request{File: file, Enum: "MODERATE", Prompt: "x", Validate: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.RolledBack || !strings.Contains(res.Error, "rollback_failed") {
		t.Errorf("result = %+v, want the failed rollback reported", res)
	}
	if got := readBack(t, BackupPath(file)); got != original {
		t.Errorf("backup = %q, want the original: it is the only copy left", got)
	}
}

// The write replaces a read-only file by renaming over it, so the rollback has
// to do the same. Writing in place failed, and was reported as a rollback.
func TestRollback_RestoresAReadOnlyFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.txt")
	writeFileMode(t, file, "rejected\n", 0o444)
	if err := Rollback(file, "original\n", "rejected\n", true); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, file); got != "original\n" {
		t.Errorf("file = %q, want the original", got)
	}
}
