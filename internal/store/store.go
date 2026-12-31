// SPDX-License-Identifier: MIT

// Package store is how Hydra writes its own files, so a crash or a second
// process leaves each one readable: Write, Update and Append.
package store

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ankit373/hydra/internal/util"
)

// Write replaces path with data in one step, mode 0600. A reader, or a crash or
// power cut at any point, finds the old file or the new one, whole.
func Write(path string, data []byte) error { return WriteFrom(path, bytesOf(data)) }

// WriteFrom is Write for content too large to hold twice: fill streams it. When
// fill fails, the file is left as it was.
func WriteFrom(path string, fill func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return replace(path, 0o600, fill)
}

// WriteThrough is Write for a file a person may have set up: it follows a
// symlink and keeps the mode. A file that cannot be replaced, a bind mount say,
// is written in place, without Write's guarantee. The directory must exist.
func WriteThrough(path string, data []byte) error {
	path = Target(path)
	mode := fs.FileMode(0o600)
	// Opened to write, so a file made read-only is refused, not replaced.
	switch f, err := os.OpenFile(path, os.O_WRONLY, 0); {
	case err == nil:
		info, err := f.Stat()
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return os.WriteFile(path, data, mode)
		}
		mode = info.Mode().Perm()
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	err := replace(path, mode, bytesOf(data))
	var refused *os.LinkError
	if errors.As(err, &refused) || errors.Is(err, fs.ErrPermission) {
		return os.WriteFile(path, data, mode)
	}
	return err
}

func bytesOf(data []byte) func(io.Writer) error {
	return func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}
}

// Target is the file a path ends at through symlinks. The last one may not
// exist yet, which filepath.EvalSymlinks would refuse.
func Target(path string) string {
	for range 40 { // as deep as Linux follows
		target, err := os.Readlink(path)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(target) {
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return path
			}
			target = filepath.Join(dir, target)
		}
		path = target
	}
	return path
}

// Update replaces path with what edit makes of it, one process at a time. A
// missing file reads as nil. When edit fails, the file is left as it was.
func Update(path string, edit func(old []byte) ([]byte, error)) error {
	return update(path, edit, false)
}

// UpdateThrough is Update for a file WriteThrough writes. In a directory that
// takes no lock file it goes on without the lock, as nobody else can have it.
func UpdateThrough(path string, edit func(old []byte) ([]byte, error)) error {
	return update(path, edit, true)
}

// ErrNoChange is what edit returns to leave the file alone; Update then
// returns nil.
var ErrNoChange = errors.New("store: nothing to change")

func update(path string, edit func([]byte) ([]byte, error), through bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := util.Lock(util.LockPath(path))
	switch {
	case err == nil:
		defer lock.Unlock()
	case !through || !errors.Is(err, fs.ErrPermission):
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := edit(old)
	if errors.Is(err, ErrNoChange) {
		return nil
	}
	if err != nil {
		return err
	}
	if through {
		return WriteThrough(path, data)
	}
	return Write(path, data)
}

// Append adds one line to path, starting a new one if a crash cut the last
// short. It does not flush: a power cut can lose the newest lines. Where no
// lock can be had the line is still written, as one append.
func Append(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if lock, err := util.Lock(util.LockPath(path)); err == nil {
		defer lock.Unlock()
	}
	return AppendHeld(path, line)
}

// AppendHeld is Append for a caller that already holds the lock covering path.
// It is one write call, which O_APPEND puts at the end in one piece.
func AppendHeld(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, 0, len(line)+2)
	if cutShort(f) {
		buf = append(buf, '\n')
	}
	_, err = f.Write(append(append(buf, line...), '\n'))
	return errors.Join(err, f.Close())
}

// cutShort reports whether f ends in the middle of a line.
func cutShort(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return false
	}
	var last [1]byte
	_, err = f.ReadAt(last[:], info.Size()-1)
	return err == nil && last[0] != '\n'
}

// replace writes what fill produces beside path, flushes it, and renames it
// over path. The rename itself is not flushed: a power cut may undo it.
func replace(path string, mode fs.FileMode, fill func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone already once renamed
	w := bufio.NewWriter(tmp)
	if err = fill(w); err == nil {
		err = w.Flush()
	}
	if err == nil && mode != 0o600 {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = flush(tmp)
	}
	// Closed before the rename: Windows refuses to rename an open file.
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return rename(tmp.Name(), path)
}
