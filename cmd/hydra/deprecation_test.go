// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A deprecated command still answers on stdout, and says on stderr that it is going.
func TestCLI_DeprecatedCommandsWarnAndStillWork(t *testing.T) {
	s := populated(t)
	graph := seedGraph(t)
	text := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(text, []byte(strings.Repeat("the same line\n", 50)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"graph", "parallel", "internal/auth/token.go", "--graph", graph, "--json"},
		{"context", "entropy", text, "--json"},
	} {
		name := "hyctl " + args[0] + " " + args[1]
		t.Run(name, func(t *testing.T) {
			t.Setenv("HYDRA_NO_DEPRECATION_WARNINGS", "")
			code, loud, warning := runBinarySplit(t, s, args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, warning)
			}
			if !strings.HasPrefix(warning, name+": deprecated: ") || !strings.Contains(warning, "v2.0.0") ||
				strings.Count(warning, "\n") != 1 {
				t.Errorf("stderr = %q, want one deprecation line for %q", warning, name)
			}

			t.Setenv("HYDRA_NO_DEPRECATION_WARNINGS", "1")
			code, quiet, warning := runBinarySplit(t, s, args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, warning)
			}
			if warning != "" {
				t.Errorf("silenced run still wrote %q to stderr", warning)
			}
			if loud != quiet || !strings.HasPrefix(loud, "{") {
				t.Errorf("stdout changed with the warning: %q and %q", loud, quiet)
			}
		})
	}
}
