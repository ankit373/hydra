// SPDX-License-Identifier: MIT

//go:build !windows

package executor

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

// A symlink planted at the sidecar path must not redirect the write (#1566).
func TestWriteTokenSidecar_DoesNotFollowASymlink(t *testing.T) {
	testutil.NewSandbox(t)

	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(os.TempDir(), "hydra-sidecar-link-"+strconv.Itoa(os.Getpid())+".json")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	t.Setenv("HYDRA_TOKEN_SIDECAR", link)

	writeTokenSidecar("m", "e", "real", 1, 1)

	if got, _ := os.ReadFile(victim); string(got) != "keep" {
		t.Errorf("the sidecar write followed the symlink: victim now %q", got)
	}
}
