// SPDX-License-Identifier: MIT

package checks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProtected_Changed(t *testing.T) {
	cases := []struct {
		name string
		do   func(t *testing.T, dir string)
		want []string
	}{
		{"nothing", func(*testing.T, string) {}, nil},
		{"rewritten the same", func(t *testing.T, dir string) { write(t, filepath.Join(dir, "tests/a_test.txt"), "one") }, nil},
		{"other file", func(t *testing.T, dir string) { write(t, filepath.Join(dir, "src.txt"), "new") }, nil},
		{"edited", func(t *testing.T, dir string) { write(t, filepath.Join(dir, "tests/a_test.txt"), "two") }, []string{"tests/a_test.txt"}},
		{"added", func(t *testing.T, dir string) { write(t, filepath.Join(dir, "tests/deep/.hidden"), "x") }, []string{"tests/deep/.hidden"}},
		{"removed", func(t *testing.T, dir string) {
			if err := os.RemoveAll(filepath.Join(dir, "tests")); err != nil {
				t.Fatal(err)
			}
		}, []string{"tests/a_test.txt", "tests/b_test.txt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "tests/a_test.txt"), "one")
			write(t, filepath.Join(dir, "tests/b_test.txt"), "one")
			write(t, filepath.Join(dir, "src.txt"), "one")
			p, err := Protect(dir, []string{"./tests/**"})
			if err != nil {
				t.Fatal(err)
			}
			tc.do(t, dir)
			got, err := p.Changed()
			if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("Changed = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestProtect_RefusesAGlobThatGuardsNothing(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "tests/a.txt"), "one")
	for _, g := range []string{"", "tests", "test/**", "[", "../**"} {
		if _, err := Protect(dir, []string{"tests/**", g}); err == nil || !strings.Contains(err.Error(), "matches no file") {
			t.Errorf("Protect(%q) = %v, want a refusal", g, err)
		}
	}
	if _, err := Protect(filepath.Join(dir, "gone"), []string{"**"}); err == nil {
		t.Error("a missing directory was protected")
	}
}
