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
func Write(path string, data []byte) error {
	return replace(path, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// Update replaces path with what edit makes of it, one process at a time. A
// missing file reads as nil. When edit fails, the file is left as it was.
func Update(path string, edit func(old []byte) ([]byte, error)) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := util.Lock(util.LockPath(path))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := edit(old)
	if err != nil {
		return err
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
	return appendLine(path, line)
}

// appendLine is one write call, which O_APPEND puts at the end in one piece.
func appendLine(path string, line []byte) error {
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
func replace(path string, fill func(io.Writer) error) error {
	dir, name := filepath.Split(path)
	if err := os.MkdirAll(filepath.Clean(dir), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Clean(dir), "."+name+".*.tmp") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone already once renamed
	w := bufio.NewWriter(tmp)
	if err = fill(w); err == nil {
		err = w.Flush()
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
