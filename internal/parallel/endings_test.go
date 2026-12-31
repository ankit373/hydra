// SPDX-License-Identifier: MIT

package parallel

import (
	"os"
	"path/filepath"
	"testing"
)

// The batch keeps line endings and the last newline as `hyctl edit` does (#2414).
func TestEdit_KeepsLineEndings(t *testing.T) {
	for _, tc := range []struct{ name, before, answer, want string }{
		{"CRLF", "a\r\nb\r\nc\r\n", "a\nB\nc", "a\r\nB\r\nc\r\n"},
		{"no last newline", "a\nb", "a\nB", "a\nB"},
		{"mixed", "a\r\nb\nc\r\nd\n", "a\nb\nnew\nd", "a\r\nb\nnew\nd\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := editSandbox(t, "unused")
			anthropicReply(t, marked(tc.before, tc.answer), "end_turn")
			file := filepath.Join(repo, "a.txt")
			if err := os.WriteFile(file, []byte(tc.before), 0o644); err != nil {
				t.Fatal(err)
			}
			got := runEdit(t, Task{Label: "x", Enum: "EXPERT", File: file, Prompt: "x"})
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "ok" || string(raw) != tc.want {
				t.Errorf("file = %q, want %q (%+v)", raw, tc.want, got)
			}
		})
	}
}
