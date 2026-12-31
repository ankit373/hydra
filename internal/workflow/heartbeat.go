// SPDX-License-Identifier: MIT

package workflow

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/util"
)

// A run's liveness is a heartbeat file the running process touches, not the
// status it last stored: a process that dies leaves the last thing it wrote
// standing, and a reader repeating that says "running" about nothing (#898).
//
// A file's mtime rather than a pid, because a pid is reused by unrelated
// processes, and rather than the record's own Updated, because a long step is
// alive the whole time it produces nothing to save.
const (
	beatInterval = 5 * time.Second
	// Three intervals: one missed beat is a slow disk, three is a dead process.
	beatTimeout = 3 * beatInterval
)

// beatPath is the run's heartbeat file, beside its record rather than inside
// it, so a reader never has to write to learn whether a writer is alive.
func beatPath(id string) (string, error) {
	path, err := Path(id)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, ".json") + ".alive", nil
}

// beat is one runner's claim on a workflow. The file holds the claim's token,
// so a runner that slept through its own timeout can tell that the file is
// another's by now, and neither touch nor remove it (#2479).
type beat struct {
	path  string
	token string

	mu      sync.Mutex
	written bool

	done, stopped chan struct{}
	once          sync.Once
}

// heartbeat claims the run's beat file and touches it until stop, which also
// removes it.
//
// The claim is exclusive, which is what refuses a second runner: reading a
// status and then acting on it lets two resumes in the same instant both pass
// the read and double-dispatch every remaining step (#1162).
func heartbeat(id string) (*beat, error) {
	path, err := beatPath(id)
	if err != nil {
		// Unsaveable anyway; Save is what reports a malformed id.
		return &beat{}, nil
	}
	// The store directory is created by the first Save, which happens *after*
	// Run starts beating, so without this the first touch lands in a directory
	// that does not exist yet and the run reads as interrupted until the first
	// tick, seconds later.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return &beat{}, nil
	}
	b, err := takeBeat(path)
	if err != nil {
		return nil, err
	}

	b.done, b.stopped = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(b.stopped)
		t := time.NewTicker(beatInterval)
		defer t.Stop()
		for {
			select {
			case <-b.done:
				return
			case <-t.C:
				if b.renew() != nil {
					return
				}
			}
		}
	}()
	return b, nil
}

// takeBeat claims the beat file, or takes over a stale one; a fresh one is a
// live runner's, whose steps a second would run again (#1162). The lock covers
// look and claim, or two contenders both take over a stale beat (#2359).
func takeBeat(path string) (*beat, error) {
	defer lockBeats(path)()
	if freshBeat(path) {
		return nil, ErrAlreadyRunning
	}
	b := &beat{path: path, token: rand.Text()}
	b.write()
	return b, nil
}

// renew touches the file, or returns ErrTakenOver when it is no longer this
// runner's. A file that is gone was removed by a runner that took over and has
// finished since. One this runner could not write yet is tried again.
func (b *beat) renew() error {
	if b.path == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	defer lockBeats(b.path)()
	raw, err := os.ReadFile(b.path)
	switch {
	case err == nil && string(raw) == b.token:
		now := time.Now()
		_ = os.Chtimes(b.path, now, now)
	case !b.written && len(raw) == 0:
		b.write()
	case err == nil, errors.Is(err, fs.ErrNotExist):
		return ErrTakenOver
	}
	return nil
}

// stop ends the heartbeat and removes the file if it is still this runner's.
// Safe to call more than once.
func (b *beat) stop() {
	if b.path == "" {
		return
	}
	b.once.Do(func() {
		close(b.done)
		<-b.stopped
		defer lockBeats(b.path)()
		if raw, err := os.ReadFile(b.path); err == nil && string(raw) == b.token {
			_ = os.Remove(b.path)
		}
	})
}

// write puts the claim on disk. A failure is ignored on purpose: a store that
// cannot be written makes a live run read as interrupted, which is the safe
// direction, where failing the run would stop work over a file nothing depends on.
func (b *beat) write() {
	b.written = os.WriteFile(b.path, []byte(b.token), 0o600) == nil
}

// lockBeats holds the store's lock until the returned func is called. Without
// a lock the checks still run, only not as one step.
func lockBeats(path string) func() {
	lock, err := util.Lock(util.LockPath(filepath.Dir(path)))
	if err != nil {
		return func() {}
	}
	return func() { _ = lock.Unlock() }
}

// alive reports whether a run's heartbeat is recent enough to believe.
func alive(id string) bool {
	path, err := beatPath(id)
	if err != nil {
		return false
	}
	return freshBeat(path)
}

func freshBeat(path string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	return time.Since(fi.ModTime()) < beatTimeout
}
