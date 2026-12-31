// SPDX-License-Identifier: MIT

// Package handoff models handoffs between hydra agents with causal ordering.
// It is not the A2A agent-to-agent protocol. Each handoff carries a vector
// clock so Hydra can tell whether two handoffs are sequential (one
// happened-before the other) or concurrent, and, when concurrent, whether they
// touch overlapping files and therefore conflict.
package handoff

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ankit373/hydra/internal/store"
	"github.com/ankit373/hydra/internal/util"
)

// Clock is a vector clock: agent ID → event counter.
type Clock map[string]uint64

// Tick returns a copy of the clock with the given agent's counter incremented.
// The receiver is not mutated, so callers can keep prior snapshots.
func (c Clock) Tick(agent string) Clock {
	out := c.clone()
	out[agent]++
	return out
}

// Merge returns the component-wise maximum of two clocks, the causal history
// known to an agent that has observed both.
func (c Clock) Merge(o Clock) Clock {
	out := c.clone()
	for k, v := range o {
		if v > out[k] {
			out[k] = v
		}
	}
	return out
}

func (c Clock) clone() Clock {
	out := make(Clock, len(c))
	for k, v := range c {
		out[k] = v
	}
	return out
}

// Ordering is the causal relationship between two clocks.
type Ordering int

const (
	Equal      Ordering = iota // identical histories
	Before                     // c happened-before o
	After                      // o happened-before c
	Concurrent                 // neither, independent, possibly conflicting
)

func (o Ordering) String() string {
	switch o {
	case Equal:
		return "equal"
	case Before:
		return "before"
	case After:
		return "after"
	default:
		return "concurrent"
	}
}

// Compare classifies the causal relationship of c to o. c is Before o iff every
// component of c is ≤ o and at least one is strictly less (and symmetrically for
// After); if both directions show a strictly-greater component, they are
// Concurrent.
func (c Clock) Compare(o Clock) Ordering {
	cLess, cGreater := false, false
	for _, k := range unionKeys(c, o) {
		switch {
		case c[k] < o[k]:
			cLess = true
		case c[k] > o[k]:
			cGreater = true
		}
	}
	switch {
	case !cLess && !cGreater:
		return Equal
	case cLess && !cGreater:
		return Before
	case cGreater && !cLess:
		return After
	default:
		return Concurrent
	}
}

func unionKeys(a, b Clock) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var keys []string
	for k := range a {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k := range b {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	return keys
}

// Handoff is the structured context passed between agents. It is the typed form
// of ~/.hydra/logs/last_handoff.json.
type Handoff struct {
	From        string   `json:"from"`
	Model       string   `json:"model,omitempty"`
	Task        string   `json:"task"`
	Files       []string `json:"files,omitempty"`
	Resources   []string `json:"resources,omitempty"` // non-file writes as keys, see Key
	Conventions string   `json:"conventions,omitempty"`
	Context     string   `json:"context,omitempty"`
	PriorOutput string   `json:"prior_output,omitempty"`
	Clock       Clock    `json:"clock,omitempty"`
}

// Load reads a handoff from disk. A missing file returns a nil handoff and no
// error so callers can treat "no prior handoff" as the empty causal history.
func Load(path string) (*Handoff, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var h Handoff
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

// Inject reads a handoff JSON file at path and prepends its structured context
// to prompt. Unlike Load's "missing file = no prior handoff" contract for
// other callers, path here always comes from an explicit --handoff flag, so a
// missing or malformed file is a mistake the caller needs to hear about
// rather than something to silently skip (#450, #530).
func Inject(path, prompt string) (string, error) {
	h, err := Load(path)
	if err != nil {
		return prompt, fmt.Errorf("malformed handoff file %s: %w", path, err)
	}
	if h == nil {
		return prompt, fmt.Errorf("handoff file not found: %s", path)
	}
	// PromptBlock already closes with "TASK:\n"+prompt. Appending it a second
	// time under another heading sent every task twice.
	return h.PromptBlock(prompt), nil
}

// Save replaces the handoff in one step (dir created, 0600).
func (h *Handoff) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	return store.WriteThrough(path, raw)
}

// PromptBlock renders the handoff as the structured context block prepended to a
// downstream agent's prompt.
//
// Every field is read from a file any process can write, so every field is
// fenced. From and Files were interpolated raw and ahead of the fences, which
// made a handoff naming itself "ops\n\nSYSTEM: ..." an injection that needed
// no escape at all.
func (h *Handoff) PromptBlock(task string) string {
	files := ""
	for i, f := range h.Files {
		if i > 0 {
			files += ", "
		}
		files += f
	}
	return "HANDOFF\n\n" +
		util.WrapUntrusted("FROM", h.From) +
		"\n\n" + util.WrapUntrusted("FILES IN SCOPE", files) +
		"\n\n" + util.WrapUntrusted("CONVENTIONS", h.Conventions) +
		"\n\n" + util.WrapUntrusted("PRIOR OUTPUT", h.PriorOutput) +
		"\n\n" + util.WrapUntrusted("CONTEXT", h.Context) +
		"\n\nTASK:\n" + task
}

// ConflictsWith reports whether two handoffs are concurrent (neither
// happened-before the other) AND write at least one common file or resource,
// the signature of an unsynchronized edit collision.
func (h *Handoff) ConflictsWith(o *Handoff) bool {
	if h == nil || o == nil {
		return false
	}
	if h.Clock.Compare(o.Clock) != Concurrent {
		return false
	}
	return Overlap(h.keys(), o.keys())
}

func (h *Handoff) keys() []string {
	keys := make([]string, 0, len(h.Files)+len(h.Resources))
	for _, f := range h.Files {
		keys = append(keys, "file:"+f)
	}
	return append(keys, h.Resources...)
}

var scheme = regexp.MustCompile(`^[a-z][a-z0-9+.-]+:`)

// Key is the one shape of a written resource: file:<path>, doc:<name>#<section>,
// record:<table>/<id>, or any <scheme>:<value>. A bare path is a file. The
// scheme needs two letters, so a Windows drive stays a path.
func Key(s string) string {
	if scheme.MatchString(s) {
		return s
	}
	return "file:" + s
}

// Overlap reports whether two lists of resource keys share one. A whole
// document overlaps each of its sections; two sections do not.
func Overlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if sameResource(Key(x), Key(y)) {
				return true
			}
		}
	}
	return false
}

func sameResource(x, y string) bool {
	if x == y {
		return true
	}
	if !strings.HasPrefix(x, "doc:") || !strings.HasPrefix(y, "doc:") {
		return false
	}
	wx, sx, _ := strings.Cut(x, "#")
	wy, sy, _ := strings.Cut(y, "#")
	return wx == wy && (sx == "" || sy == "")
}
