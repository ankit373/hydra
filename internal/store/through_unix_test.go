// SPDX-License-Identifier: MIT

//go:build !windows

package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteThrough_FollowsALinkAndKeepsTheMode(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dotfiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	real, link := filepath.Join(root, "dotfiles", "models.json"), filepath.Join(root, "models.json")
	if err := os.WriteFile(real, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(real, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("dotfiles", "models.json"), link); err != nil {
		t.Fatal(err)
	}
	if err := WriteThrough(link, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if to, err := os.Readlink(link); err != nil || to != filepath.Join("dotfiles", "models.json") {
		t.Errorf("the link is now %q, %v", to, err)
	}
	info, err := os.Stat(real)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, real); got != "new" || info.Mode().Perm() != 0o644 {
		t.Errorf("file holds %q with mode %v, want new with 0644", got, info.Mode().Perm())
	}
	if got := files(t, filepath.Dir(real)); len(got) != 1 {
		t.Errorf("directory holds %v, want the file alone", got)
	}
}

func TestWriteThrough_MakesANewFilePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := WriteThrough(path, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v, want 0600", info.Mode().Perm(), err)
	}
	if err := WriteThrough(filepath.Join(t.TempDir(), "missing", "x"), nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want %v: the directory is the caller's to make", err, fs.ErrNotExist)
	}
}

// Someone who made the file read-only meant it. A rename would not ask.
func TestWriteThrough_RefusesAReadOnlyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(path, []byte("mine"), 0o400); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		return // root may write to it
	}
	if err := WriteThrough(path, []byte("new")); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v, want %v", err, fs.ErrPermission)
	}
	if got := read(t, path); got != "mine" {
		t.Errorf("file holds %q, want it left alone", got)
	}
}

// Where nothing can be put beside the file, it is still written.
func TestWriteThrough_WritesInPlaceWhereItCannotReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x")
	if err := os.WriteFile(path, []byte("a longer old version"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := WriteThrough(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "new" {
		t.Errorf("file holds %q, want new", got)
	}
	if err := WriteThrough(os.DevNull, []byte("x")); err != nil {
		t.Errorf("a device: %v", err)
	}
}

func TestUpdateThrough_FollowsALinkAndNeedsNoLockFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "home")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	real, link := filepath.Join(root, "models.json"), filepath.Join(dir, "models.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	add := func(old []byte) ([]byte, error) { return append(old, 'x'), nil }
	if err := UpdateThrough(link, add); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link + ".lock"); err != nil {
		t.Fatalf("no lock was taken: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := UpdateThrough(link, add); err != nil {
		t.Fatal(err)
	}
	if got := read(t, real); got != "xx" {
		t.Errorf("the linked file holds %q, want xx", got)
	}
}
