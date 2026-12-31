// SPDX-License-Identifier: MIT

package egress

import (
	"os"
	"path/filepath"
	"testing"
)

// On macOS and Windows .ENV opens .env. The rule does not ask which file system
// it is on: a false match only keeps a file on this machine.
func TestRedTeam_SecretNamesMatchInAnyCase(t *testing.T) {
	r := rules(t)
	for _, path := range []string{
		"/p/.ENV",
		"app/.Env.Production",
		"/Users/x/.ssh/ID_RSA",
		"/Users/x/keys/ID_RSA",
		"/Users/x/.AWS/Credentials",
		"config/Secrets/db.yml",
		"certs/Server.PEM",
		"/Users/x/.\u00dfh/config",
		filepath.FromSlash("C:/Users/x/Secrets/Notes.txt"), // the separator a Windows caller passes
		filepath.FromSlash("C:/p/.Env"),
	} {
		part := r.ClassifyPart(Part{Source: SourceFile, Origin: path})
		if part.Sens != Secret {
			t.Errorf("%s classified %s, want secret", path, part.Sens)
			continue
		}
		if v := Guard([]Part{part}, remote(), true); v.Decision != Deny {
			t.Errorf("%s was allowed to reach a remote head", path)
		}
	}
	if sens, _ := r.ClassifyPath("docs/Environment.md"); sens != Public {
		t.Errorf("an unrelated file is %s, want public", sens)
	}
}

// An allow entry lets a file out, so another case of it counts only when the
// file system shows it is the same file.
func TestRedTeam_AllowFollowsTheFileSystemsCase(t *testing.T) {
	r := rules(t)
	dir := t.TempDir()
	template := filepath.Join(dir, ".ENV.EXAMPLE")
	if err := os.WriteFile(template, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := Secret
	if _, err := os.Stat(filepath.Join(dir, ".env.example")); err == nil {
		want = Public
	}
	if got, _ := r.ClassifyPath(template); got != want {
		t.Errorf("%s is %s, want %s on this file system", template, got, want)
	}
	if got, _ := r.ClassifyPath(filepath.Join(dir, "gone", ".ENV.EXAMPLE")); got != Secret {
		t.Errorf("a file that is not there is %s, want secret: nothing shows it is the template", got)
	}
}
