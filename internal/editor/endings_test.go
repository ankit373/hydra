// SPDX-License-Identifier: MIT

package editor

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// An edit used to write every line with LF and add a last newline (#2414).
func TestEdit_KeepsLineEndings(t *testing.T) {
	for _, tc := range []struct{ name, before, answer, want string }{
		{"CRLF", "a\r\nb\r\nc\r\n", "a\nB\nc", "a\r\nB\r\nc\r\n"},
		{"CRLF, answered in CRLF", "a\r\nb\r\n", "a\r\nB\r", "a\r\nB\r\n"},
		{"no last newline", "a\nb", "a\nB", "a\nB"},
		{"mixed", "a\r\nb\nc\r\nd\n", "a\nb\nnew\nd", "a\r\nb\nnew\nd\n"},
		{"LF", "a\nb\n", "a\nB", "a\nB\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := editSandbox(t, "unused")
			anthropicReply(t, marked(tc.before, tc.answer), "end_turn")
			file := filepath.Join(repo, "a.txt")
			writeFileMode(t, file, tc.before, 0o644)
			res, err := Edit(context.Background(), Request{File: file, Enum: "EXPERT", Prompt: "x"})
			if err != nil {
				t.Fatal(err)
			}
			if got := readBack(t, file); res.Status != "ok" || got != tc.want {
				t.Errorf("file = %q, want %q (%+v)", got, tc.want, res)
			}
		})
	}
}

func TestKeepEndings(t *testing.T) {
	for _, tc := range []struct{ name, before, answer, want string }{
		{"a new file", "", "a\nb", "a\nb\n"},
		{"a blank last line", "a\r\n", "a\n", "a\r\n\r\n"},
		{"one line with no ending", "a", "b\nc", "b\nc"},
		{"mixed, new first line", "a\r\nb\n", "new\na\nb", "new\r\na\r\nb\n"},
		{"mixed, new line follows the one above", "a\nb\r\nc\n", "a\nb\nnew\nc", "a\nb\r\nnew\r\nc\n"},
		{"mixed, no last newline", "a\r\nb\nc", "a\nb\nc\nd", "a\r\nb\nc\nd"},
	} {
		if got, err := KeepEndings(tc.before, tc.answer); err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

// Past the size the lines can be matched in, a mixed file is refused, not guessed at.
func TestKeepEndings_RefusesWhatItCannotMatch(t *testing.T) {
	var before, answer strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&before, "old %d\n", i)
		fmt.Fprintf(&answer, "new %d\n", i)
	}
	if _, err := KeepEndings("x\r\n"+before.String(), answer.String()); err == nil ||
		!strings.HasPrefix(err.Error(), "mixed_line_endings: ") {
		t.Errorf("err = %v, want mixed_line_endings", err)
	}
}
