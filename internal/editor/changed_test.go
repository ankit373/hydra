// SPDX-License-Identifier: MIT

package editor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A change saved while the model was working used to be replaced by an answer
// written from the older content, with status ok (#2342).
func TestEdit_ChangeSavedMidDispatchIsKept(t *testing.T) {
	const original, saved = "line1\nline2\n", "line1\nline2\nmy new line\n"
	for _, tc := range []struct {
		name   string
		before string // empty: the file does not exist yet
		block  string // what the prompt showed the model
	}{
		{"an existing file", original, original},
		{"a file created meanwhile", "", newFileBlock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := editSandbox(t, "unused")
			file := filepath.Join(repo, "a.txt")
			if tc.before != "" {
				writeFileMode(t, file, tc.before, 0o644)
			}
			anthropicReply(t, marked(tc.block, "line1 edited\nline2"), "end_turn", func() {
				_ = os.WriteFile(file, []byte(saved), 0o644)
			})

			res, err := Edit(context.Background(), Request{File: file, Enum: "EXPERT", Prompt: "x"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != "fail" || !strings.HasPrefix(res.Error, "file_changed: ") {
				t.Errorf("result = %+v, want file_changed", res)
			}
			if got := readBack(t, file); got != saved {
				t.Errorf("file = %q, want the saved change kept", got)
			}
		})
	}
}
