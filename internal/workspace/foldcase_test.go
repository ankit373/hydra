// SPDX-License-Identifier: MIT

package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

// ignoresCaseHere asks the file system under dir directly, so each test holds
// it to the answer on a case-sensitive runner and on a Mac alike.
func ignoresCaseHere(t *testing.T, dir string) bool {
	t.Helper()
	f := filepath.Join(dir, "case-probe")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f)
	_, err := os.Stat(filepath.Join(dir, "CASE-PROBE"))
	return err == nil
}

func loadRegistry(t *testing.T, body string) *Registry {
	t.Helper()
	s := testutil.NewSandbox(t)
	regDir := filepath.Join(s.HydraHome, "registry")
	if err := os.MkdirAll(regDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(regDir, "workspace.yaml"), []byte("workspaces:\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := Load(s.HydraHome)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func entry(name, root, denied string) string {
	return fmt.Sprintf("  %s:\n    root: %q\n    allowed_globs: [\"**\"]\n    denied_globs: [%s]\n", name, root, denied)
}

func TestCheck_DenyRulesIgnoreCaseWhereTheFileSystemDoes(t *testing.T) {
	r, root := scopeRegistry(t, []string{"**"}, defaultDeniedGlobs)
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ignores := ignoresCaseHere(t, root)
	// The last three do not exist: a new .Env.local is as good as .env.local to what reads it.
	for _, name := range []string{".ENV", "SECRETS/a.txt", "Secrets/b.txt", "sub/Server.PEM", ".Env.local", "sub/.\u00dfh/config"} {
		_, err := r.Check(filepath.Join(root, filepath.FromSlash(name)))
		if denied := err != nil && strings.Contains(err.Error(), "denied by glob"); denied != ignores {
			t.Errorf("Check(%q) = %v on a file system where ignoring case is %v", name, err, ignores)
		}
	}
	for _, name := range []string{".env", "secrets/a.txt"} {
		if _, err := r.Check(filepath.Join(root, filepath.FromSlash(name))); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	if _, err := r.Check(filepath.Join(root, "Environment.md")); err != nil {
		t.Errorf("an unrelated file was refused: %v", err)
	}
}

func TestIgnoresCase_AgreesWithTheFileSystem(t *testing.T) {
	root := t.TempDir()
	want := ignoresCaseHere(t, root)
	empty := filepath.Join(root, "123", "456")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	digits := filepath.Join(empty, "7")
	// Nothing below root has a letter, so its own name decides.
	if got := ignoresCase(filepath.Dir(root), digits); got != want {
		t.Errorf("ignoresCase with no letters below = %v, want %v", got, want)
	}
	if err := os.WriteFile(filepath.Join(empty, "readme"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{digits, filepath.Join(empty, "readme"), filepath.Join(empty, "new", "file")} {
		if got := ignoresCase(root, p); got != want {
			t.Errorf("ignoresCase(%s) = %v, want %v", p, got, want)
		}
	}
	if !ignoresCase("/123-gone/4", "/123-gone/4/5") {
		t.Error("a path with nothing to probe was called case-sensitive, which lets a deny rule be skipped")
	}
}

func TestFoldCase(t *testing.T) {
	for _, same := range [][]string{{".env", ".ENV", ".eNv"}, {".ssh", ".SSH", ".\u017fsh", ".\u00dfh", ".\u1e9eh"},
		{"a.key", "a.\u212aEY"}, {"first", "\ufb01rst", "FIR\ufb05"}, {"\u00e9", "\u00c9"}} {
		for _, s := range same[1:] {
			if FoldCase(s) != FoldCase(same[0]) {
				t.Errorf("FoldCase(%+q) = %+q, want it equal to %+q", s, FoldCase(s), FoldCase(same[0]))
			}
		}
	}
	if FoldCase("a") == FoldCase("b") {
		t.Error("two different names fold to one")
	}
}

// Loading goes through a map, so one load is not enough to see the order change.
func TestCheck_InnermostWorkspaceWins(t *testing.T) {
	outer := t.TempDir()
	mid, inner := filepath.Join(outer, "mid"), filepath.Join(outer, "mid", "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	body := entry("a-outer", outer, "") + entry("z-inner", inner, `"private/**"`) + entry("m-mid", mid, "") +
		entry("n-same-as-mid", mid, "")
	for range 50 {
		r := loadRegistry(t, body)
		for path, want := range map[string]string{
			filepath.Join(outer, "x"): "a-outer", filepath.Join(mid, "x"): "m-mid", filepath.Join(inner, "x"): "z-inner"} {
			if got, err := r.Check(path); err != nil || got != want {
				t.Fatalf("Check(%s) = %q, %v, want %q", path, got, err, want)
			}
			if got, err := r.Resolve(path); err != nil || got.Workspace != want {
				t.Fatalf("Resolve(%s) = %+v, %v, want %q", path, got, err, want)
			}
		}
		if _, err := r.Check(filepath.Join(inner, "private", "x")); err == nil {
			t.Fatal("the outer workspace allowed a path the inner one denies")
		}
	}
}

func TestCheck_CaseCannotStepAroundANestedWorkspace(t *testing.T) {
	outer := t.TempDir()
	inner, unmade := filepath.Join(outer, "inner"), filepath.Join(outer, "unmade")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[bool]string{true: "inner", false: "outer"}[ignoresCaseHere(t, outer)]
	r := loadRegistry(t, entry("outer", outer, "")+entry("inner", inner, "")+entry("unmade", unmade, ""))
	if got, err := r.Check(filepath.Join(outer, "INNER", "x")); err != nil || got != want {
		t.Errorf("Check(INNER/x) = %q, %v, want %q", got, err, want)
	}
	if want == "inner" {
		want = "unmade"
	}
	if got, err := r.Check(filepath.Join(outer, "Unmade", "x")); err != nil || got != want {
		t.Errorf("Check(Unmade/x) = %q, %v, want %q", got, err, want)
	}
}

func TestSameInAnyCase(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "readme")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := SameInAnyCase(f), ignoresCaseHere(t, dir); got != want {
		t.Errorf("SameInAnyCase = %v, want %v on this file system", got, want)
	}
	if SameInAnyCase(filepath.Join(dir, "gone")) {
		t.Error("a missing file was proven to ignore case")
	}
}
