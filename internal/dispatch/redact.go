// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strings"

	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/provider"
)

// outgoing is what one head is sent. redacted says the text holds placeholders
// from the request's vault, so the answer must be restored.
type outgoing struct {
	prompt, system string
	msgs           []executor.Message
	parts          []egress.Part
	class          *policy.Classification
	redacted       bool
}

// redactOutgoing replaces every detected value with a vault placeholder. Parts
// are classified again, so the ledger and the egress gate see what leaves.
func redactOutgoing(o outgoing, v *policy.Vault, rules *egress.Rules) outgoing {
	o.prompt = policy.RedactReversible(o.prompt, v)
	o.system = policy.RedactReversible(o.system, v)
	if o.msgs != nil {
		msgs := make([]executor.Message, len(o.msgs))
		for i, m := range o.msgs {
			m.Content = policy.RedactReversible(m.Content, v)
			// Cloned: a local head later in the chain is sent the originals.
			m.ToolCalls = slices.Clone(m.ToolCalls)
			for j := range m.ToolCalls {
				fn := &m.ToolCalls[j].Function
				fn.Arguments = redactArguments(fn.Arguments, v)
			}
			msgs[i] = m
		}
		o.msgs = msgs
	}
	o.parts = redactParts(o.parts, v, rules)
	c := policy.Classify(o.prompt)
	o.class, o.redacted = &c, true
	return o
}

// redactArguments redacts a tool call's JSON arguments value by value, so what is
// sent still parses. It is always re-encoded, which undoes any escape that hid a value.
func redactArguments(args string, v *policy.Vault) string {
	out, ok := mapJSONText(args, func(key, text string) string {
		if red := policy.RedactReversible(text, v); red != text || key == "" {
			return red
		}
		// {"password": "x"} is a secret only by its key, which text does not carry.
		if !slices.Contains(policy.DetectPII(policy.Request{Prompt: key + `: "` + text + `"`}), credentialsDetector) {
			return text
		}
		return v.Placeholder(credentialsDetector, text)
	})
	if !ok {
		return policy.RedactReversible(args, v)
	}
	return out
}

// credentialsDetector is the policy detector that needs a key beside the value.
const credentialsDetector = "credentials"

// restoreArguments puts values back inside the JSON strings that hold them, so
// one with a quote or a newline in it does not break the client's parse.
func restoreArguments(args string, v *policy.Vault) (string, []string) {
	var unknown []string
	changed := false
	out, ok := mapJSONText(args, func(_, text string) string {
		restored, u := v.Restore(text)
		unknown = append(unknown, u...)
		changed = changed || restored != text
		return restored
	})
	if !ok {
		return v.Restore(args)
	}
	if !changed {
		return args, unknown
	}
	return out, unknown
}

// mapJSONText rewrites every string, object key and number in raw with f, which is
// given the object key a value sits under. A number f changes becomes a string.
func mapJSONText(raw string, f func(key, text string) string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return "", false
	}
	var walk func(key string, node any) any
	walk = func(key string, node any) any {
		switch n := node.(type) {
		case string:
			return f(key, n)
		case json.Number:
			if s := f(key, n.String()); s != n.String() {
				return s
			}
		case []any:
			for i := range n {
				n[i] = walk(key, n[i])
			}
		case map[string]any:
			out := make(map[string]any, len(n))
			// Sorted, so placeholder numbers do not depend on map order.
			for _, k := range slices.Sorted(maps.Keys(n)) {
				out[f("", k)] = walk(k, n[k])
			}
			return out
		}
		return node
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // or the head reads \u003c\u003cEMAIL_1
	if err := enc.Encode(walk("", root)); err != nil {
		return "", false
	}
	return strings.TrimSuffix(b.String(), "\n"), true
}

// redactParts is parts as a hosted head would be sent them, classified again.
func redactParts(parts []egress.Part, v *policy.Vault, rules *egress.Rules) []egress.Part {
	out := make([]egress.Part, len(parts))
	for i, p := range parts {
		if p.Content != "" {
			p = rules.ClassifyPart(egress.Part{
				Content: policy.RedactReversible(p.Content, v), Source: p.Source, Origin: p.Origin,
			})
		}
		out[i] = p
	}
	return out
}

// restoreResponse puts the vault's values back into the answer and any tool
// call arguments. It returns the placeholders the head made up, and why the
// answer could not use a value it was given as a placeholder ("" when it could).
func restoreResponse(resp *executor.Response, v *policy.Vault) ([]string, string) {
	miss := cannotSee(resp.Output, v.Keys())
	var unknown []string
	resp.Output, unknown = v.Restore(resp.Output)
	for i := range resp.ToolCalls {
		var u []string
		resp.ToolCalls[i].Function.Arguments, u = restoreArguments(resp.ToolCalls[i].Function.Arguments, v)
		unknown = append(unknown, u...)
	}
	if miss == "" && len(unknown) > 0 {
		miss = "the answer names " + strings.Join(unknown, ", ") + ", which Hydra never issued"
	}
	return unknown, miss
}

// cannotSeePhrases are how a model says a placeholder hid what it needed.
var cannotSeePhrases = []string{
	"cannot see", "can't see", "can not see", "unable to see", "not able to see",
	"cannot tell", "can't tell", "cannot determine", "can't determine",
	"redacted", "placeholder", "masked", "no way to know",
}

// cannotSee finds a sentence that names one of keys and says it cannot be read.
func cannotSee(answer string, keys []string) string {
	for _, sentence := range strings.FieldsFunc(answer, func(r rune) bool {
		return r == '.' || r == '!' || r == '?' || r == '\n'
	}) {
		low := strings.ToLower(sentence)
		for _, k := range keys {
			if !strings.Contains(low, strings.ToLower(k)) {
				continue
			}
			for _, p := range cannotSeePhrases {
				if strings.Contains(low, p) {
					return "the answer says it cannot use <<" + k + ">>"
				}
			}
		}
	}
	return ""
}

// rerunLocal asks a local head the original request, when a hosted answer
// needed a value it only saw as a placeholder (#1884). A stream already sent
// cannot be taken back, so a streamed request is not rerun.
func (d *Dispatcher) rerunLocal(ctx context.Context, prompt string, opts Options, why string) (*Result, bool) {
	if opts.OnStream != nil {
		return nil, false
	}
	opts.LocalOnly, opts.Redact, opts.RedactNames, opts.Vault, opts.Head, opts.TaskID = true, false, false, nil, "", ""
	r, err := d.Dispatch(ctx, prompt, opts)
	if err != nil {
		log.Printf("redaction: %s, and no local head could rerun it: %v", why, err)
		return nil, false
	}
	r.RedactionMiss = why
	return r, true
}

// recordRestored files how many placeholders went back into one head's answer,
// beside the exec event that recorded what it was sent.
func recordRestored(h provider.Head, runID string, n int) {
	_ = ledger.Record(ledger.DefaultPath(), ledger.Event{
		Agent: "hydra-dispatch", Tool: h.ID, Action: ledger.Read,
		Resource: "response", Decision: ledger.Allow,
		Reason:     "placeholders restored on this machine",
		Provenance: &ledger.EventProvenance{RunID: runID, Provider: h.Provider, Restored: n},
	})
}
