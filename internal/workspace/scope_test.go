// SPDX-License-Identifier: MIT

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScope_UsesTheWorkspaceThatHoldsThePathElseTheDefaults(t *testing.T) {
	dir := t.TempDir()
	inside := filepath.Join(dir, "docs")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "  docs:\n    root: \"" + filepath.ToSlash(inside) + "\"\n    allowed_globs: [\"*.txt\"]\n    denied_globs: [\"private*\"]\n"
	r := loadRegistry(t, body)
	refused := func(err error) string {
		if err == nil {
			return ""
		}
		return err.Error()
	}
	for _, tc := range []struct{ rel, read, edit string }{
		{"docs/a.txt", "", ""},
		{"docs/a.md", "", "not in any allowed_glob"},
		{"docs/private.txt", `denied by glob "private*"`, `denied by glob "private*"`},
		{"other/a.md", "", ""},
		{"other/.env", `denied by glob "**/.env*"`, `denied by glob "**/.env*"`},
		{"../elsewhere.txt", "no workspace contains", "no workspace contains"},
	} {
		s := r.In(dir)
		for name, got := range map[string][2]string{
			"read": {refused(s.CheckRead(tc.rel)), tc.read}, "edit": {refused(s.CheckEdit(tc.rel)), tc.edit}} {
			if (got[0] == "") != (got[1] == "") || !strings.Contains(got[0], got[1]) {
				t.Errorf("%s %s: %q, want %q", name, tc.rel, got[0], got[1])
			}
		}
	}

	// A pinned workspace is the only one there is, so it refuses the rest.
	t.Setenv("HYDRA_WORKSPACE", "docs")
	if err := r.In(dir).CheckRead("other/a.md"); err == nil || !strings.Contains(err.Error(), "HYDRA_WORKSPACE") {
		t.Errorf("outside the pinned workspace: %v, want a refusal", err)
	}
}
