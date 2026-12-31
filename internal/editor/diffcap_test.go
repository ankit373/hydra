// SPDX-License-Identifier: MIT

package editor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/diff"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/testutil"
)

// A file, a one-line edit of it, and an older version it was mostly rewritten from.
const (
	capOlder    = "old 1\nold 2\nold 3\nold 4\nend\n"
	capOriginal = "new 1\nnew 2\nnew 3\nnew 4\nend\n"
	capEdited   = "new 1\nnew 2, edited\nnew 3\nnew 4\nend\n"
)

func editOneLine(t *testing.T, file string) {
	t.Helper()
	writePolicyApply(t, "      diff_size_cap_pct: 90\n")
	res, err := Edit(context.Background(), Request{File: file, Enum: "MODERATE", Prompt: "edit line 2"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "ok" || res.LinesAdded != 1 || res.LinesRemoved != 1 {
		t.Errorf("result = %+v, want ok with +1/-1", res)
	}
}

// The user's uncommitted changes used to count towards the cap, so a one-line
// edit was refused as "changed 150% of file" (#2343). This git reports them.
func TestEdit_CapIgnoresUncommittedChanges(t *testing.T) {
	repo := editSandbox(t, marked(capOriginal, strings.TrimSuffix(capEdited, "\n")))
	bin := &testutil.Sandbox{BinDir: filepath.SplitList(os.Getenv("PATH"))[0]}
	bin.FakeBinary(t, "git", testutil.EchoScript("4\t5\tnotes.txt"))
	file := filepath.Join(repo, "notes.txt")
	writeFileMode(t, file, capOriginal, 0o644)

	editOneLine(t, file)
}

// Outside git the baseline was the backup from the first edit, so every edit
// since then counted again.
func TestEdit_CapIgnoresEarlierEdits(t *testing.T) {
	repo := editSandbox(t, marked(capOriginal, strings.TrimSuffix(capEdited, "\n")))
	writeWorkspaceYAML(t, repo, "")
	file := filepath.Join(repo, "notes.txt")
	writeFileMode(t, BackupPath(file), capOlder, 0o600)
	writeFileMode(t, file, capOriginal, 0o644)

	editOneLine(t, file)
}

func TestDiffStats(t *testing.T) {
	fp := policy.FilePolicy{DiffSizeCapPct: 50}
	long := func(prefix string) string { return strings.Repeat(prefix+"\n", diff.MaxCounted) }
	for _, tc := range []struct {
		name, before, after string
		existed             bool
		added, removed      int
		why                 string
	}{
		{"grows", "a\nb\nc\n", "a\nb\nc\nd\n", true, 1, 0, ""},
		{"shrinks", "a\nb\nc\nd\ne\n", "a\nb\nc\n", true, 0, 2, ""},
		{"over the cap", "a\nb\nc\n", "x\ny\nz\n", true, 3, 3, "diff_size_cap_exceeded: changed 150% of file (cap 50%)"},
		{"a new file has no cap", "", "a\nb\n", false, 2, 0, ""},
		{"too many to count", long("a"), long("b"), true, diff.MaxCounted, diff.MaxCounted,
			"diff_size_cap_exceeded: more than 16384 lines changed, too many to measure against the cap of 50%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			added, removed, why := DiffStats(fp, tc.before, tc.after, tc.existed)
			if added != tc.added || removed != tc.removed || why != tc.why {
				t.Errorf("DiffStats = +%d/-%d %q, want +%d/-%d %q", added, removed, why, tc.added, tc.removed, tc.why)
			}
		})
	}
}
