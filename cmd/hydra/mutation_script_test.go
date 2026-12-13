// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// scripts/mutation.sh --diff picks what the PR mutation job runs on. Test-only, non-Go and
// cmd/hydra changes pick nothing, and a nested dir folds into its parent.
func TestMutationScript_DiffPicksChangedPackages(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git is needed to build the fixture repo")
	}
	script, err := filepath.Abs("../../scripts/mutation.sh")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}
	edits := 0
	write := func(path string) {
		t.Helper()
		edits++
		full := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(fmt.Sprintf("package x // %d\n", edits)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	run("git", "init", "-q", "-b", "main")
	for _, f := range []string{"internal/a/a.go", "internal/a/a_test.go", "internal/b/b.go", "internal/b/sub/s.go", "cmd/c/c.go", "internal/gone/g.go"} {
		write(f)
	}
	run("git", "add", ".")
	run("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "base")

	list := func() string {
		t.Helper()
		return strings.TrimSpace(run("bash", script, "--diff", "main", "--list"))
	}

	write("internal/a/a_test.go")
	write("README.md")
	write("cmd/hydra/main.go") // skipped until #2154
	if got := list(); !strings.HasPrefix(got, "mutation.sh: no Go code") {
		t.Fatalf("test-only and cmd/hydra changes picked %q", got)
	}
	if got := strings.TrimSpace(run("bash", script, "--list", "./cmd/hydra")); got != "./cmd/hydra" {
		t.Fatalf("named explicitly, cmd/hydra should still run; got %q", got)
	}

	write("internal/b/b.go")
	write("internal/b/sub/s.go")
	write("cmd/c/new.go") // untracked counts, as it does for gremlins --diff
	write("internal/a/testdata/x.go")
	if err := os.RemoveAll(filepath.Join(repo, "internal/gone")); err != nil {
		t.Fatal(err)
	}
	if got, want := list(), "./cmd/c\n./internal/b"; got != want {
		t.Fatalf("picked\n%s\nwant\n%s", got, want)
	}
}

// --all is the weekly shard list: every top-level dir under internal/ and cmd/ but cmd/hydra (#2154).
func TestMutationScript_AllSkipsCmdHydra(t *testing.T) {
	script, err := filepath.Abs("../../scripts/mutation.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, "--all", "--list")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("mutation.sh --all --list: %v", err)
	}
	dirs := strings.Fields(string(out))
	if slices.Contains(dirs, "./cmd/hydra") {
		t.Error("--all includes ./cmd/hydra")
	}
	for _, want := range []string{"./cmd/hyverify", "./internal/stats", "./internal/bench"} {
		if !slices.Contains(dirs, want) {
			t.Errorf("--all is missing %s", want)
		}
	}
	if slices.Contains(dirs, "./internal/bench/replay") {
		t.Error("--all should list top-level dirs only")
	}
}
