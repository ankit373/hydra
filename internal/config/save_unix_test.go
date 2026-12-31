// SPDX-License-Identifier: MIT

//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A config kept in a dotfiles repo and linked into place was swapped for a
// plain file, and the repo's copy stopped changing (#2360). Unix only: making a
// symlink on Windows needs a privilege CI does not have.
func TestSaveWritesThroughASymlink(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(home, dots string) (target string)
		new  bool // the target does not exist yet
	}{
		{name: "absolute", link: func(_, dots string) string { return filepath.Join(dots, "hydra.toml") }},
		{name: "relative", link: func(_, _ string) string { return "../dots/hydra.toml" }},
		{name: "a link to a link", link: func(home, _ string) string {
			_ = os.Symlink("../dots/hydra.toml", filepath.Join(home, "second"))
			return "second"
		}},
		{name: "target not there yet", link: func(_, _ string) string { return "../dots/hydra.toml" }, new: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home, dots := filepath.Join(root, "home"), filepath.Join(root, "dots")
			for _, dir := range []string{home, dots} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HYDRA_HOME", home)
			linked, link := filepath.Join(dots, "hydra.toml"), filepath.Join(home, "config.toml")
			if !tc.new {
				if err := os.WriteFile(linked, []byte("cortex = \"old\"\nmine = 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			target := tc.link(home, dots)
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}

			if err := Save(&Config{Cortex: "new"}); err != nil {
				t.Fatal(err)
			}
			if got, err := os.Readlink(link); err != nil || got != target {
				t.Errorf("config.toml now links to %q (err=%v), want it left at %q", got, err, target)
			}
			body, err := os.ReadFile(linked)
			if err != nil || !strings.Contains(string(body), `cortex = "new"`) {
				t.Errorf("the linked file holds %q, err=%v", body, err)
			}
			if !tc.new && !strings.Contains(string(body), "mine = 1") {
				t.Errorf("an unknown key was lost through the link:\n%s", body)
			}
			if left, _ := filepath.Glob(filepath.Join(root, "*", ".config-*")); len(left) > 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}
