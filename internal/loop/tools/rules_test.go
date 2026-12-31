// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/loop"
)

const canary = "canary-value"

// denyEnv is a task directory with a secret file, a folder of them and one plain file.
func denyEnv(t *testing.T) Env {
	t.Helper()
	env := editEnv(t)
	env.Cap = 4096
	if err := os.Mkdir(filepath.Join(env.Dir, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(env.Dir, ".env"), "KEY="+canary)
	writeFile(t, filepath.Join(env.Dir, "secrets", "db.txt"), canary)
	writeFile(t, filepath.Join(env.Dir, "notes.txt"), "see "+canary+" in the vault")
	return env
}

func call(t *testing.T, tool loop.Tool, kv ...string) (string, error) {
	t.Helper()
	return tool.Call(context.Background(), args(t, kv...))
}

func TestTools_ApplyWorkspaceDenyRules(t *testing.T) {
	env := denyEnv(t)
	paths := map[string]string{".env": "**/.env*", "secrets/db.txt": "**/secrets/**", "secrets/../.env": "**/.env*"}
	if err := os.Symlink(".env", filepath.Join(env.Dir, "plain.txt")); err == nil {
		paths["plain.txt"] = "**/.env*"
	}
	if _, err := os.Stat(filepath.Join(env.Dir, ".ENV")); err == nil {
		paths[".ENV"] = "**/.env*"
	}
	for path, rule := range paths {
		for name, try := range map[string]func() (string, error){
			"read": func() (string, error) { return call(t, Read(env), "path", path) },
			"edit": func() (string, error) { return call(t, Edit(env), "path", path, "old", canary, "new", "x") },
		} {
			out, err := try()
			if err == nil || !strings.Contains(err.Error(), rule) {
				t.Errorf("%s %s: %v, want a refusal that names %s", name, path, err, rule)
			}
			if strings.Contains(out+fmt.Sprint(err), canary) {
				t.Errorf("%s %s: the refusal carries the file's content", name, path)
			}
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(env.Dir, ".env")); string(raw) != "KEY="+canary {
		t.Errorf(".env is now %q", raw)
	}
}

func TestListAndSearch_LeaveOutDeniedFiles(t *testing.T) {
	env := denyEnv(t)
	const note = "[2 file(s) not shown: denied by the workspace rules]"
	out, err := call(t, List(env))
	if err != nil || !strings.HasPrefix(out, "notes.txt\n") || !strings.HasSuffix(out, note) || strings.Contains(out, ".env") {
		t.Errorf("list = %q, %v, want notes.txt alone and the count", out, err)
	}
	out, err = call(t, Search(env), "text", canary)
	if err != nil || !strings.Contains(out, "notes.txt:1:") || !strings.HasSuffix(out, note) || strings.Contains(out, "KEY=") || strings.Contains(out, "db.txt") {
		t.Errorf("search = %q, %v, want the match in notes.txt alone and the count", out, err)
	}
	if out, err = call(t, Search(env), "text", "KEY="); err != nil || out != "no matches\n"+note {
		t.Errorf("search = %q, %v, want no matches and the count", out, err)
	}
}

// allowed_globs say what may be edited, so a file outside them is still readable.
func TestTools_ConfiguredWorkspaceRules(t *testing.T) {
	env := editEnv(t)
	writeFile(t, filepath.Join(env.Dir, "a.txt"), "one")
	writeFile(t, filepath.Join(env.Dir, "b.md"), "one")
	writeFile(t, filepath.Join(env.Dir, "private.txt"), "one")
	reg := filepath.Join(os.Getenv("HYDRA_HOME"), "registry")
	if err := os.MkdirAll(reg, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(reg, "workspace.yaml")
	writeFile(t, file, fmt.Sprintf("workspaces:\n  docs:\n    root: %q\n    allowed_globs: [\"*.txt\"]\n    denied_globs: [\"private*\"]\n", env.Dir))
	for _, tc := range []struct {
		path       string
		read, edit bool
	}{{"a.txt", true, true}, {"b.md", true, false}, {"private.txt", false, false}} {
		if _, err := call(t, Read(env), "path", tc.path); (err == nil) != tc.read {
			t.Errorf("read %s: %v, want allowed %v", tc.path, err, tc.read)
		}
		if _, err := call(t, Edit(env), "path", tc.path, "old", "one", "new", "two"); (err == nil) != tc.edit {
			t.Errorf("edit %s: %v, want allowed %v", tc.path, err, tc.edit)
		}
	}
	writeFile(t, file, "workspaces: [not: valid: yaml")
	for name, tool := range map[string]loop.Tool{"read": Read(env), "list": List(env), "search": Search(env), "edit": Edit(env)} {
		if out, err := call(t, tool, "path", "a.txt", "text", "one", "old", "two", "new", "one"); err == nil {
			t.Errorf("%s ran with rules nobody could read: %q", name, out)
		}
	}
}
