// SPDX-License-Identifier: MIT

//go:build !windows

package checks

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// Each swap keeps the name, and the link even reads the same until its target is edited.
func TestProtected_FileSwappedForSomethingElse(t *testing.T) {
	swaps := map[string]func(dir, file string) error{
		"link to a copy": func(_, file string) error { return os.Symlink("copy.txt", file) },
		"broken link":    func(_, file string) error { return os.Symlink("gone.txt", file) },
		"fifo":           func(_, file string) error { return syscall.Mkfifo(file, 0o600) },
	}
	for name, swap := range swaps {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "a_test.txt")
			write(t, file, "one")
			write(t, filepath.Join(dir, "copy.txt"), "one")
			p, err := Protect(dir, []string{"*_test.txt"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := swap(dir, file); err != nil {
				t.Fatal(err)
			}
			if got, err := p.Changed(); err != nil || !slices.Equal(got, []string{"a_test.txt"}) {
				t.Errorf("Changed = %v, %v, want the swapped file", got, err)
			}
		})
	}
}

func TestProtected_UnreadableIsNeverUnchanged(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "tests", "a.txt")
	write(t, file, "one")
	p, err := Protect(dir, []string{"tests/**"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Changed(); err == nil && os.Getuid() != 0 {
		t.Errorf("Changed = %v with an unreadable file, want an error", got)
	}
	if err := os.Chmod(filepath.Dir(file), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(file), 0o700) })
	if got, err := p.Changed(); (err != nil || len(got) == 0) && os.Getuid() != 0 {
		t.Errorf("Changed = %v, %v with an unreadable directory, want a change", got, err)
	}
}
