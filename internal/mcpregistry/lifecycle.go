// SPDX-License-Identifier: MIT

package mcpregistry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/store"
)

// LifecycleState is a server's position in the trust automaton (design doc
// §9): every version bump costs a server its accumulated trust until it
// re-earns a cooldown period, the direct, mechanical fix for the
// postmark-mcp rug-pull pattern (15 clean versions, then a malicious one).
type LifecycleState string

const (
	StateNew         LifecycleState = "new"
	StateProvisional LifecycleState = "provisional"
	StateTrusted     LifecycleState = "trusted"
	StateFlagged     LifecycleState = "flagged"
	StateQuarantined LifecycleState = "quarantined"
	StateDelisted    LifecycleState = "delisted"
)

// provisionalCooldown is how long a server must hold a stable manifest hash
// before graduating provisional -> trusted. A starting default, not a value
// derived from a specific cited study (unlike the Cox hazard ratios in
// score.go), reasonable, not claimed as more rigorous than it is.
const provisionalCooldown = 14 * 24 * time.Hour

// ServerState is what's persisted per server between audit runs, keyed by
// the server's registry Name. LastScore is the most recent ComputeScore
// result, persisted so a later export or report doesn't have to re-run
// the network-calling signals just to redisplay a score already computed.
type ServerState struct {
	State          LifecycleState `json:"state"`
	ManifestHash   string         `json:"manifest_hash"`
	FirstSeenAt    time.Time      `json:"first_seen_at"`
	StateChangedAt time.Time      `json:"state_changed_at"`
	LastScore      Score          `json:"last_score"`
	// Tools is nil until a tools/list snapshot has been seen; an empty map is a
	// server observed listing no tools.
	Tools     map[string]Tool `json:"tools"`
	ToolDrift *ToolDrift      `json:"tool_drift,omitempty"`
}

// ManifestHash fingerprints the parts of a server record that matter for
// re-verification: identity, version, and what it ships. Any change here,
// not a statistically-detected anomaly, is what triggers re-review; the
// design doc's research (§12) found the published defense for rug-pulls is
// hash-pinning plus forced re-approval, not a learned changepoint detector.
func ManifestHash(srv ServerRecord) string {
	h := sha256.New()
	h.Write([]byte(srv.Name))
	h.Write([]byte("\x00"))
	h.Write([]byte(srv.Version))
	for _, p := range srv.Packages {
		h.Write([]byte("\x00"))
		h.Write([]byte(p.RegistryType))
		h.Write([]byte(":"))
		h.Write([]byte(p.Identifier))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// quarantineThreshold is deliberately below the near-duplicate signal's
// -40: only a *confirmed* finding (a known-bad advisory match, -100) puts a
// server in quarantine, because quarantine has no automatic way out. A
// name-similarity heuristic is not a confirmation, measured against the
// live registry it flagged 0.7% of servers and every single one of those was
// a false positive, so wiring it to an unrecoverable state would have
// stranded roughly 550 legitimately-published servers. It still subtracts
// from the score; it just doesn't condemn.
const quarantineThreshold = -80.0

// severeSecuritySignal reports whether score's Security Implementation
// category carries a confirmed finding severe enough to force quarantine,
// the automaton's trigger for NEW/PROVISIONAL -> QUARANTINED.
func severeSecuritySignal(s Score) bool {
	for _, sig := range s.SecurityImplementation.Signals {
		if sig.Available && sig.Impact <= quarantineThreshold {
			return true
		}
	}
	return false
}

// Advance computes a server's next lifecycle state. prev is nil the first
// time a server is seen. tools is nil when no tools/list snapshot was read
// this run. now is passed in so transition logic is deterministically testable.
func Advance(
	prev *ServerState, srv ServerRecord, score Score, tools map[string]Tool, now time.Time,
) ServerState {
	hash := ManifestHash(srv)
	quarantineTriggered := severeSecuritySignal(score)

	if prev == nil {
		state := StateProvisional
		if quarantineTriggered {
			state = StateQuarantined
		}
		return ServerState{
			State:          state,
			ManifestHash:   hash,
			FirstSeenAt:    now,
			StateChangedAt: now,
			LastScore:      score,
			Tools:          tools,
		}
	}

	next := *prev
	// Set here, not by the caller: LastScore is what `export` publishes, and
	// leaving it to each call site meant one that forgot would carry a stale
	// score into the public directory.
	next.LastScore = score
	var toolChanges []ToolChange
	// An unobserved run keeps the last list, and a first list is a baseline, not a change.
	if tools != nil {
		if prev.Tools != nil {
			toolChanges = DiffTools(prev.Tools, tools)
		}
		next.Tools = tools
	}
	toolsChanged := len(toolChanges) > 0
	if toolsChanged {
		next.ToolDrift = &ToolDrift{At: now, Changes: toolChanges}
	}
	unchanged := hash == prev.ManifestHash && !toolsChanged
	cooledDown := now.Sub(prev.StateChangedAt) >= provisionalCooldown
	switch prev.State {
	case StateTrusted:
		switch {
		case !unchanged:
			next.State = StateProvisional
		case quarantineTriggered:
			next.State = StateFlagged
		}
	case StateProvisional:
		switch {
		case quarantineTriggered:
			next.State = StateQuarantined
		case unchanged && cooledDown:
			next.State = StateTrusted
			next.ToolDrift = nil
		}
	case StateFlagged:
		if !quarantineTriggered {
			next.State = StateProvisional
		}
	case StateQuarantined, StateDelisted, StateNew:
		// No automatic promotion out of quarantine/delisted, that's a
		// manual-clear path (design doc §9's "false positive, manually
		// cleared" edge), not something an audit run decides on its own.
		// StateNew never persists (Advance always assigns Provisional or
		// Quarantined on first sight) but is handled here defensively.
	}
	// Any change restarts the cooldown even inside provisional: the new version or
	// tool text has to hold for the whole period before it is trusted.
	if next.State != prev.State || (!unchanged && next.State == StateProvisional) {
		next.StateChangedAt = now
	}
	next.ManifestHash = hash
	return next
}

// ErrNotQuarantined is returned by Clear for a server that isn't in a state
// a manual clear applies to.
var ErrNotQuarantined = errors.New("server is not quarantined or delisted")

// Clear is the manual path out of quarantine, the "false positive, manually
// cleared" edge the automaton documents. Advance deliberately never takes
// this edge on its own; without a way to invoke it, a wrongly-quarantined
// server was unrecoverable short of hand-editing the state file. Returns the
// state it moved to, and resets the cooldown clock so a cleared server
// re-earns trust rather than being handed it back.
func Clear(name string, now time.Time) (LifecycleState, error) {
	var state LifecycleState
	err := updateMap(statePath(), func(states map[string]ServerState) error {
		st, ok := states[name]
		if !ok {
			return fmt.Errorf("no recorded state for %q, run `hyctl mcp registry audit` first", name)
		}
		if st.State != StateQuarantined && st.State != StateDelisted {
			state = st.State
			return ErrNotQuarantined
		}
		st.State = StateProvisional
		st.StateChangedAt = now
		states[name] = st
		return nil
	})
	if err != nil {
		return state, err
	}
	return StateProvisional, nil
}

func statePath() string {
	return filepath.Join(config.Dir(), "mcp_registry_state.json")
}

// LoadStates reads the persisted lifecycle-state map. A missing file yields
// an empty map, not an error, the very first audit run has no history yet.
func LoadStates() (map[string]ServerState, error) { return loadMap[ServerState](statePath()) }

func loadMap[T any](path string) (map[string]T, error) {
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return parseMap[T](raw)
}

func parseMap[T any](raw []byte) (map[string]T, error) {
	m := map[string]T{}
	if raw == nil {
		return m, nil
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil { // the file held JSON null
		m = map[string]T{}
	}
	return m, nil
}

// updateMap edits the map as it is on disk now, under the file's lock.
func updateMap[T any](path string, edit func(map[string]T) error) error {
	return store.UpdateThrough(path, func(old []byte) ([]byte, error) {
		m, err := parseMap[T](old)
		if err != nil {
			return nil, err
		}
		if err := edit(m); err != nil {
			return nil, err
		}
		return json.MarshalIndent(m, "", "  ")
	})
}
