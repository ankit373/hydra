// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const maxTrackedBytes = 1 << 20

// largeTracked lists the files allowed over maxTrackedBytes. Only data that a
// test or a published number is read from belongs here.
var largeTracked = map[string]bool{
	"bench/splits/clinc150.tsv": true,
}

// A 12.7 MB build of ci/benchdiff was committed once, and git keeps it in every
// clone for good (#2375).
func TestTrackedFiles_NoneOverOneMegabyte(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, ".git")); os.IsNotExist(err) {
		return // a source archive: nothing is tracked
	}
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	files := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	if len(files) < 100 {
		t.Fatalf("git ls-files listed %d files, so this checks nothing", len(files))
	}
	for _, f := range files {
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			continue // deleted in the working tree, not committed yet
		}
		if info.Size() > maxTrackedBytes && !largeTracked[f] {
			t.Errorf("%s is %d bytes and tracked, limit %d: delete it, or add it to largeTracked with a reason",
				f, info.Size(), maxTrackedBytes)
		}
	}
}
