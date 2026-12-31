// SPDX-License-Identifier: MIT

package security

import (
	"strings"

	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/provider"
)

// An Exposure is one recorded access to sensitive data, and, the part that
// matters, whether it went to a head that leaves this machine.
//
// "N PII detections" on its own is not a security finding: PII routed to a
// local head is the control working exactly as designed (that is what LLM02's
// local-only rule is for), while the same PII routed to a cloud provider is
// data that has left the building. Those two are opposite outcomes and were
// previously reported as the same number.
type Exposure struct {
	TS       string   `json:"ts"`
	Agent    string   `json:"agent"`
	Head     string   `json:"head"`
	Resource string   `json:"resource"`
	PIITypes []string `json:"piiTypes,omitempty"`
	// Remote is true when Head is not a local-only head, including when the
	// head is not in the discovered list at all, which is read as remote: an
	// unrecognised destination is the fail-closed assumption.
	Remote bool `json:"remote"`
	// Known is false when the head was not in the discovered list, so Remote
	// is an assumption rather than an observation.
	//
	// Both are reported because collapsing them would make the headline leak
	// count meaningless: any head that simply isn't running right now (a
	// stopped Ollama server) would inflate it, and a number that cries wolf
	// is one operators learn to ignore. Fail-closed on the decision, honest
	// about the confidence.
	Known bool `json:"known"`
	// Refused is an access that was stopped, so nothing went anywhere.
	Refused bool `json:"refused,omitempty"`
	// Held is an access a person was asked about. The ledger does not say
	// whether it went ahead after the answer, so it is never confirmed.
	Held bool `json:"held,omitempty"`
}

// confirmed reports whether the data was observed going to a remote head.
func (e Exposure) confirmed() bool { return e.Remote && e.Known && !e.Held }

// Exposures extracts every PII-classified event, resolving each against the
// discovered head list to decide whether it stayed on the machine.
func Exposures(events []ledger.Event, heads []provider.Head) []Exposure {
	local := make(map[string]bool, len(heads))
	for _, h := range heads {
		local[h.ID] = h.LocalOnly
	}

	var out []Exposure
	latest := map[string]sentEvent{} // head -> the last dispatch recorded for it
	for _, e := range events {
		if stoppedAfterRecording(e) {
			if s, ok := latest[e.Tool]; ok && s.index >= 0 && (s.secret || costCeilingReason(e)) {
				out[s.index].Refused, out[s.index].Remote = true, false
			}
			delete(latest, e.Tool)
			continue
		}
		pii := e.Classification == "pii"
		if e.Provenance != nil && e.Agent == dispatchAgent {
			s := sentEvent{index: -1, secret: e.Provenance.Sensitivity == egress.Secret.String()}
			if pii {
				s.index = len(out)
			}
			latest[e.Tool] = s
		}
		if !pii {
			continue
		}
		isLocal, known := local[e.Tool]
		refused := e.Decision == ledger.Deny
		out = append(out, Exposure{
			TS: e.TS, Agent: e.Agent, Head: e.Tool, Resource: e.Resource,
			PIITypes: e.PIITypes,
			Remote:   !isLocal && !refused, // an unknown head is not local → remote
			Known:    known,
			Refused:  refused,
			Held:     e.Decision == ledger.Ask,
		})
	}
	return out
}

const dispatchAgent = "hydra-dispatch"

// sentEvent is a dispatch the ledger let through: its place in the exposures,
// -1 when it held no personal data, and whether its payload was secret.
type sentEvent struct {
	index  int
	secret bool
}

// stoppedAfterRecording reports whether e is the egress gate or the cost ceiling
// stopping a dispatch the ledger had already recorded as allowed. Those two write
// a denial of their own, with no provenance; a policy denial carries it.
func stoppedAfterRecording(e ledger.Event) bool {
	return e.Agent == dispatchAgent && e.Decision == ledger.Deny && e.Provenance == nil &&
		!strings.HasPrefix(e.Reason, "declined by user")
}

// RemoteCount is how many exposures left the machine, including the ones
// only assumed to have, since the decision is fail-closed. ConfirmedRemote
// narrows that to the ones actually observed on a known remote head.
func RemoteCount(exps []Exposure) int {
	n := 0
	for _, e := range exps {
		if e.Remote {
			n++
		}
	}
	return n
}

// ConfirmedRemote counts exposures to a head that was discovered and is known
// not to be local-only, a leak observed rather than assumed. One a person was
// asked about is not in it.
func ConfirmedRemote(exps []Exposure) int {
	n := 0
	for _, e := range exps {
		if e.confirmed() {
			n++
		}
	}
	return n
}
