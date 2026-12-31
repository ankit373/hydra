// SPDX-License-Identifier: MIT

// Package health keeps heads that cannot serve out of rotation.
//
// Two questions, deliberately separate. Whether a head could ever work is a
// precondition (executor.Unroutable); whether one that used to work still does
// is this package, and the only honest answer to the second is "try it again
// later", so a failure parks a head for a while rather than condemning it.
package health

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/store"
)

// How long a head sits out. The first failure is cheap to retry, a head that
// keeps failing is not, so the wait doubles up to a ceiling that still lets a
// fixed head return without anyone restarting anything.
const (
	softFailuresBeforeOpen = 2
	baseCooldown           = 1 * time.Minute
	maxCooldown            = 30 * time.Minute
)

// Kind separates a failure that might not recur from one that certainly will
// until something changes on the machine.
type Kind int

const (
	// Transient is a timeout, a 5xx, a dropped connection.
	Transient Kind = iota
	// Fatal is a missing binary or a model the provider does not have. Retrying
	// it in a second only produces the same error, so it opens on first sight.
	Fatal
	// RateLimited is a head that works and is busy. Neither of the others fits:
	// it will recur until a stated time and then stop, and it is the only kind
	// where the server tells us when that is, so the wait is its number rather
	// than ours (#1096).
	RateLimited
	// RequestFault is a request the head turned down, such as a prompt over its
	// context window. It says nothing about the head, so it is never recorded.
	RequestFault
)

// statedWait is what an error carrying a server-stated wait looks like.
// Declared here rather than imported so internal/executor and this package do
// not have to know about each other.
type statedWait interface {
	RateLimitRetryAfter() (time.Duration, bool)
}

// StatedWait reports the wait a server asked for, when the error carries one.
// A rate limit with no stated time answers true with a zero duration: the head
// is busy rather than broken even when nobody said for how long.
func StatedWait(err error) (time.Duration, bool) {
	var sw statedWait
	if errors.As(err, &sw) {
		return sw.RateLimitRetryAfter()
	}
	return 0, false
}

type entry struct {
	Reason   string    `json:"reason"`
	Kind     Kind      `json:"kind"`
	Failures int       `json:"failures"`
	LastFail time.Time `json:"lastFail"`
	RetryAt  time.Time `json:"retryAt"`
}

// Store is the per-head breaker state, shared between the CLI and the app
// through one file.
type Store struct {
	path  string
	mu    sync.Mutex
	heads map[string]*entry
	// changes is what this process saw and has not written yet, per head.
	changes map[string]*change
}

// change is replayed at Flush on what the file holds by then.
type change struct {
	passed time.Time // the last pass, zero when there was none
	fails  []failure // since then
}

type failure struct {
	reason string
	kind   Kind
	at     time.Time
	stated time.Duration
}

// DefaultPath is the shared breaker file, beside the run logs.
func DefaultPath() string { return filepath.Join(config.Dir(), "logs", "health.json") }

// Open reads the store, and returns an empty one when it cannot.
//
// Unlike internal/pending this never fails loudly: breaker state is a cache of
// what was observed, not work someone is waiting on. Refusing to dispatch
// because a cache file is corrupt would turn a bad file into a total outage,
// and starting empty only costs one retry of a head that is genuinely down.
func Open(path string) *Store {
	raw, _ := os.ReadFile(path)
	return &Store{path: path, heads: parse(raw), changes: map[string]*change{}}
}

func parse(raw []byte) map[string]*entry {
	var heads map[string]*entry
	if json.Unmarshal(raw, &heads) != nil || heads == nil {
		return map[string]*entry{}
	}
	maps.DeleteFunc(heads, func(_ string, e *entry) bool { return e == nil })
	return heads
}

// Blocked reports whether a head is parked, and why.
//
// Once RetryAt passes the head is let through on trial: the breaker is not
// closed until something actually succeeds, so a still-broken head fails once
// and backs off further rather than being retried on every dispatch.
func (s *Store) Blocked(id string, now time.Time) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.heads[id]
	if !ok || !now.Before(e.RetryAt) {
		return "", false
	}
	return e.Reason + ", retrying " + humanizeUntil(e.RetryAt, now), true
}

// Fail records a failed execution and parks the head if it has earned it.
func (s *Store) Fail(id, reason string, k Kind, now time.Time) {
	s.FailFor(id, reason, k, now, 0)
}

// FailFor is Fail with a wait the server asked for. A stated wait replaces the
// backoff entirely, in both directions: it parks on the first 429 rather than
// after two, because the server asked and ignoring it is what sends the next
// dispatch to a weaker head, and it does not double on repeat, because each
// 429 restates the answer and compounding ours on top is how a head that said
// two seconds sat out for thirty minutes (#1096).
func (s *Store) FailFor(id, reason string, k Kind, now time.Time, stated time.Duration) {
	if s == nil || k == RequestFault {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := failure{reason, k, now, stated}
	record(s.heads, id, f)
	c := s.changes[id]
	if c == nil {
		c = &change{}
		s.changes[id] = c
	}
	c.fails = append(c.fails, f)
}

// record counts f against a head. A record newer than f, which only another
// process can have written, keeps its reason and any wait a server stated.
func record(heads map[string]*entry, id string, f failure) {
	e := heads[id]
	if e == nil {
		e = &entry{}
		heads[id] = e
	}
	e.Failures++
	if !e.LastFail.After(f.at) {
		e.Reason, e.Kind, e.LastFail = f.reason, f.kind, f.at
		if f.kind == RateLimited && f.stated > 0 {
			e.RetryAt = f.at.Add(min(f.stated, maxCooldown))
			return
		}
	} else if e.Kind == RateLimited && !e.RetryAt.IsZero() {
		return
	}
	if e.Kind == Fatal || e.Failures >= softFailuresBeforeOpen {
		e.RetryAt = e.LastFail.Add(cooldown(e.Failures))
	}
}

// Pass clears a head's record. A success is the only thing that closes a
// breaker, so a head recovers by working, not by waiting.
func (s *Store) Pass(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.heads[id]
	if !ok {
		return
	}
	delete(s.heads, id)
	c := &change{passed: time.Now()}
	if e.LastFail.After(c.passed) { // the clock went back
		c.passed = e.LastFail
	}
	s.changes[id] = c
}

// Flush applies what this process saw to the file as it is now, so another
// process's changes stay. With nothing seen it neither locks nor writes.
func (s *Store) Flush() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.changes) == 0 {
		return nil
	}
	var heads map[string]*entry
	if err := store.Update(s.path, func(old []byte) ([]byte, error) {
		heads = parse(old)
		for id, c := range s.changes {
			if e := heads[id]; e != nil && !c.passed.IsZero() && !e.LastFail.After(c.passed) {
				delete(heads, id)
			}
			for _, f := range c.fails {
				record(heads, id, f)
			}
		}
		return json.MarshalIndent(heads, "", "  ")
	}); err != nil {
		return err
	}
	s.heads = heads
	clear(s.changes)
	return nil
}

// cooldown backs off from the first opened failure, capped so a head that was
// fixed hours ago is not still parked.
func cooldown(failures int) time.Duration {
	d := baseCooldown
	for i := softFailuresBeforeOpen; i < failures && d < maxCooldown; i++ {
		d *= 2
	}
	if d > maxCooldown {
		return maxCooldown
	}
	return d
}

// fatalSignals are stderr texts that mean the head cannot serve until the
// machine changes. Matching text is unpleasant, but a CLI head's failure
// arrives as a subprocess exit code and a line of stderr, and treating "this
// model does not exist" as transient retries it every minute forever.
var fatalSignals = []string{
	"executable file not found",
	"invalid model selection",
	"is not recognized as a known model",
	"no such model",
	"model not found",
}

// Classify decides how long a failure should park a head.
func Classify(err error) Kind {
	if err == nil {
		return Transient
	}
	if errors.Is(err, exec.ErrNotFound) {
		return Fatal
	}
	// Before the substring pass: a rate limit says what it is structurally, and
	// a 429 body is attacker-adjacent text that can contain a fatal signal word
	// by accident.
	if _, ok := StatedWait(err); ok {
		return RateLimited
	}
	msg := strings.ToLower(err.Error())
	for _, s := range fatalSignals {
		if strings.Contains(msg, s) {
			return Fatal
		}
	}
	var se *executor.StatusError
	if errors.As(err, &se) && se.RequestRefused() && !slices.ContainsFunc(accountSignals, func(s string) bool {
		return strings.Contains(msg, s)
	}) {
		return RequestFault
	}
	return Transient
}

// accountSignals mark a 400 about the key or the account rather than the request:
// Google answers a bad key that way, and Anthropic an empty balance.
var accountSignals = []string{"api key", "api_key", "credit", "billing", "quota"}

// humanizeUntil renders the wait, not the wall-clock time: "retrying in 4m" is
// actionable where a timestamp needs arithmetic to read.
func humanizeUntil(at, now time.Time) string {
	d := at.Sub(now)
	switch {
	case d < time.Minute:
		return "in under a minute"
	case d < time.Hour:
		return "in " + strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	default:
		return "in " + d.Round(time.Minute).String()
	}
}

// Reason explains why a head cannot be dispatched to right now, or returns ""
// when it can.
//
// One function so a surface that lists heads and the router that skips them
// cannot disagree, which is the same reason executor.Unroutable exists (#248).
// The precondition is checked first: "agy is not installed" is a better answer
// than "failed 3 minutes ago", and it is the cause of the other.
func Reason(s *Store, h provider.Head, now time.Time) string {
	if why := executor.Unroutable(h); why != "" {
		return why
	}
	if why, parked := s.Blocked(h.ID, now); parked {
		return why
	}
	return ""
}
