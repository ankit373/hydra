// SPDX-License-Identifier: MIT

package health

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

func TestFailuresSeenByOtherProcessesAreKept(t *testing.T) {
	const procs, rounds = 4, 25
	if testutil.Contend(t, procs, nil, func(who int) {
		for i := range rounds {
			s := Open(DefaultPath())
			s.Fail(fmt.Sprintf("%d-%d", who, i), "boom", Fatal, time.Now())
			s.Fail("shared", "boom", Transient, time.Now())
			if err := s.Flush(); err != nil {
				t.Fatal(err)
			}
		}
	}) {
		return
	}
	heads := Open(DefaultPath()).heads
	if len(heads) != procs*rounds+1 {
		t.Errorf("%d of %d parked models left", len(heads)-1, procs*rounds)
	}
	if got := heads["shared"].Failures; got != procs*rounds {
		t.Errorf("%d of %d failures of one model counted", got, procs*rounds)
	}
}

// Two stores opened on one file are two processes: a and b both open it, then
// a flushes, then b.
func TestFlush_MergesPerModel(t *testing.T) {
	now := time.Now()
	fail := func(id string, at time.Time) func(*Store) {
		return func(s *Store) { s.Fail(id, "boom", Fatal, at) }
	}
	pass := func(id string) func(*Store) { return func(s *Store) { s.Pass(id) } }
	limit := func(at time.Time, wait time.Duration) func(*Store) {
		return func(s *Store) { s.FailFor("m", "429", RateLimited, at, wait) }
	}
	cases := []struct {
		name       string
		seed, a, b func(*Store)
		parked     bool // m, in the end
		failures   int
		retryAt    time.Time
	}{
		{name: "b keeps the model a parked", a: fail("m", now), b: fail("other", now),
			parked: true, failures: 1, retryAt: now.Add(baseCooldown)},
		{name: "b keeps the model a brought back", seed: fail("m", now.Add(-time.Second)), a: pass("m"), b: fail("other", now)},
		{name: "both failures count", a: fail("m", now.Add(-time.Second)), b: fail("m", now),
			parked: true, failures: 2, retryAt: now.Add(cooldown(2))},
		{name: "an older failure counts and keeps the newer record", a: fail("m", now), b: fail("m", now.Add(-time.Minute)),
			parked: true, failures: 2, retryAt: now.Add(cooldown(2))},
		{name: "an older failure keeps a wait the server stated", a: limit(now, 5*time.Minute), b: limit(now.Add(-time.Minute), time.Second),
			parked: true, failures: 2, retryAt: now.Add(5 * time.Minute)},
		{name: "a pass keeps a failure after it", seed: fail("m", now.Add(-time.Hour)), a: fail("m", now.Add(time.Hour)), b: pass("m"),
			parked: true, failures: 2, retryAt: now.Add(time.Hour + cooldown(2))},
		{name: "a pass ends a failure before it", seed: fail("m", now.Add(-time.Hour)), a: fail("m", now.Add(-time.Minute)), b: pass("m")},
		{name: "a failure after a pass starts from one", seed: fail("m", now.Add(-time.Hour)), a: fail("other", now),
			b: func(s *Store) { pass("m")(s); fail("m", now)(s) }, parked: true, failures: 1, retryAt: now.Add(baseCooldown)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "health.json")
			flush := func(s *Store) {
				t.Helper()
				if err := s.Flush(); err != nil {
					t.Fatal(err)
				}
			}
			if c.seed != nil {
				s := Open(path)
				c.seed(s)
				flush(s)
			}
			a, b := Open(path), Open(path)
			c.a(a)
			c.b(b)
			flush(a)
			flush(b)
			for name, s := range map[string]*Store{"on disk": Open(path), "in b": b} {
				e := s.heads["m"]
				if (e != nil) != c.parked {
					t.Errorf("%s: record %+v, want one: %v", name, e, c.parked)
				} else if e != nil && (e.Failures != c.failures || !e.RetryAt.Equal(c.retryAt)) {
					t.Errorf("%s: %d failures, retry at %v, want %d and %v", name, e.Failures, e.RetryAt, c.failures, c.retryAt)
				}
			}
		})
	}
}

// Flush runs once per dispatch, and most dispatches change nothing.
func TestFlush_WithoutAChangeLeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	s := Open(filepath.Join(dir, "health.json"))
	s.Pass("m")
	s.Fail("m", "prompt too long", RequestFault, time.Now())
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("directory holds %v, %v, want no file and no lock", left, err)
	}
}

func TestFlush_ReplacesACorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "health.json")
	for _, body := range []string{"{not json", "null", `{"m":null}`} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		s, now := Open(path), time.Now()
		if _, parked := s.Blocked("m", now); parked {
			t.Errorf("%s: parked", body)
		}
		s.Fail("m", "boom", Fatal, now)
		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, parked := Open(path).Blocked("m", now); !parked {
			t.Errorf("%s: the failure was not saved", body)
		}
	}
}
