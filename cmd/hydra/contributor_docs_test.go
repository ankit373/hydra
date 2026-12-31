// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const maxClaudeLines = 300

// CLAUDE.md grew to 28,000 words and nearly half the open PRs edited it, so
// detail goes in docs/dev, one file per topic (#2376).
func TestContributorDocs_ClaudeMDStaysAMap(t *testing.T) {
	if n := strings.Count(repoFile(t, "CLAUDE.md"), "\n"); n > maxClaudeLines {
		t.Errorf("CLAUDE.md is %d lines, limit %d: move the detail to docs/dev and link it", n, maxClaudeLines)
	}
}

var mdLink = regexp.MustCompile(`\]\(([^)#\s]+)(?:#[^)]*)?\)`)

// Every file these pages link to exists, and every docs/dev page is reachable from CLAUDE.md.
func TestContributorDocs_LinksResolve(t *testing.T) {
	root := filepath.Join("..", "..")
	dev, err := filepath.Glob(filepath.Join(root, "docs", "dev", "*.md"))
	if err != nil || len(dev) == 0 {
		t.Fatalf("no docs/dev pages (%v)", err)
	}
	claude := repoFile(t, "CLAUDE.md")
	for _, p := range dev {
		if !strings.Contains(claude, "(docs/dev/"+filepath.Base(p)+")") {
			t.Errorf("CLAUDE.md does not link docs/dev/%s", filepath.Base(p))
		}
	}
	pages := dev
	for _, name := range []string{"CLAUDE.md", "AGENTS.md", "CONTRIBUTING.md"} {
		pages = append(pages, filepath.Join(root, name))
	}
	for _, page := range pages {
		body, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range mdLink.FindAllStringSubmatch(string(body), -1) {
			if strings.Contains(m[1], ":") {
				continue // a URL
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(page), filepath.FromSlash(m[1]))); err != nil {
				t.Errorf("%s links %s, which does not exist", page, m[1])
			}
		}
	}
}

// Settings live in ~/.hydra. Two places here still said ~/.config/hydra.
func TestContributorDocs_NameTheRealConfigDir(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "docs", "dev", "*.md"))
	for _, name := range []string{"CLAUDE.md", "AGENTS.md", "CONTRIBUTING.md", "README.md"} {
		files = append(files, filepath.Join("..", "..", name))
	}
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), ".config/hydra") {
			t.Errorf("%s names ~/.config/hydra; config.Dir is ~/.hydra", f)
		}
	}
}
