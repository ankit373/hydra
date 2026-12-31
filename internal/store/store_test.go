// SPDX-License-Identifier: MIT

package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// files is what a directory holds, so a test sees litter as well as content.
func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestWrite_ReplacesTheWholeFileAndLeavesNothingElse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "dir", "x.json")
	for _, body := range []string{"a longer first version", "second", ""} {
		if err := Write(path, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if got := read(t, path); got != body {
			t.Errorf("file holds %q, want %q", got, body)
		}
	}
	if got := files(t, filepath.Dir(path)); len(got) != 1 {
		t.Errorf("directory holds %v, want the file alone", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
}

func TestWriteFrom_AFailedWriteLeavesTheOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	if err := Write(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("disk full")
	err := WriteFrom(path, func(w io.Writer) error {
		_, _ = w.Write(bytes.Repeat([]byte("half"), 10_000))
		return boom
	})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if got := read(t, path); got != "old" {
		t.Errorf("file holds %q, want the old content", got)
	}
	if got := files(t, filepath.Dir(path)); len(got) != 1 {
		t.Errorf("directory holds %v, want the file alone", got)
	}
}

func TestUpdate_EditsWhatIsThere(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x")
	add := func(old []byte) ([]byte, error) { return append(old, 'x'), nil }
	if err := Update(path, func(old []byte) ([]byte, error) {
		if old != nil {
			t.Errorf("a missing file read as %q, want nil", old)
		}
		return add(old)
	}); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, add); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("no")
	if err := Update(path, func([]byte) ([]byte, error) { return []byte("lost"), boom }); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if got := read(t, path); got != "xx" {
		t.Errorf("file holds %q, want xx", got)
	}
}

func TestUpdate_ErrNoChangeLeavesTheFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := Update(path, func([]byte) ([]byte, error) { return []byte("lost"), ErrNoChange }); err != nil {
		t.Errorf("err = %v, want none", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file was made: %v", err)
	}
}

// A path that cannot be read is an error, or edit would start from nothing and
// replace what is there.
func TestUpdate_AnUnreadableFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Update(path, func([]byte) ([]byte, error) {
		t.Error("edit ran")
		return nil, nil
	}); err == nil {
		t.Error("no error")
	}
}

func TestAppend_StartsANewLineAfterACutOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.jsonl")
	if err := Append(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"cut":"sho`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"two", "three"} {
		if err := Append(path, []byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := read(t, path), "one\n{\"cut\":\"sho\ntwo\nthree\n"; got != want {
		t.Errorf("file holds %q, want %q", got, want)
	}
}

// A log is worth more than its lock: with none to be had the line still lands.
func TestAppend_WritesWithoutALock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.jsonl")
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Append(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "one\n" {
		t.Errorf("file holds %q", got)
	}
	if err := Update(path, func(old []byte) ([]byte, error) { return old, nil }); err == nil {
		t.Error("Update went ahead without a lock")
	}
}

func TestADirectoryThatCannotBeMadeIsAnError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := Write(file, nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(file, "x")
	if Write(path, nil) == nil || Append(path, nil) == nil ||
		Update(path, func(old []byte) ([]byte, error) { return old, nil }) == nil {
		t.Error("a write under a regular file reported no error")
	}
}

func BenchmarkAppend(b *testing.B) {
	path, line := filepath.Join(b.TempDir(), "x.jsonl"), bytes.Repeat([]byte("x"), 500)
	for b.Loop() {
		if err := Append(path, line); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWrite(b *testing.B) {
	path, data := filepath.Join(b.TempDir(), "x.json"), bytes.Repeat([]byte("x"), 4096)
	for b.Loop() {
		if err := Write(path, data); err != nil {
			b.Fatal(err)
		}
	}
}
