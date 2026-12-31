// SPDX-License-Identifier: MIT

// Package ledger is Hydra's local MCP accountability ledger: an append-only
// record of what every agent was allowed to touch and did. A policy gate decides
// allow/deny for each tool/resource access and writes the decision to the ledger,
// so there is always a local, queryable trail, the accountability half of
// multi-model safety.
package ledger

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ankit373/hydra/internal/glob"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/store"
	"github.com/ankit373/hydra/internal/util"
)

// Action is the kind of access an agent attempts against a resource.
type Action string

const (
	Read    Action = "read"
	Write   Action = "write"
	Exec    Action = "exec"
	Network Action = "network"
)

// Decision is the gate's verdict.
type Decision string

const (
	Allow Decision = "allow"
	Deny  Decision = "deny"

	// Ask means the access needs a human's confirmation before it happens: not
	// permitted, not refused, pending. It is never a fallback, only an explicit
	// rule match produces it, because a failure path that returned Ask would
	// turn a policy bug into a prompt instead of a block (#580).
	//
	// Callers must treat it as "do not proceed". Every gate here admits only
	// Allow, so an unanswered Ask can never read as consent.
	Ask Decision = "ask"
)

// ParseAction normalizes and validates an action string. Matching is exact, so
// an unrecognized or differently-cased value would silently miss every
// action-scoped rule and fall through to the default, hence a hard error
// rather than a best-effort coercion.
func ParseAction(s string) (Action, error) {
	switch a := Action(strings.ToLower(strings.TrimSpace(s))); a {
	case Read, Write, Exec, Network:
		return a, nil
	case "":
		return "", fmt.Errorf("action is required (read|write|exec|network)")
	default:
		return "", fmt.Errorf("unknown action %q (want read|write|exec|network)", s)
	}
}

// ParseDecision normalizes and validates a decision string. An unrecognized
// value is rejected because callers gate on the exact value: a decision of
// "DENY" or "block" would print like a denial while comparing unequal to Deny.
func ParseDecision(s string) (Decision, error) {
	switch d := Decision(strings.ToLower(strings.TrimSpace(s))); d {
	case Allow, Deny, Ask:
		return d, nil
	case "":
		return "", fmt.Errorf("decision is required (allow|deny|ask)")
	default:
		return "", fmt.Errorf("unknown decision %q (want allow|deny|ask)", s)
	}
}

// NormalizeClassification lowercases a data-sensitivity tag so a caller that
// declares "PII" cannot slip past a rule written as "pii".
func NormalizeClassification(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Event is one recorded access attempt.
type Event struct {
	TS       string   `json:"ts"`
	Agent    string   `json:"agent"`
	Tool     string   `json:"tool"`
	Resource string   `json:"resource"`
	Action   Action   `json:"action"`
	Decision Decision `json:"decision"`
	Reason   string   `json:"reason,omitempty"`

	// ParametersHash binds this decision to the exact parameters it was made
	// for (HashParams), tamper-evidence between an access decision and the
	// parameters actually used at execution time.
	ParametersHash string `json:"parameters_hash,omitempty"`
	// Classification is the data-sensitivity tag this access was evaluated
	// under (e.g. "pii"). Empty means unclassified.
	Classification string `json:"classification,omitempty"`
	// PIITypes names the specific detectors that matched (e.g. "aws access
	// key id", "email"), when Classification is "pii". Kept separate from
	// Classification rather than encoded into it because Classification is a
	// policy *matching* key (see Rule.matches), folding the type in would
	// silently stop every existing {"classification":"pii"} rule matching.
	PIITypes []string `json:"pii_types,omitempty"`

	// Flagged is true when Content matched a heuristic prompt-injection
	// marker (policy.ContainsInjectionMarkers). A non-blocking audit signal,
	// it does not itself cause Deny. See FlagReason for which phrase matched.
	Flagged bool `json:"flagged,omitempty"`
	// FlagReason is the specific heuristic that matched, when Flagged is true.
	FlagReason string `json:"flag_reason,omitempty"`

	// PrevHash is the previous event's Hash, and Hash is sha256 of this event
	// (PrevHash set, Hash cleared), a local hash chain, so an edited or
	// deleted line breaks the link and VerifyChain can detect it. Both empty
	// means this event predates the feature ("unchained"), not tampered.
	PrevHash string `json:"prev_hash,omitempty"`
	Hash     string `json:"hash,omitempty"`

	// Config is the deployment-identity breadcrumb (config.Breadcrumb) in
	// effect when this event was recorded, ties the event to the exact
	// routing rules that were live.
	Config string `json:"config,omitempty"`

	// Provenance is what a dispatch's payload was assembled from and where it
	// went. Nil on every other kind of event.
	Provenance *EventProvenance `json:"provenance,omitempty"`
}

// EventProvenance answers what a run touched and where it sent it.
//
// The ledger could not answer either. On the first machine it ran on it held
// 828 events, every one of them action=exec, recording which head ran and
// nothing about what went into the payload. That is precisely the question a
// trifecta audit asks, so the report had no data to stand on (#741).
type EventProvenance struct {
	// Sources names the provenance kinds carried, deduped and ordered:
	// user, file, head, mcp, web, env.
	Sources []string `json:"sources,omitempty"`
	// Origins names the files and heads the payload was assembled from, the
	// "what private data did this touch" half of the audit.
	Origins []string `json:"origins,omitempty"`
	// Sensitivity is the payload's classification: public, internal, secret.
	Sensitivity string `json:"sensitivity,omitempty"`
	// Sink is where it went. "local" never left the machine, "remote" did.
	Sink string `json:"sink,omitempty"`

	// RunID ties the event to a run, and Provider names who received it.
	RunID    string `json:"run_id,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Redacted counts the values sent as placeholders, per detector kind:
	// counts only, never values or hashes of them. Restored is how many
	// placeholders were put back into the answer (#1885).
	Redacted map[string]int `json:"redacted,omitempty"`
	Restored int            `json:"restored,omitempty"`
	// NamePass says whether a local model marked names first, and if not why.
	NamePass string `json:"name_pass,omitempty"`
}

// maxProvenanceItems bounds Sources and Origins. A payload assembled from
// hundreds of files is ordinary for a parallel batch, and an unbounded list
// would let one event dwarf the log it lives in. Truncation appends a count
// rather than dropping quietly, since a silently short list reads as a
// complete one.
const maxProvenanceItems = 32

func (p *EventProvenance) sanitize() *EventProvenance {
	if p == nil {
		return nil
	}
	out := *p
	out.Sources = safeList(p.Sources)
	out.Origins = safeList(p.Origins)
	out.Sensitivity = SafeText(p.Sensitivity)
	out.Sink = SafeText(p.Sink)
	out.RunID = SafeText(p.RunID)
	out.Provider = SafeText(p.Provider)
	out.NamePass = SafeText(p.NamePass)
	if len(p.Redacted) > 0 {
		out.Redacted = make(map[string]int, len(p.Redacted))
		for k, n := range p.Redacted {
			out.Redacted[SafeText(k)] += n
		}
	}
	return &out
}

func safeList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	n := min(len(in), maxProvenanceItems)
	out := make([]string, 0, n+1)
	for _, s := range in[:n] {
		out = append(out, SafeText(s))
	}
	if len(in) > n {
		out = append(out, fmt.Sprintf("... +%d more", len(in)-n))
	}
	return out
}

// maxFieldLen bounds an identity field. The value that prompted this was a
// captured progress line, not a name, and no real agent or tool needs more.
const maxFieldLen = 256

// SafeText strips control characters from a value that will be recorded or
// displayed as an identity.
//
// A real ledger on a real machine held a tool name of
// "gpt\x1b[2K\r  VERDICT  OK  no findings", captured terminal output complete
// with an erase-line escape. Printed into a report that is read in a terminal,
// ESC[2K\r erases the line and returns the carriage, so the value can hide the
// findings around it. An accountability record that can rewrite its own
// presentation is not one (#688 QA).
func SafeText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f: // C0 and DEL
			b.WriteByte(' ')
		case r >= 0x80 && r <= 0x9f: // C1, where ESC-less escapes live
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) <= maxFieldLen {
		return out
	}
	// Half a character is stored as another one, and the event read back then
	// fails its own hash (#2357).
	n := maxFieldLen
	for !utf8.RuneStart(out[n]) {
		n--
	}
	return out[:n] + "…"
}

// sanitize cleans every field an event carries that is rendered as text.
// Applied in Record, before the hash is computed, so the stored value and the
// hashed value are the same thing.
func (e Event) sanitize() Event {
	e.Agent = SafeText(e.Agent)
	e.Tool = SafeText(e.Tool)
	e.Resource = SafeText(e.Resource)
	e.Reason = SafeText(e.Reason)
	e.FlagReason = SafeText(e.FlagReason)
	e.Provenance = e.Provenance.sanitize()
	return e
}

// HashParams returns a SHA256 hex hash of params, for tamper-evident binding
// between an access decision and the parameters actually used at execution
// time. Go's json.Marshal sorts map[string]any keys, so this is canonical
// regardless of map iteration order.
//
// Scope: the hash covers the parameters ONLY, not the tool, resource, or
// action. Two approvals with identical parameters for different resources
// therefore share a hash, so a verifier must match the tool/resource itself
// (see LatestBound) rather than treating a hash match as proof of which
// operation was approved.
//
// Decode JSON parameters with DecodeParams, not a plain json.Unmarshal: that
// keeps numbers as json.Number so their exact literal is hashed. Decoding into
// a bare any turns every number into a float64, which silently collapses
// integers above 2^53, 1000000000000000001 and ...002 would share a hash.
func HashParams(params map[string]any) (string, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// DecodeParams parses a JSON object of invocation parameters, preserving each
// number's exact literal (json.Number) so HashParams cannot collide two
// different large integers through float64 rounding. A JSON `null` decodes to
// a nil map, meaning "no parameters supplied".
func DecodeParams(raw string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var params map[string]any
	if err := dec.Decode(&params); err != nil {
		return nil, err
	}
	return params, nil
}

// VerifyParams reports whether params match a previously recorded hash, the
// check to run at execution time to detect tampering between an approval and
// its use (e.g. once decision and execution can happen on different
// machines/agents).
func VerifyParams(params map[string]any, hash string) (bool, error) {
	got, err := HashParams(params)
	if err != nil {
		return false, err
	}
	return got == hash, nil
}

// LatestBound returns the most recent *allowed* event for a tool/resource that
// carries a parameters hash, the approval that execution-time params should be
// verified against. An empty tool or resource matches any.
//
// Only Allow events qualify: a denied attempt is recorded with the parameters
// it was refused for, and treating that as an approval would let a verifier
// confirm exactly the parameters the gate just rejected.
func LatestBound(events []Event, tool, resource string) (Event, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.ParametersHash == "" || e.Decision != Allow {
			continue
		}
		if fieldMatch(tool, e.Tool) && fieldMatch(resource, e.Resource) {
			return e, true
		}
	}
	return Event{}, false
}

// DefaultPath is where the ledger lives (~/.hydra/mcp_ledger.jsonl).
func DefaultPath() string {
	return filepath.Join(config.Dir(), "mcp_ledger.jsonl")
}

// Record appends one event, stamping TS and Config (best-effort) if blank.
// The chainhash read-modify-write is guarded by an OS-level advisory lock
// (chainLock), an in-process mutex alone can't stop two `hyctl` processes
// from forking the hash chain.
func Record(path string, e Event) error {
	// Agent/Tool/Resource are supplied by whatever's on the other end of an MCP
	// call, a local tool or a misbehaving agent, and every consumer (log,
	// report, the TUI Security view) prints them. Sanitising once here, at the
	// only place an event enters the ledger, makes every consumer safe by
	// construction instead of each renderer needing its own escape-stripping (#500).
	e.Agent = util.SafeTerminal(e.Agent)
	e.Tool = util.SafeTerminal(e.Tool)
	e.Resource = util.SafeTerminal(e.Resource)

	if e.TS == "" {
		e.TS = time.Now().UTC().Format(time.RFC3339)
	}
	if e.Config == "" {
		if bc, err := config.Breadcrumb(); err == nil {
			e.Config = bc
		}
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := util.Lock(util.LockPath(path))
	if err != nil {
		return err
	}
	defer lock.Unlock()

	e = e.sanitize()
	if e.PrevHash == "" {
		e.PrevHash = readChainHash(chainHashPath(path))
	}
	e.Hash = hashEvent(e)

	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := store.AppendHeld(path, raw); err != nil {
		return err
	}
	// Best-effort: a failed chainhash write costs the next Record a fresh
	// chain start (reported as a false break at verify time, never a false
	// all-clear) rather than failing the access decision it was recording.
	_ = writeChainHash(chainHashPath(path), e.Hash)
	return nil
}

// hashEvent computes e's chain hash: sha256 of e's canonical JSON with Hash
// cleared (PrevHash, being an ordinary field, is covered by the same hash,
// no separate prefix needed). Event holds only strings and typed strings, so
// json.Marshal cannot fail here.
func hashEvent(e Event) string {
	e.Hash = ""
	raw, _ := json.Marshal(e)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func chainHashPath(ledgerPath string) string { return ledgerPath + ".chainhash" }

func readChainHash(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// writeChainHash does not flush. The ledger line is not flushed either, and an
// anchor that outlived its line in a power cut would read as tampering.
func writeChainHash(path, hash string) error {
	return os.WriteFile(path, []byte(hash+"\n"), 0o600)
}

// ChainResult is VerifyChain's report.
type ChainResult struct {
	// Chained is the number of events that carry a hash (post-migration).
	Chained int `json:"chained"`
	// Unchained is the number of events with no hash, they predate this
	// feature, not tampered.
	Unchained int  `json:"unchained"`
	Intact    bool `json:"intact"`
	// BrokenAt is the index into the events slice VerifyChain read, of the
	// first event whose hash doesn't match, 0 when Intact.
	BrokenAt int `json:"broken_at,omitempty"`

	// Truncated is true when the sidecar anchor names a hash that appears
	// nowhere in the log: the event it recorded has been removed. Deleting
	// the *tail* of the log leaves every surviving PrevHash link valid, so
	// the walk alone cannot see it, the anchor is the only witness.
	Truncated bool `json:"truncated,omitempty"`
	// AnchorStale is true when the anchor matches an event that is not the
	// last one. Nothing was removed; a best-effort writeChainHash simply did
	// not land. Reported, but not tampering.
	AnchorStale bool `json:"anchor_stale,omitempty"`
	// AnchorMissing is true when there is no sidecar to verify against, so
	// truncation cannot be ruled out either way. Never reported as intact.
	AnchorMissing bool `json:"anchor_missing,omitempty"`

	// Restarts counts chained events that carry no PrevHash, each of which
	// begins a fresh segment. Record leaves PrevHash empty whenever the
	// sidecar anchor is unreadable, so this is an ordinary consequence of a
	// best-effort write, not evidence of tampering (#688 QA).
	Restarts int `json:"restarts,omitempty"`

	// Forks counts events whose PrevHash names an earlier event that is still
	// in the log, rather than the immediately preceding one. Two concurrent
	// Record calls that read the anchor before either wrote it both link to
	// the same predecessor; nothing was removed or altered.
	Forks int `json:"forks,omitempty"`
}

// VerifyChain walks path's events in order, recomputing each chained event's
// hash and confirming it links to the one before it. An event with no Hash is
// treated as pre-migration and excluded from verification, not flagged
// broken, the chain only covers events recorded since this feature shipped.
func VerifyChain(path string) (ChainResult, error) {
	events, _, err := LoadCounted(path)
	if err != nil {
		return ChainResult{}, err
	}
	return VerifyChainEvents(events, path), nil
}

// VerifyChainEvents is VerifyChain for a caller that already loaded events
// (e.g. security.Build, which loads the ledger once for its own report and
// would otherwise pay for a second full read+parse of the identical file just
// to verify it). path is still needed to look up the sidecar chain-hash
// anchor, which lives alongside the ledger file, not inside it.
func VerifyChainEvents(events []Event, path string) ChainResult {
	res := ChainResult{Intact: true}
	prevHash := ""
	chainStarted := false
	seen := map[string]bool{}
	for i, e := range events {
		if e.Hash == "" {
			res.Unchained++
			continue
		}
		res.Chained++
		seen[e.Hash] = true
		broken := hashEvent(e) != e.Hash
		switch {
		case !chainStarted:
			// Nothing to link to yet.
		case e.PrevHash == "":
			// A fresh segment, not a break. Record writes PrevHash from the
			// sidecar anchor and leaves it empty when that read fails, so an
			// unlinked event is the documented outcome of a best-effort write.
			// Safe to allow: PrevHash is covered by the event's own Hash, so
			// stripping one to hide a deletion fails the hash check above.
			res.Restarts++
		case e.PrevHash != prevHash && seen[e.PrevHash]:
			// A fork: this event links to an earlier event that is still
			// present, which is what two concurrent appends produce. A
			// deletion cannot look like this, because the record it removed
			// is by definition no longer in the log, and an attacker cannot
			// re-point the link without breaking this event's own hash.
			res.Forks++
		case e.PrevHash != prevHash:
			broken = true
		}
		if broken && res.Intact {
			res.Intact = false
			res.BrokenAt = i
		}
		prevHash = e.Hash
		chainStarted = true
	}

	// The walk above can only detect edits and deletions from the middle,
	// both of which break a PrevHash link. Deleting the tail leaves the
	// survivors perfectly self-consistent, so it needs an external witness,
	// the sidecar anchor Record maintains on every append.
	anchor := readChainHash(chainHashPath(path))
	switch {
	case anchor == "":
		// Nothing to check against: either pre-migration, or the anchor was
		// removed along with the events. Not provably intact either way.
		if res.Chained > 0 {
			res.AnchorMissing = true
		}
	case anchor == prevHash:
		// Healthy: the anchor names the last event still present.
	case seen[anchor]:
		// The anchored event is still in the log but is not the last one, so
		// nothing was removed, a writeChainHash simply failed (it is
		// best-effort by design). Report it; do not cry tampering.
		res.AnchorStale = true
	default:
		// The anchor names an event that is no longer anywhere in the log.
		// It was recorded and is now gone.
		res.Truncated = true
		res.Intact = false
	}
	return res
}

// Load reads all events; a missing ledger yields no events. Unparseable lines
// are skipped, use LoadCounted when the caller needs to report them.
func Load(path string) ([]Event, error) {
	events, _, err := LoadCounted(path)
	return events, err
}

// LoadCounted is Load plus the number of unparseable lines skipped. An
// append-only accountability ledger that silently discards records is a
// contradiction, and a truncated tail (a crash mid-write) would otherwise
// make verification fall back to an older approval with no indication, so
// callers should surface a non-zero count.
func LoadCounted(path string) ([]Event, int, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()

	var events []Event
	var skipped int
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			skipped++
			continue
		}
		events = append(events, e)
	}
	return events, skipped, sc.Err()
}

// Rule is one allow/deny rule. Empty fields (and "*") match anything; Resource
// is matched as a glob (path.Match semantics via filepath.Match).
//
// Note that filepath.Match's `*` does NOT cross a path separator, and there is
// no recursive `**`: a rule for "/etc/*" matches "/etc/passwd" but not
// "/etc/ssh/sshd_config". Deny rules intended to cover a subtree must enumerate
// each depth (or match on a prefix-free resource naming scheme).
type Rule struct {
	Agent          string   `json:"agent,omitempty"`
	Tool           string   `json:"tool,omitempty"`
	Resource       string   `json:"resource,omitempty"`
	Action         Action   `json:"action,omitempty"`
	Classification string   `json:"classification,omitempty"`
	Decision       Decision `json:"decision"`

	// Framework optionally tags which recognized security framework category
	// this rule covers (e.g. "owasp:llm06", "atlas:ai-ml-attack-staging"),
	// freeform, normalized like Classification. Purely a label for
	// FrameworksCovered's coverage report: it plays no part in Decide's
	// matching, since an access attempt carries no "framework" of its own.
	Framework string `json:"framework,omitempty"`
}

// Policy is an ordered rule set with a default decision. First matching rule wins.
type Policy struct {
	Rules   []Rule   `json:"rules"`
	Default Decision `json:"default"`
}

// Decide evaluates an access against the policy, returning the decision and a
// human-readable reason. A zero Default is treated as Allow (Hydra records
// everything but blocks nothing unless a rule says so). classification is the
// data-sensitivity tag for this access ("" if unclassified or not applicable).
func (p Policy) Decide(agent, tool, resource string, action Action, classification string) (Decision, string) {
	for i, r := range p.Rules {
		if r.matches(agent, tool, resource, action, classification) {
			return r.Decision, fmt.Sprintf("rule %d (%s %s/%s%s)", i, r.Decision,
				ruleOr(r.Tool), ruleOr(r.Resource), ClassificationSuffix(r.Classification))
		}
	}
	def := p.Default
	if def == "" {
		def = Allow
	}
	return def, "default"
}

func (r Rule) matches(agent, tool, resource string, action Action, classification string) bool {
	return fieldMatch(r.Agent, agent) &&
		fieldMatch(r.Tool, tool) &&
		globMatch(r.Resource, resource) &&
		(r.Action == "" || r.Action == action) &&
		fieldMatch(r.Classification, classification)
}

// fieldMatch: empty or "*" matches anything; otherwise exact.
func fieldMatch(pattern, v string) bool {
	return pattern == "" || pattern == "*" || pattern == v
}

// globMatch: empty or "*" matches anything; otherwise filepath.Match glob. A
// malformed pattern falls back to exact comparison rather than erroring.
// globMatch delegates to the shared dialect. It used filepath.Match, which has
// no "**" and whose separator is "\" on Windows, so "/repo/*" matched one
// level on Unix and arbitrarily deep on Windows, and a "**/secrets/**" rule
// copied from workspace.yaml matched nothing at all (#310).
func globMatch(pattern, v string) bool { return glob.Match(pattern, v) }

func ruleOr(s string) string {
	if s == "" {
		return "*"
	}
	return s
}

// ClassificationSuffix renders a rule's classification scope as " [pii]", and
// nothing when the rule matches any classification. One derivation, so a
// recorded reason and the policy audit cannot disagree about a rule's reach.
func ClassificationSuffix(classification string) string {
	if classification == "" {
		return ""
	}
	return " [" + classification + "]"
}

// DefaultPolicyPath is where the access policy lives (~/.hydra/mcp_policy.json).
func DefaultPolicyPath() string {
	return filepath.Join(config.Dir(), "mcp_policy.json")
}

// policyCacheEntry is one path's last-loaded policy, tagged with the file
// state it was loaded from.
type policyCacheEntry struct {
	policy  Policy
	err     error
	modTime time.Time
	size    int64
}

var (
	policyCacheMu sync.Mutex
	policyCache   = map[string]policyCacheEntry{}
)

// LoadPolicy reads a policy file. A missing file yields DefaultPolicy, the same
// rules EnsurePolicy would have written there, so the gate does not depend on
// a file existing to refuse what Hydra can already prove (#836).
//
// The parsed result is cached per path, keyed on the file's mtime+size, a
// dispatch fallback loop or a swarm fan-out checks the same content against
// several candidate heads in quick succession, and without this every one of
// them re-reads and re-parses the identical policy file from disk. An
// os.Stat is far cheaper than that, and any real edit to the file (different
// mtime or size) invalidates the cache immediately.
func LoadPolicy(path string) (Policy, error) {
	info, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return DefaultPolicy(), nil
		}
		// Stat failed for a reason other than "missing" (permissions, etc.),
		// fall through to the real read, which will surface the same error.
	} else {
		policyCacheMu.Lock()
		if cached, ok := policyCache[path]; ok && cached.modTime.Equal(info.ModTime()) && cached.size == info.Size() {
			policyCacheMu.Unlock()
			return cached.policy, cached.err
		}
		policyCacheMu.Unlock()
	}

	p, err := loadPolicyUncached(path)
	if statErr == nil {
		policyCacheMu.Lock()
		policyCache[path] = policyCacheEntry{policy: p, err: err, modTime: info.ModTime(), size: info.Size()}
		policyCacheMu.Unlock()
	}
	return p, err
}

func loadPolicyUncached(path string) (Policy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultPolicy(), nil
		}
		return Policy{}, err
	}
	var p Policy
	if err := json.Unmarshal(raw, &p); err != nil {
		return Policy{}, err
	}
	if p.Default == "" {
		p.Default = Allow
	}
	if err := p.validate(); err != nil {
		return Policy{}, fmt.Errorf("policy %s: %w", path, err)
	}
	return p, nil
}

// validate normalizes and checks every rule. A policy is rejected rather than
// partially honored: a rule whose decision or action does not parse can never
// match (or can never deny), so loading it would silently weaken the gate,
// a default-deny posture written as "DENY" would void entirely.
func (p *Policy) validate() error {
	d, err := ParseDecision(string(p.Default))
	if err != nil {
		return fmt.Errorf("default: %w", err)
	}
	p.Default = d

	for i := range p.Rules {
		r := &p.Rules[i]
		d, err := ParseDecision(string(r.Decision))
		if err != nil {
			return fmt.Errorf("rule %d: %w", i, err)
		}
		r.Decision = d
		if r.Action != "" {
			a, err := ParseAction(string(r.Action))
			if err != nil {
				return fmt.Errorf("rule %d: %w", i, err)
			}
			r.Action = a
		}
		// A malformed glob can never match, so globMatch falls back to exact
		// comparison, meaning a typo'd deny rule silently permits everything
		// it was written to block. Reject it at load instead.
		if _, err := filepath.Match(r.Resource, ""); err != nil {
			return fmt.Errorf("rule %d: invalid resource pattern %q: %w", i, r.Resource, err)
		}
		r.Classification = NormalizeClassification(r.Classification)
		r.Framework = NormalizeClassification(r.Framework)
	}
	return nil
}

// FrameworksCovered returns the distinct, non-empty Framework tags present
// across p's rules, sorted, hyctl security's coverage list: which
// recognized categories (e.g. "owasp:llm06", "atlas:ai-ml-attack-staging")
// have at least one rule, versus which don't. Never a manufactured score,
// only what a user has actually tagged and configured.
func (p Policy) FrameworksCovered() []string {
	seen := map[string]bool{}
	for _, r := range p.Rules {
		if r.Framework != "" {
			seen[r.Framework] = true
		}
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// CheckRequest describes one access-check request: what's being accessed, by
// whom, with what parameters, and (optionally) its data classification.
type CheckRequest struct {
	Agent    string
	Tool     string
	Resource string
	Action   Action

	// Params is hashed (HashParams) and recorded as Event.ParametersHash,
	// binding this decision to the exact parameters it was made for. A non-nil
	// but empty map still binds (a no-argument invocation is a real, verifiable
	// operation); only nil means "no parameters supplied".
	Params map[string]any

	// Classification is the data-sensitivity tag (e.g. "pii"). If Classified is
	// false and Content is non-empty, it is derived via policy.DetectPII(Content).
	Classification string
	// PIITypes accompanies a caller-supplied Classification (Classified=true),
	// the specific detectors that matched, preserved for the recorded Event
	// instead of being silently dropped because detection was skipped.
	PIITypes []string
	// FlagReason is the injection-marker reason. If Classified is false and
	// Content is non-empty, it is derived via policy.InjectionMarker(Content).
	FlagReason string
	// Classified marks Classification/PIITypes/FlagReason as Content's final
	// verdict, even when all three are zero-value ("checked, and it's clean").
	// Set via policy.Classify so a caller trying several candidates against the
	// same content classifies it once instead of once per candidate.
	Classified bool
	Content    string

	// Provenance is what the payload was assembled from and where it is going,
	// recorded onto the Event so the ledger can answer a trifecta audit.
	Provenance *EventProvenance
}

// detectPII and injectionMarker indirect policy's detectors through package
// variables, mirrors swarm's executorFor, so a test can count calls without
// a live regex scan on every one of them.
var (
	detectPII       = policy.DetectPII
	injectionMarker = policy.InjectionMarker
)

// Check evaluates the policy AND records the resulting event to the ledger,
// the accountability gate. It returns the decision.
//
// Check fails closed: if the request's parameters cannot be hashed, it returns
// Deny (and records that denial) rather than a zero Decision.
//
// Callers must gate on `decision != Allow`, not `== Deny`. Deny is no longer
// the only verdict that withholds permission, Ask does too, so testing for
// Deny alone would let a pending question through as if it were approval.
func Check(path string, p Policy, req CheckRequest) (Decision, error) {
	classification := NormalizeClassification(req.Classification)
	piiTypes := req.PIITypes
	if !req.Classified && classification == "" && req.Content != "" {
		if piiTypes = detectPII(policy.Request{Prompt: req.Content}); len(piiTypes) > 0 {
			classification = "pii"
		}
	}

	flagReason := req.FlagReason
	if !req.Classified && flagReason == "" && req.Content != "" {
		if reason, ok := injectionMarker(policy.Request{Prompt: req.Content}); ok {
			flagReason = reason
		}
	}
	flagged := flagReason != ""

	var hash string
	if req.Params != nil {
		h, err := HashParams(req.Params)
		if err != nil {
			// Unhashable params cannot be bound to a decision, so the access is
			// denied, and the denial is itself recorded for accountability.
			_ = Record(path, Event{
				Agent: req.Agent, Tool: req.Tool, Resource: req.Resource,
				Action: req.Action, Decision: Deny, Classification: classification,
				PIITypes: piiTypes, Flagged: flagged, FlagReason: flagReason,
				Reason: "unhashable parameters: " + err.Error(),
			})
			return Deny, err
		}
		hash = h
	}

	decision, reason := p.Decide(req.Agent, req.Tool, req.Resource, req.Action, classification)
	err := Record(path, Event{
		Agent: req.Agent, Tool: req.Tool, Resource: req.Resource,
		Action: req.Action, Decision: decision, Reason: reason,
		ParametersHash: hash, Classification: classification, PIITypes: piiTypes,
		Flagged: flagged, FlagReason: flagReason, Provenance: req.Provenance,
	})
	return decision, err
}

// CheckAndRecordDispatch is the automatic-dispatch-path counterpart to the
// manual `hyctl mcp check`: it loads the default policy, evaluates one head
// call as a tool/resource access (Action=Exec), and records the decision,
// so a real dispatch produces a ledger event without anyone invoking
// `hyctl mcp` by hand. Default (no rules configured) policy is Allow, so this
// only changes behavior for an install that has deliberately configured a
// deny rule.
//
// class is content's already-computed classification (policy.Classify), pass
// the same one for every candidate head tried against this content so Check
// never re-runs DetectPII/InjectionMarker per candidate. Pass nil to let Check
// derive it itself.
// Dispatch is one dispatch's access check. A struct rather than positional
// arguments because it grew past the point where a reader could tell which
// string was which, and CheckRequest beside it already sets the house style.
type Dispatch struct {
	Agent    string
	HeadID   string
	Resource string
	Content  string
	Class    *policy.Classification
	// Provenance is what the payload was assembled from and where it goes.
	Provenance *EventProvenance
}

func CheckAndRecordDispatch(d Dispatch) (Decision, error) {
	// LoadPolicy is itself mtime-cached, so a fallback loop or fan-out calling
	// this once per candidate head for the same content no longer re-reads
	// and re-parses the identical policy file from disk each time.
	pol, err := LoadPolicy(DefaultPolicyPath())
	if err != nil {
		return "", err
	}
	req := CheckRequest{
		Agent: d.Agent, Tool: d.HeadID, Resource: d.Resource,
		Action: Exec, Content: d.Content, Provenance: d.Provenance,
	}
	if d.Class != nil {
		req.Classified = true
		req.PIITypes = d.Class.PIITypes
		req.FlagReason = d.Class.FlagReason
		if d.Class.PII {
			req.Classification = "pii"
		}
	}
	return Check(DefaultPath(), pol, req)
}

// Summary is the aggregate accountability report.
type Summary struct {
	Total   int `json:"total"`
	Allowed int `json:"allowed"`
	Denied  int `json:"denied"`
	// Asked counts the Ask verdict: permission withheld pending a human.
	// Counted because Total - Allowed - Denied read as unexplained, and the
	// events it hid are the ones somebody is waiting on (#1169).
	Asked   int            `json:"asked"`
	Flagged int            `json:"flagged"`
	ByAgent map[string]int `json:"by_agent"`
	ByTool  map[string]int `json:"by_tool"`
}

// Summarize aggregates events for `hyctl mcp report`.
func Summarize(events []Event) Summary {
	s := Summary{ByAgent: map[string]int{}, ByTool: map[string]int{}}
	for _, e := range events {
		s.Total++
		switch e.Decision {
		case Allow:
			s.Allowed++
		case Deny:
			s.Denied++
		case Ask:
			s.Asked++
		}
		if e.Flagged {
			s.Flagged++
		}
		s.ByAgent[e.Agent]++
		s.ByTool[e.Tool]++
	}
	return s
}

// Filter returns events matching a non-empty agent and/or only those whose
// decision withheld permission. Withheld is Deny and Ask both: each stopped
// the access, and the operator asking what Hydra stopped needs the pending
// ones most, since they are the ones waiting on them (#1169).
func Filter(events []Event, agent string, withheldOnly bool) []Event {
	var out []Event
	for _, e := range events {
		if agent != "" && e.Agent != agent {
			continue
		}
		if withheldOnly && e.Decision != Deny && e.Decision != Ask {
			continue
		}
		out = append(out, e)
	}
	return out
}

// HeadRisk is one head's denied/flagged activity, the "top-N riskiest
// entity" panel a security dashboard reports on.
type HeadRisk struct {
	Head    string `json:"head"`
	Denied  int    `json:"denied"`
	Flagged int    `json:"flagged"`
}

// ByHeadRisk groups denied and flagged counts by Tool (head), sorted by
// denied+flagged descending then Head ascending. Heads with neither are
// omitted, this is a risk list, not a full inventory.
func ByHeadRisk(events []Event) []HeadRisk {
	type acc struct{ denied, flagged int }
	byHead := map[string]*acc{}
	for _, e := range events {
		if e.Decision != Deny && !e.Flagged {
			continue
		}
		a, ok := byHead[e.Tool]
		if !ok {
			a = &acc{}
			byHead[e.Tool] = a
		}
		if e.Decision == Deny {
			a.denied++
		}
		if e.Flagged {
			a.flagged++
		}
	}
	out := make([]HeadRisk, 0, len(byHead))
	for head, a := range byHead {
		// Events recorded before Record sanitized are still in the log and
		// cannot be rewritten without invalidating their hashes, so the value
		// is cleaned on the way out too.
		out = append(out, HeadRisk{Head: SafeText(head), Denied: a.denied, Flagged: a.flagged})
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := out[i].Denied+out[i].Flagged, out[j].Denied+out[j].Flagged
		if ri != rj {
			return ri > rj
		}
		return out[i].Head < out[j].Head
	})
	return out
}

// DayRisk is one day's denied/flagged activity, the trend a WAF-style
// "blocked over time" panel is built from.
type DayRisk struct {
	Date    string `json:"date"`
	Denied  int    `json:"denied"`
	Flagged int    `json:"flagged"`
}

// ByDayRisk buckets denied/flagged counts by day (TS's first 10 characters,
// mirroring cost.ByDay's own day-key convention), sorted ascending. Days with
// neither are omitted, same skip rule as ByHeadRisk.
func ByDayRisk(events []Event) []DayRisk {
	type acc struct{ denied, flagged int }
	byDay := map[string]*acc{}
	for _, e := range events {
		if e.Decision != Deny && !e.Flagged {
			continue
		}
		if len(e.TS) < 10 {
			continue
		}
		day := e.TS[:10]
		a, ok := byDay[day]
		if !ok {
			a = &acc{}
			byDay[day] = a
		}
		if e.Decision == Deny {
			a.denied++
		}
		if e.Flagged {
			a.flagged++
		}
	}
	out := make([]DayRisk, 0, len(byDay))
	for day, a := range byDay {
		out = append(out, DayRisk{Date: day, Denied: a.denied, Flagged: a.flagged})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// SortedCounts returns key/count pairs sorted by count descending, for stable
// report rendering.
func SortedCounts(m map[string]int) []struct {
	Key   string
	Count int
} {
	out := make([]struct {
		Key   string
		Count int
	}, 0, len(m))
	for k, v := range m {
		out = append(out, struct {
			Key   string
			Count int
		}{k, v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	return out
}
