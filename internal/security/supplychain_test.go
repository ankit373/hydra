// SPDX-License-Identifier: MIT

package security

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

func fakeHead(t *testing.T, id, content string) provider.Head {
	t.Helper()
	path := filepath.Join(t.TempDir(), id)
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	return provider.Head{ID: id, Executable: path}
}

func record(t *testing.T, heads ...provider.Head) int {
	t.Helper()
	n, err := RecordHeads(heads)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A binary with no fingerprint is not a finding, but saying "unchanged" would
// claim a check that cannot happen yet.
func TestFingerprintHeads_FirstSightIsNotRecordedRatherThanAlarm(t *testing.T) {
	testutil.NewSandbox(t)
	h := fakeHead(t, "claude", "v1")
	for range 2 {
		sc := FingerprintHeads([]provider.Head{h})
		if sc.New != 1 || sc.Changed != 0 {
			t.Fatalf("SupplyChain = %+v, want 1 new and 0 changed", sc)
		}
		if c := supplyChainCheck(sc); !strings.Contains(c.Status, "not recorded") || !strings.Contains(c.Detail, "hyctl security record") {
			t.Errorf("check = %+v, want it to say what records it", c)
		}
	}
}

// Replacing the binary is the rug-pull pattern: reported on every look, through
// a record too, until someone accepts it.
func TestFingerprintHeads_AReplacedBinaryStaysReportedUntilAccepted(t *testing.T) {
	testutil.NewSandbox(t)
	h := fakeHead(t, "claude", "v1")
	if n := record(t, h); n != 1 {
		t.Fatalf("RecordHeads = %d, want 1", n)
	}
	// A different size, so the cheap fingerprint moves and the file is re-read.
	if err := os.WriteFile(h.Executable, []byte("v2-different-length"), 0o700); err != nil {
		t.Fatal(err)
	}
	for look := range 3 {
		sc := FingerprintHeads([]provider.Head{h})
		if sc.Changed != 1 || sc.Binaries[0].Previous == "" || sc.Binaries[0].Previous == sc.Binaries[0].SHA256 {
			t.Fatalf("look %d: SupplyChain = %+v, want the replacement with the hash it replaced", look, sc)
		}
		if c := supplyChainCheck(sc); !strings.Contains(c.Status, "CHANGED") || !strings.Contains(c.Detail, "hyctl security accept claude") {
			t.Errorf("look %d: check = %+v, want it to name the head and how to accept it", look, c)
		}
		if n := record(t, h); n != 0 {
			t.Fatalf("look %d: RecordHeads replaced the fingerprint of a changed binary", look)
		}
	}
	b, err := AcceptHead([]provider.Head{h}, "claude")
	if err != nil || !b.Changed {
		t.Fatalf("AcceptHead = %+v, %v, want the change it accepted", b, err)
	}
	if sc := FingerprintHeads([]provider.Head{h}); sc.Changed != 0 || sc.New != 0 {
		t.Errorf("SupplyChain = %+v after accepting, want silence", sc)
	}
}

func TestAcceptHead_RefusesWhatItCannotFind(t *testing.T) {
	testutil.NewSandbox(t)
	heads := []provider.Head{{ID: "openai"}, {ID: "gone", Executable: filepath.Join(t.TempDir(), "gone")}, {ID: "dir", Executable: t.TempDir()}}
	for _, id := range []string{"claude", "openai", "gone", "dir"} {
		if _, err := AcceptHead(heads, id); err == nil {
			t.Errorf("AcceptHead(%q) = nil error", id)
		}
	}
	if sc := FingerprintHeads(heads); sc.Unfingerprintable != 2 {
		t.Errorf("Unfingerprintable = %d, want the missing file and the directory", sc.Unfingerprintable)
	}
}

// A touch or a reinstall of the same build moves the mtime and nothing else.
func TestFingerprintHeads_UnchangedBinaryIsNotAFinding(t *testing.T) {
	testutil.NewSandbox(t)
	h, other := fakeHead(t, "codex", "stable"), fakeHead(t, "agy", "new")
	record(t, h)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(h.Executable, later, later); err != nil {
		t.Fatal(err)
	}
	if sc := FingerprintHeads([]provider.Head{h}); sc.New != 0 || sc.Changed != 0 {
		t.Errorf("SupplyChain = %+v, want silence on an unchanged binary", sc)
	}
	sc := FingerprintHeads([]provider.Head{h, other})
	if c := supplyChainCheck(sc); c.Status != "1 unchanged, 1 not recorded" {
		t.Errorf("Status = %q, want both counts", c.Status)
	}
}

// Heads with no local artifact (API keys, ports) have nothing to fingerprint
// and must not be counted as unreadable.
func TestFingerprintHeads_SkipsHeadsWithNoExecutable(t *testing.T) {
	testutil.NewSandbox(t)
	sc := FingerprintHeads([]provider.Head{{ID: "openai"}, {ID: "ollama/qwen"}})
	if len(sc.Binaries) != 0 || sc.Unfingerprintable != 0 {
		t.Errorf("SupplyChain = %+v, want executables-only and no error count", sc)
	}
}

// LLM03 was a hardcoded permanent Gap; it is now earned by actually tracking
// binaries, and must fall back to Gap when nothing is tracked.
func TestLLM03SupplyChain_EarnedNotHardcoded(t *testing.T) {
	if got := supplyChainCategory(SupplyChain{}).Status; got != NotEvaluated {
		t.Errorf("nothing local to track: Status = %q, want not evaluated", got)
	}
	untracked := SupplyChain{Binaries: []HeadBinary{{HeadID: "claude", New: true}}, New: 1}
	if got := supplyChainCategory(untracked).Status; got != Gap {
		t.Errorf("a binary with no fingerprint: Status = %q, want Gap", got)
	}
	tracked := supplyChainCategory(SupplyChain{Binaries: []HeadBinary{{HeadID: "claude"}}})
	if tracked.Status != Configured {
		t.Errorf("binaries tracked: Status = %q, want Configured", tracked.Status)
	}
	// It must not overclaim: this is change detection, not provenance.
	if !strings.Contains(tracked.Detail, "origin is not verified") {
		t.Errorf("Detail = %q, want the limitation stated", tracked.Detail)
	}
}
