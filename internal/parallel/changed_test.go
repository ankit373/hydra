// SPDX-License-Identifier: MIT

package parallel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The same check as `hyctl edit`, on the batch's own write (#2342).
func TestEdit_ChangeSavedMidDispatchIsKept(t *testing.T) {
	const saved = "line1\nline2\nmy new line\n"
	repo := editSandbox(t, "unused")
	file := filepath.Join(repo, "a.txt")
	if err := os.WriteFile(file, []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	anthropicReply(t, marked("line1\nline2\n", "line1 edited\nline2"), "end_turn", func() {
		_ = os.WriteFile(file, []byte(saved), 0o644)
	})

	got := runEdit(t, Task{Label: "x", Enum: "EXPERT", File: file, Prompt: "x"})
	if got.Status != "fail" || !strings.HasPrefix(got.Error, "file_changed: ") {
		t.Errorf("result = %+v, want file_changed", got)
	}
	if raw, _ := os.ReadFile(file); string(raw) != saved {
		t.Errorf("file = %q, want the saved change kept", raw)
	}
}
