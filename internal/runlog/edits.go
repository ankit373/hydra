// SPDX-License-Identifier: MIT

package runlog

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MaxSnapshotBytes caps one side of one edit snapshot.
//
// A snapshot store must not be able to fill a disk because a model was pointed
// at a 200 MB file. Above the cap the edit is still logged, losing the *event*
// would hide that a change happened at all, but its content is not stored and
// the ref resolves to "too large", which a reader can render honestly.
const MaxSnapshotBytes = 4 << 20 // 4 MiB

// ErrSnapshotTooLarge reports content above MaxSnapshotBytes.
var ErrSnapshotTooLarge = errors.New("runlog: edit snapshot exceeds the size cap")

// ErrNoSnapshot reports a ref with no stored content, pruned, never written,
// or refused for size. Distinct from a read failure so a caller can say "diff
// unavailable" rather than "cannot read disk".
var ErrNoSnapshot = errors.New("runlog: no snapshot for this ref")

// EditsDir is where a run's edit snapshots live. Per-run, like the event log
// itself, so retention is deleting a directory rather than compacting a store.
func EditsDir(runID string) string { return filepath.Join(Dir(), runID+".edits") }

// SaveEdit stores one edit's before/after content and returns the ref to put on
// the event. Bulk content never goes in the event itself: the run log's
// atomicity guarantee is per write() call, so entries must stay small.
//
// ref is caller-chosen and must be filesystem-safe; SaveEdit rejects anything
// containing a separator so a ref can never escape the run's directory. A ref
// that is taken, sealed or not, is fs.ErrExist and keeps what it has.
func SaveEdit(runID, ref string, before, after []byte) error {
	if err := validRef(ref); err != nil {
		return err
	}
	if len(before) > MaxSnapshotBytes || len(after) > MaxSnapshotBytes {
		return ErrSnapshotTooLarge
	}
	if _, _, err := loadSealedEdit(runID, ref); err == nil {
		return fmt.Errorf("runlog: edit snapshot %s: %w", ref, fs.ErrExist)
	}
	dir := EditsDir(runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// 0600: an edit snapshot is a verbatim copy of the user's source.
	//
	// Enforced on Unix only. On Windows a FileMode toggles nothing but the
	// read-only attribute, so this lands as 0666 and the MkdirAll above is a
	// no-op, the protection there is the ACL on the user's profile directory,
	// which is why these live under Dir() and not a temp path (#273). Stated
	// rather than assumed: the mode is not a guarantee on every platform.
	base := filepath.Join(dir, ref)
	if err := writeNew(base+".before", before); err != nil {
		return err
	}
	if err := writeNew(base+".after", after); err != nil {
		_ = os.Remove(base + ".before")
		return err
	}
	return nil
}

// writeNew writes a file that must not exist yet, and removes it again when it
// cannot be written whole.
func writeNew(path string, body []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

// LogEdit records one applied edit as a KindEdit event: content saved via
// SaveEdit and referenced by Ref, Detail formatted as "+N/-M". Shared by every
// edit path (hyctl edit, hyctl parallel) so they log one event shape (#531).
//
// Best-effort: a successful edit must not be reported as failed because its
// observability record could not be written.
func LogEdit(runID, taskID, file string, before, after []byte, added, removed int) {
	// Random, not counted: other processes write to the same run (#2480).
	ref := NewSpanID()
	detail := fmt.Sprintf("+%d/-%d", added, removed)
	if err := SaveEdit(runID, ref, before, after); err != nil {
		ref = ""
		detail += " · snapshot unavailable"
	}
	_ = New(runID).Append(Event{
		Kind:   KindEdit,
		TaskID: taskID,
		File:   file,
		Ref:    ref,
		Detail: detail,
	})
}

// LoadEdit returns a stored edit's before/after content, sealed or not.
func LoadEdit(runID, ref string) (before, after []byte, err error) {
	if err := validRef(ref); err != nil {
		return nil, nil, err
	}
	base := filepath.Join(EditsDir(runID), ref)
	before, err = os.ReadFile(base + ".before")
	if err == nil {
		after, err = os.ReadFile(base + ".after")
	}
	if os.IsNotExist(err) {
		return loadSealedEdit(runID, ref)
	}
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// loadSealedEdit is LoadEdit for a run whose snapshots are in a segment.
func loadSealedEdit(runID, ref string) (before, after []byte, err error) {
	e, ok, err := findEntry(runID)
	if err != nil {
		return nil, nil, err
	}
	if !ok || e.EditsLen == 0 {
		return nil, nil, ErrNoSnapshot
	}
	f, err := os.Open(segPath(monthOf(runID)))
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	found := 0
	err = eachSealedEdit(f, e, func(name string, body []byte) error {
		switch name {
		case ref + ".before":
			before = body
			found++
		case ref + ".after":
			after = body
			found++
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if found < 2 {
		return nil, nil, ErrNoSnapshot
	}
	return before, after, nil
}

// eachSealedEdit calls fn with every snapshot file in an entry's edits frame,
// which is a tar of what was in the run's edits directory.
func eachSealedEdit(data io.ReaderAt, e IndexEntry, fn func(name string, body []byte) error) error {
	if e.EditsLen == 0 {
		return nil
	}
	return readFrame(data, e.EditsOff, e.EditsLen, func(r io.Reader) error {
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return fmt.Errorf("sealed edit snapshots are unreadable: %w", err)
			}
			body, err := io.ReadAll(tr)
			if err != nil {
				return fmt.Errorf("sealed edit snapshots are unreadable: %w", err)
			}
			if err := fn(h.Name, body); err != nil {
				return err
			}
		}
	})
}

// appendEdits seals a run's loose snapshots together with the ones prev holds,
// a loose file replacing a sealed one of the same name, and says where they are.
func (s *segment) appendEdits(prev IndexEntry, runID string) (off, size int64, err error) {
	dir := EditsDir(runID)
	loose, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return 0, 0, err
	}
	if len(loose) == 0 {
		return prev.EditsOff, prev.EditsLen, nil
	}
	return s.frame(func(w io.Writer) error {
		tw := tar.NewWriter(w)
		add := func(name string, body []byte) error {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}); err != nil {
				return err
			}
			_, err := tw.Write(body)
			return err
		}
		names := map[string]bool{}
		for _, f := range loose {
			body, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				return err
			}
			names[f.Name()] = true
			if err := add(f.Name(), body); err != nil {
				return err
			}
		}
		err := eachSealedEdit(s.data, prev, func(name string, body []byte) error {
			if names[name] {
				return nil
			}
			return add(name, body)
		})
		if err != nil {
			return err
		}
		return tw.Close()
	})
}

// dropEdits removes the loose snapshots the segment holds byte for byte.
func (s *segment) dropEdits(e IndexEntry) error {
	dir := EditsDir(e.RunID)
	err := eachSealedEdit(s.data, e, func(name string, body []byte) error {
		path := filepath.Join(dir, name)
		if loose, err := os.ReadFile(path); err != nil || !bytes.Equal(loose, body) {
			return nil
		}
		return os.Remove(path)
	})
	if err != nil {
		return err
	}
	_ = os.Remove(dir) // only once empty
	return nil
}

// validRef rejects anything that could address a file outside the run's own
// edits directory. Refs come from event data, which a reader must treat as
// untrusted, a run log can be written by anything sharing the run id.
func validRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("runlog: empty edit ref")
	}
	if strings.ContainsAny(ref, `/\`) || strings.Contains(ref, "..") {
		return fmt.Errorf("runlog: unsafe edit ref %q", ref)
	}
	return nil
}
