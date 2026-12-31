// SPDX-License-Identifier: MIT

package ledger

import (
	"encoding/json"
	"errors"
	"os"

	"github.com/ankit373/hydra/internal/store"
)

// Classification strings are duplicated as literals rather than imported from
// internal/mcpregistry, which imports this package. They are part of the
// on-disk policy format either way, so the file is the contract, not the
// constant.
const (
	classQuarantined    = "mcp-quarantined"
	classFlagged        = "mcp-flagged"
	classBehaviorChange = "mcp-behavior-change"
)

// DefaultPolicy is what every install runs under until a file overrides it.
// LoadPolicy returns it for a missing file, so these rules do not depend on
// anything having written one (#836).
//
// It is deliberately default-allow. The classifications that would justify a
// default-deny (file provenance, egress sensitivity) do not exist yet, and a
// deny that stops every dispatch gets uninstalled rather than tuned. What it
// does do is refuse what Hydra can already prove. EnsurePolicy materialises it
// on disk so the vocabulary is visible and editable, which is a convenience
// rather than the thing that makes the rules apply.
//
// FailOpen stays true under this policy and hyctl security withholds the
// coverage score because of it. That is the intended reading: nothing is
// being enforced at the egress boundary yet.
func DefaultPolicy() Policy {
	return Policy{
		Default: Allow,
		Rules: []Rule{
			// A quarantined server is one a confirmed finding took out of
			// service. Quarantine has no automatic exit, so this is the one
			// classification where denying outright is unambiguous.
			{Classification: classQuarantined, Decision: Deny, Framework: "owasp:llm03"},
			{Classification: classFlagged, Decision: Ask, Framework: "owasp:llm03"},
			{Classification: classBehaviorChange, Decision: Ask, Framework: "owasp:llm03"},
		},
	}
}

// EnsurePolicy writes DefaultPolicy to path when nothing is there yet,
// reporting whether it created the file.
//
// It never overwrites. An operator's tuned policy outranks a shipped default,
// and silently replacing a file whose whole job is to say no is the worst
// available behaviour. A file that exists but does not parse is also left
// alone: LoadPolicy already refuses to run on it, which is the loud failure
// this should not paper over.
func EnsurePolicy(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	raw, err := json.MarshalIndent(DefaultPolicy(), "", "  ")
	if err != nil {
		return false, err
	}
	// Whole or not at all: LoadPolicy refuses a half-written policy, and the gate
	// goes down with it.
	if err := store.Write(path, append(raw, '\n')); err != nil {
		return false, err
	}
	return true, nil
}
