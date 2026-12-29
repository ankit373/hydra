// SPDX-License-Identifier: MIT

package budget

import (
	"encoding/json"
	"math"
	"time"
)

// SessionClaudeCode is the scope the orchestrator protocol's legacy key feeds.
const SessionClaudeCode = "session:claude-code"

// The legacy keys stay because the orchestrator protocol, the TUI and the
// desktop app still write or read them; nothing outside this file names them.
const (
	legacyPctKey     = "claude_pct"
	legacyHistoryKey = "claude_pct_history"
	legacySeenKey    = "claude_pct_seen"
)

// StaleAfter is how long a level governs after hyctl first saw it. The
// orchestrator writes it with jq and no time, so a sync stamps a new level.
const StaleAfter = 6 * time.Hour

// now is the clock stale levels are judged by; tests replace it.
var now = time.Now

// Quota is one scope's pressure. Session scopes only for now; limits in USD or
// tokens arrive with the cost ledger that would enforce them.
type Quota struct {
	Scope       string
	ContextFrac float64 // 0..1
	History     []int   // percent points, newest last, ≤ MaxPctHistory
}

// Pct is the level in whole percent. Rounding undoes the float error of
// level/100*100, which would otherwise truncate 29 to 28.
func (q Quota) Pct() int { return int(math.Round(q.ContextFrac * 100)) }

// Mode is the rate-aware governor mode for this quota.
func (q Quota) Mode() Mode {
	_, risk := q.Burn()
	return EffectiveMode(q.Pct(), risk)
}

// Burn is the burn rate in points per observation and the first-passage risk.
func (q Quota) Burn() (ratePct, risk float64) {
	return RiskFromHistory(q.History)
}

// State is state.json decoded once, for the governor and `hyctl status` alike.
type State struct {
	Quotas []Quota // only the claude_pct alias at checkpoint A
	budget json.RawMessage
}

// Budget is the per-model snapshot table keyed by head ID, decoded on demand
// because the dispatch path never reads it. A null entry stays an empty row,
// as it always rendered; a non-object entry is skipped.
func (s State) Budget() map[string]map[string]any {
	var entries map[string]json.RawMessage
	_ = json.Unmarshal(s.budget, &entries)
	out := map[string]map[string]any{}
	for id, raw := range entries {
		var snap map[string]any
		if json.Unmarshal(raw, &snap) == nil {
			out[id] = snap
		}
	}
	return out
}

// ParseState reads a state.json body. A field of the wrong type reads as
// absent rather than failing the file; malformed JSON yields the zero State.
func ParseState(raw []byte) State {
	var w struct {
		Pct     any             `json:"claude_pct"`
		History any             `json:"claude_pct_history"`
		Seen    any             `json:"claude_pct_seen"`
		Budget  json.RawMessage `json:"budget"`
	}
	if json.Unmarshal(raw, &w) != nil {
		return State{}
	}
	s := State{budget: w.Budget}
	if q, ok := legacySessionQuota(w.Pct, w.History, w.Seen); ok {
		s.Quotas = []Quota{q}
	}
	return s
}

// legacySessionQuota derives SessionClaudeCode from claude_pct and its history
// on every read, so the next `jq` write needs no migration step. A level below
// the history's last point means that history is a previous session's. A
// level first seen more than StaleAfter ago no longer governs.
func legacySessionQuota(pct, history, seen any) (Quota, bool) {
	level, ok := legacyLevel(pct)
	if !ok {
		return Quota{}, false
	}
	if at, ok := seenAt(seen, level); ok && now().Sub(at) > StaleAfter {
		return Quota{}, false
	}
	hist := parseHistory(history)
	if newSession(hist, level) {
		hist = nil
	}
	return Quota{
		Scope:       SessionClaudeCode,
		ContextFrac: float64(level) / 100,
		History:     hist,
	}, true
}

// Governing is the most urgent quota (highest Mode, ties by Scope) and its
// mode, ok=false when there are none.
func Governing(qs []Quota) (q Quota, mode Mode, ok bool) {
	for _, c := range qs {
		m := c.Mode()
		if !ok || m > mode || (m == mode && c.Scope < q.Scope) {
			q, mode, ok = c, m, true
		}
	}
	return q, mode, ok
}

// MirrorLegacyHistory appends the orchestrator's level to its bounded history,
// so the rate-aware governor and the frozen legacy readers see the trajectory.
// It also stamps the time a level was first seen, kept until the level changes.
func MirrorLegacyHistory(state map[string]any) {
	level, ok := legacyLevel(state[legacyPctKey])
	if !ok || level <= 0 {
		return
	}
	state[legacyHistoryKey] = AppendPctHistory(
		parseHistory(state[legacyHistoryKey]), level, MaxPctHistory)
	if _, seen := seenAt(state[legacySeenKey], level); !seen {
		state[legacySeenKey] = map[string]any{
			"pct": float64(level), "at": now().UTC().Format(time.RFC3339),
		}
	}
}

// seenAt is when level was first seen, ok=false when the stamp is missing,
// malformed or for another level (one jq wrote since the last sync).
func seenAt(v any, level int) (time.Time, bool) {
	m, _ := v.(map[string]any)
	pct, ok := legacyLevel(m["pct"])
	if !ok || pct != level {
		return time.Time{}, false
	}
	s, _ := m["at"].(string)
	at, err := time.Parse(time.RFC3339, s)
	return at, err == nil
}

// parseHistory takes a JSON-decoded series. One point that is not a whole
// number makes the series unknown: a null read as 0 would fake a burst of burn.
func parseHistory(v any) []int {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]int, 0, len(raw))
	for _, e := range raw {
		level, ok := legacyLevel(e)
		if !ok {
			return nil
		}
		out = append(out, level)
	}
	return out
}

// legacyLevel reads a legacy percentage as the int it always was: a fraction is
// unset, and the clamp runs before conversion so a huge value cannot overflow.
func legacyLevel(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) {
		return 0, false
	}
	return int(min(max(f, 0), 100)), true
}
