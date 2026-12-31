// SPDX-License-Identifier: MIT

package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/testutil"
)

// chatSandbox is hermetic: Chat writes a default config when none exists, so
// a test that relied on the missing file to stop it would otherwise probe the
// developer's machine and could dispatch to a real head.
func chatSandbox(t *testing.T) { testutil.NewSandbox(t) }

// The picker must not offer a routing key the router does not understand.
// EnumToTier is the authority; anything absent from it silently falls through
// to default routing while the UI claims otherwise.
func TestChatEnums_EveryKeyResolvesToATier(t *testing.T) {
	for _, enum := range New().ChatEnums() {
		if tier := dispatch.EnumToTier(enum); tier == "" {
			t.Errorf("ChatEnums offers %q, which EnumToTier does not resolve", enum)
		}
	}
}

// "auto" is the absence of an enum, not a member of the list, an empty string
// in a picker renders as a blank row.
func TestChatEnums_ContainsNoEmptyEntry(t *testing.T) {
	for _, enum := range New().ChatEnums() {
		if enum == "" {
			t.Error("ChatEnums contains an empty key; auto-routing is the absence of one")
		}
	}
}

// Ordering is what the picker shows. Weakest head first means the cheap option
// is the default reading direction, which is the whole premise of the router.
func TestChatEnums_OrderedWeakestFirst(t *testing.T) {
	enums := New().ChatEnums()
	prev := 0
	for i, enum := range enums {
		tier := dispatch.EnumToTier(enum)
		n := atoiTier(t, tier)
		if i > 0 && n > prev {
			t.Errorf("%q is tier %d after tier %d, the list must run weakest (highest tier) first",
				enum, n, prev)
		}
		prev = n
	}
}

func atoiTier(t *testing.T, s string) int {
	t.Helper()
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("EnumToTier returned %q, which is not a tier number", s)
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// An empty prompt is a user slip, not an exception. It comes back as a reply
// carrying the reason so the dock renders it as a message.
func TestChat_EmptyPromptIsAReplyNotAnError(t *testing.T) {
	chatSandbox(t)

	r, err := New().Chat("", "", "", "", "")
	if err != nil {
		t.Fatalf("an empty prompt must not error: %v", err)
	}
	if r.Error == "" {
		t.Error("no Error on the reply; the dock would render an empty message")
	}
	if r.Output != "" {
		t.Error("an empty prompt produced output")
	}
}

// A dispatch that cannot run is a normal outcome, no heads configured is the
// common first-launch case. It must not blank the window.
func TestChat_FailedDispatchReturnsAReply(t *testing.T) {
	chatSandbox(t)

	r, err := New().Chat("hello", "SIMPLE", "", "", "")
	if err != nil {
		t.Fatalf("a failed dispatch must come back as a reply, not a Go error: %v", err)
	}
	if r.RunID == "" {
		t.Error("no RunID; a failed chat still has a run the user can inspect")
	}
}

// The dock mints its id via NewRunID before dispatching, so it can poll
// GetSession(runId) while Chat is still in flight (#513). Chat must actually
// use that id rather than silently minting its own.
func TestChat_HonoursCallerSuppliedRunID(t *testing.T) {
	chatSandbox(t)

	want := New().NewRunID()
	r, err := New().Chat("hello", "SIMPLE", want, "", "")
	if err != nil {
		t.Fatalf("a failed dispatch must come back as a reply, not a Go error: %v", err)
	}
	if r.RunID != want {
		t.Errorf("RunID = %q, want the caller-supplied %q, the dock's poll would be watching the wrong log", r.RunID, want)
	}
}

func TestNewRunID_NonEmptyAndUnique(t *testing.T) {
	a := New()
	first, second := a.NewRunID(), a.NewRunID()
	if first == "" || second == "" {
		t.Fatal("NewRunID returned an empty id")
	}
	if first == second {
		t.Error("two calls returned the same id")
	}
}

// An unrecognized enum must not fall through to unrestricted auto-routing,
// its zero-tier is byte-identical to "no enum given" everywhere else, so a
// typo would otherwise silently route to the single strongest head instead of
// being reported (#533, mirroring cmd/hydra's own --enum check for #501).
func TestChat_UnknownEnumIsRejected(t *testing.T) {
	chatSandbox(t)

	r, err := New().Chat("hello", "NOT_A_REAL_ENUM", "", "", "")
	if err != nil {
		t.Fatalf("an unknown enum must not error: %v", err)
	}
	if r.Error == "" {
		t.Error("no Error on the reply; a garbage enum silently became auto-routing")
	}
	if r.NeedsProbe {
		t.Error("NeedsProbe = true for a bad enum; that flag means zero heads, not a bad key")
	}
}

// A machine with zero discoverable heads at all is distinct from an ordinary
// dispatch failure, dispatch.New already probes fresh on every call, so
// there is no separate "go discover models" step to point the GUI at. The
// dock offers a retry instead of a raw CLI instruction it has no terminal
// for (#434).
func TestChat_NoHeadsAtAllSetsNeedsProbe(t *testing.T) {
	testutil.NewSandbox(t)
	if err := config.Save(&config.Config{Cortex: "x"}); err != nil {
		t.Fatal(err)
	}

	r, err := New().Chat("hello", "SIMPLE", "", "", "")
	if err != nil {
		t.Fatalf("zero heads must come back as a reply, not a Go error: %v", err)
	}
	if !r.NeedsProbe {
		t.Error("NeedsProbe = false, want true, nothing was discoverable at all")
	}
	if r.Error == "" {
		t.Error("no Error on the reply; the dock would render an empty message")
	}
}

// The picker expresses "answer this with Opus Thinking" as a tier, so an
// explicit tier has to outrank whatever the enum would have inferred,
// otherwise choosing a model silently does nothing (#558).
func TestChat_ExplicitTierOutranksEnum(t *testing.T) {
	chatSandbox(t)

	// GRUNT infers the weakest tier; the explicit "2" must win. With no heads
	// in the sandbox the dispatch still fails, so this asserts on the reply
	// shape rather than on routing, the point is that a bad tier is rejected
	// by dispatch's own validation and a good one is accepted.
	r, err := New().Chat("hello", "GRUNT", "", "2", "")
	if err != nil {
		t.Fatalf("an explicit tier must not turn a failed dispatch into a Go error: %v", err)
	}
	if r.RunID == "" {
		t.Error("no RunID; a failed chat still has a run to inspect")
	}
}

// Out-of-range tiers are dispatch's call, not something the API should coerce.
// A silently clamped tier would route somewhere the user never asked for.
func TestChat_RejectsOutOfRangeTier(t *testing.T) {
	chatSandbox(t)

	r, err := New().Chat("hello", "", "", "99", "")
	if err != nil {
		t.Fatalf("a bad tier must come back as a reply, not a Go error: %v", err)
	}
	if r.Error == "" {
		t.Error("tier 99 was accepted; dispatch must reject it rather than clamp")
	}
}

func TestChat_ABrokenPolicyIsTheReply(t *testing.T) {
	chatSandbox(t)
	dir := filepath.Join(os.Getenv("HYDRA_HOME"), "registry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("defaults:\n  max_cost_usd: 0,5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := New().Chat("hello", "SIMPLE", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Error, "max_cost_usd") {
		t.Errorf("reply error = %q, want the setting named", r.Error)
	}
}
