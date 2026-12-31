// SPDX-License-Identifier: MIT

package dispatch

import (
	"cmp"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/provider"
)

// cacheLifetime is how long a provider keeps an unused prompt prefix warm.
// Anthropic and OpenAI both state 5 minutes: docs.claude.com/en/docs/build-with-claude/prompt-caching,
// platform.openai.com/docs/guides/prompt-caching. Others get the same until they say otherwise.
const cacheLifetime = 5 * time.Minute

// CallRef is the newest call in a run, enough to price leaving its cache.
type CallRef struct {
	Model           string
	InputTokens     int
	CacheReadTokens int
	At              time.Time
}

// cacheModel is the identity a provider caches under.
func cacheModel(h provider.Head) string { return cmp.Or(h.Meta["model"], h.ID) }

// SwitchCost is what sending the next call in a run to h throws away: the
// earlier call's prompt, priced at h's input rate less its cache read rate.
// Zero with no earlier call, on the same model, or once the cache has gone cold.
// The whole earlier prompt counts as prefix, which overstates a little when the
// next prompt rewrites earlier text.
func SwitchCost(prev CallRef, h provider.Head, db *pricing.DB, now time.Time) float64 {
	if prev.Model == "" || prev.InputTokens <= 0 || prev.Model == cacheModel(h) || now.Sub(prev.At) > cacheLifetime {
		return 0
	}
	n := prev.InputTokens
	return CallCost(db, h, pricing.Usage{In: n}) - CallCost(db, h, pricing.Usage{In: n, CacheRead: n})
}

// lastCalls keeps the newest CallRef per run, in memory, so pricing a switch
// never scans the cost log. Entries past the cache lifetime are dropped on write.
type lastCalls struct {
	mu sync.Mutex
	m  map[string]CallRef
}

func (l *lastCalls) record(runID string, c CallRef) {
	if runID == "" || c.InputTokens <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]CallRef{}
	}
	for id, old := range l.m {
		if c.At.Sub(old.At) > cacheLifetime {
			delete(l.m, id)
		}
	}
	l.m[runID] = c
}

func (l *lastCalls) get(runID string) CallRef {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m[runID]
}

// switchCost is SwitchCost against this run's newest call; #1578's picker reads it.
func (d *Dispatcher) switchCost(runID string, h provider.Head, now time.Time) float64 {
	return SwitchCost(d.last.get(runID), h, d.pricing, now)
}
