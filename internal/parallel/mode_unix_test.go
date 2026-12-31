// SPDX-License-Identifier: MIT

//go:build !windows

package parallel

import (
	"os"
	"path/filepath"
	"testing"
)

// The batch's own write left every file at 0600, so an edited script could no
// longer run (#2346).
func TestEdit_KeepsTheFileMode(t *testing.T) {
	for _, tc := range []struct {
		name         string
		before, want os.FileMode // before 0: a new file
	}{
		{"a script stays executable", 0o755, 0o755},
		{"a private file stays private", 0o600, 0o600},
		{"a new file", 0, 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := "#!/bin/sh\necho old\n"
			if tc.before == 0 {
				current = ""
			}
			repo := editSandbox(t, marked(current, "#!/bin/sh\necho new"))
			file := filepath.Join(repo, "run.txt")
			if tc.before != 0 {
				if err := os.WriteFile(file, []byte(current), tc.before); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(file, tc.before); err != nil {
					t.Fatal(err)
				}
			}
			if got := runEdit(t, Task{Label: "x", Enum: "MODERATE", File: file, Prompt: "x"}); got.Status != "ok" {
				t.Fatalf("result = %+v, want ok", got)
			}
			info, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != tc.want {
				t.Errorf("mode = %v, want %v", info.Mode().Perm(), tc.want)
			}
		})
	}
}
