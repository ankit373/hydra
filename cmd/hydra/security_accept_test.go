// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

func runSecurity(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	old := stdout
	stdout = &out
	defer func() { stdout = old }()
	cmd := cmdSecurity()
	cmd.SetArgs(args)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	err := cmd.Execute()
	return out.String(), err
}

func TestSecurity_ChangedBinaryStaysUntilAccepted(t *testing.T) {
	s := testutil.NewSandbox(t)
	bin := s.FakeBinary(t, "codex", "#!/bin/sh\nexit 0\n")
	if out, err := runSecurity(t, "record"); err != nil || !strings.Contains(out, "1 new fingerprint(s)") {
		t.Fatalf("record printed %q, %v, want one new fingerprint", out, err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho swapped\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := runSecurity(t, "record"); err != nil || !strings.Contains(out, "codex changed and is not accepted") {
		t.Fatalf("record printed %q, %v, want the change named", out, err)
	}
	for range 2 {
		if out, err := runSecurity(t, "--why"); err != nil || !strings.Contains(out, "hyctl security accept codex") {
			t.Fatalf("--why does not say how to accept the change: %v\n%s", err, out)
		}
	}
	if out, err := runSecurity(t, "accept", "codex"); err != nil || !strings.Contains(out, "ACCEPTED") || !strings.Contains(out, "(was ") {
		t.Fatalf("accept printed %q, %v", out, err)
	}
	if out, err := runSecurity(t, "--why"); err != nil || strings.Contains(out, "CHANGED") {
		t.Errorf("still reported after accept: %v\n%s", err, out)
	}
	if _, err := runSecurity(t, "accept", "nope"); err == nil {
		t.Error("accepting an unknown model succeeded")
	}
}
