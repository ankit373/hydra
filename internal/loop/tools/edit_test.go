// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/runlog"
)

// editEnv uses the embedded workspace registry, whose .go check is `gofmt -l`.
func editEnv(t *testing.T) Env {
	t.Helper()
	t.Setenv("HYDRA_HOME", t.TempDir())
	env := testEnv(t)
	env.RunID, env.TaskID = "run-edit-test", "task-edit-test"
	return env
}

const goSrc = "package p\n\nfunc F() int { return 1 }\n"

func editArgs(t *testing.T, path, old, new string) []byte {
	return args(t, "path", path, "old", old, "new", new)
}

func TestEdit_ReplacesUniqueMatch(t *testing.T) {
	env := editEnv(t)
	path := filepath.Join(env.Dir, "p.go")
	writeFile(t, path, goSrc)
	out, err := Edit(env).Call(context.Background(), editArgs(t, "p.go", "return 1", "return 2"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != strings.Replace(goSrc, "return 1", "return 2", 1) {
		t.Errorf("file is %q after %q", got, out)
	}
}

func TestEdit_ZeroOrManyMatches(t *testing.T) {
	env := editEnv(t)
	path := filepath.Join(env.Dir, "notes.txt")
	writeFile(t, path, "a b a")
	for old, n := range map[string]string{"zzz": "0", "a": "2"} {
		_, err := Edit(env).Call(context.Background(), editArgs(t, "notes.txt", old, "c"))
		if err == nil || !strings.Contains(err.Error(), "matches "+n+" times") {
			t.Errorf("old %q: err = %v, want the match count %s", old, err, n)
		}
	}
	if got, _ := os.ReadFile(path); string(got) != "a b a" {
		t.Errorf("a refused edit changed the file to %q", got)
	}
}

func TestEdit_RollsBackOnValidatorFail(t *testing.T) {
	env := editEnv(t)
	path := filepath.Join(env.Dir, "p.go")
	writeFile(t, path, goSrc)
	_, err := Edit(env).Call(context.Background(), editArgs(t, "p.go", "return 1 }", "return 1"))
	if err == nil || !strings.Contains(err.Error(), "edit undone") || !strings.Contains(err.Error(), "expected") {
		t.Errorf("err = %v, want the undo and gofmt's parse error", err)
	}
	if got, _ := os.ReadFile(path); string(got) != goSrc {
		t.Errorf("the broken edit was kept: %q", got)
	}
	if events, _ := runlog.Load(env.RunID); len(events) != 0 {
		t.Errorf("a rolled-back edit was logged: %+v", events)
	}
}

func TestEdit_RefusesOutsideDir(t *testing.T) {
	env := editEnv(t)
	outside := filepath.Join(t.TempDir(), "x.txt")
	writeFile(t, outside, "keep")
	if _, err := Edit(env).Call(context.Background(), editArgs(t, outside, "keep", "gone")); err == nil {
		t.Error("an absolute path outside the task directory was edited")
	}
	if got, _ := os.ReadFile(outside); string(got) != "keep" {
		t.Errorf("file outside the task directory is now %q", got)
	}
}

func TestEdit_RefusesDirectory(t *testing.T) {
	env := editEnv(t)
	if err := os.Mkdir(filepath.Join(env.Dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Edit(env).Call(context.Background(), editArgs(t, "sub", "a", "b")); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("err = %v, want a not a regular file refusal", err)
	}
}

func TestEdit_Logged(t *testing.T) {
	env := editEnv(t)
	writeFile(t, filepath.Join(env.Dir, "p.go"), goSrc)
	if _, err := Edit(env).Call(context.Background(), editArgs(t, "p.go", "return 1", "return 2")); err != nil {
		t.Fatal(err)
	}
	events, err := runlog.Load(env.RunID)
	if err != nil || len(events) != 1 || events[0].Kind != runlog.KindEdit || events[0].TaskID != env.TaskID {
		t.Fatalf("events = %+v, %v; want one edit event in the run", events, err)
	}
	before, after, err := runlog.LoadEdit(env.RunID, events[0].Ref)
	if err != nil || string(before) != goSrc || !strings.Contains(string(after), "return 2") {
		t.Errorf("snapshot before=%q after=%q err=%v", before, after, err)
	}
}
