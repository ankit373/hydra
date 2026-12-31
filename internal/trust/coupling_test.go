// SPDX-License-Identifier: MIT

package trust

import (
	"math"
	"path/filepath"
	"testing"
)

func TestClusterByAgreement_GroupsByEquivalence(t *testing.T) {
	got := ClusterByAgreement([]string{"a", "a", "b", "a"}, TextEquivalence)
	if len(got) != 2 {
		t.Fatalf("got %d groups, want 2: %+v", len(got), got)
	}
	if len(got[0]) != 3 || len(got[1]) != 1 {
		t.Errorf("group sizes = %v, want [3 1]", []int{len(got[0]), len(got[1])})
	}
}

func TestClusterByAgreement_NilEquivDefaultsToText(t *testing.T) {
	got := ClusterByAgreement([]string{"same", "SAME"}, nil)
	if len(got) != 1 {
		t.Errorf("got %d groups, want 1 (case-insensitive default)", len(got))
	}
}

// A run with fewer than two familied sources carries no correlation signal
// and must not be recorded, an empty Family means "independent, nothing to
// discount," so there is nothing to measure.
func TestRecordCoAgreement_SkipsUnfamiliedSourcesAndTinyRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")

	RecordCoAgreement(path, "go", []string{"a"}, []string{"fam"}, []string{"x"}, TextEquivalence)
	if got := loadCoAgreement(path); len(got) != 0 {
		t.Errorf("a single-source run was recorded: %+v", got)
	}

	RecordCoAgreement(path, "go", []string{"a", "b"}, []string{"", ""}, []string{"x", "y"}, TextEquivalence)
	if got := loadCoAgreement(path); len(got) != 0 {
		t.Errorf("a run with no familied sources was recorded: %+v", got)
	}

	RecordCoAgreement(path, "go", []string{"a", "b"}, []string{"famA", "famA"}, []string{"x", "x"}, TextEquivalence)
	if got := loadCoAgreement(path); len(got) != 1 {
		t.Errorf("a real two-familied-source run was not recorded: %+v", got)
	}
}

// loadCoAgreement caches its result per path, an SPRT run or swarm judge may
// call FamilyDiscount/FamilyCoupling several times against the same file
// while it's stable, but a real append (the next run's RecordCoAgreement)
// must never be masked by a stale cache entry.
func TestLoadCoAgreement_CacheInvalidatesOnRealAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")

	RecordCoAgreement(path, "go", []string{"a", "b"}, []string{"famA", "famA"}, []string{"x", "x"}, TextEquivalence)
	if got := loadCoAgreement(path); len(got) != 1 {
		t.Fatalf("got %d record(s) after first append, want 1", len(got))
	}

	RecordCoAgreement(path, "python", []string{"c", "d", "e"}, []string{"famB", "famB", "famB"}, []string{"x", "x", "y"}, TextEquivalence)
	if got := loadCoAgreement(path); len(got) != 2 {
		t.Errorf("got %d record(s) after second append, want 2, the cache served a stale read", len(got))
	}
}

func TestFamilyCoupling_BelowThresholdIsNotOK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")
	for i := 0; i < minCoAgreementSamples-1; i++ {
		RecordCoAgreement(path, "go", []string{"a", "b"}, []string{"fam", "fam"}, []string{"x", "x"}, TextEquivalence)
	}
	if _, ok := FamilyCoupling(path, "fam"); ok {
		t.Error("FamilyCoupling reported ok below minCoAgreementSamples")
	}
	if got := FamilyDiscount(path, "fam", nil); got != defaultCorrelationDiscount {
		t.Errorf("FamilyDiscount = %v below threshold, want the flat default %v", got, defaultCorrelationDiscount)
	}
}

// Two same-family sources that always echo each other, alongside a
// different-family source that never agrees with either, is the textbook
// "these two are one vote" case, J must measure close to 1.
func TestFamilyCoupling_HighExcessAgreementMeasuresNearOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")
	for i := 0; i < minCoAgreementSamples; i++ {
		RecordCoAgreement(path, "go",
			[]string{"a", "b", "c"},
			[]string{"famX", "famX", "famY"},
			[]string{"same-answer", "same-answer", "different-answer"},
			TextEquivalence)
	}
	j, ok := FamilyCoupling(path, "famX")
	if !ok {
		t.Fatal("FamilyCoupling reported not-ok with plenty of samples")
	}
	if j < 0.9 {
		t.Errorf("J = %.3f, want close to 1 for a family that always agrees while cross-family never does", j)
	}
	if discount := FamilyDiscount(path, "famX", nil); discount > 0.15 {
		t.Errorf("FamilyDiscount = %.3f, want close to 0 for a near-perfectly-coupled family", discount)
	}
	if _, warn := FalseConsensusWarning(path, "famX"); !warn {
		t.Error("a family measured at J≈1 did not trigger the false-consensus warning")
	}
}

// Same-family and cross-family pairs agreeing at the same rate is the
// textbook "not actually correlated" case, J must measure close to 0, and
// the discount must be close to 1 (no discount).
func TestFamilyCoupling_NoExcessAgreementMeasuresNearZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")
	// Half of each round's same-family pair agrees, matching the rate at
	// which the third (different-family) source also happens to agree.
	for i := 0; i < minCoAgreementSamples; i++ {
		bAnswer := "x"
		if i%2 == 0 {
			bAnswer = "y" // disagrees with a half the time
		}
		cAnswer := "x"
		if i%2 == 0 {
			cAnswer = "y" // the cross-family source tracks the same rate
		}
		RecordCoAgreement(path, "go",
			[]string{"a", "b", "c"},
			[]string{"famX", "famX", "famY"},
			[]string{"x", bAnswer, cAnswer},
			TextEquivalence)
	}
	j, ok := FamilyCoupling(path, "famX")
	if !ok {
		t.Fatal("FamilyCoupling reported not-ok with plenty of samples")
	}
	if j > 0.1 {
		t.Errorf("J = %.3f, want close to 0 when same-family agreement matches cross-family baseline", j)
	}
	if discount := FamilyDiscount(path, "famX", nil); discount < 0.9 {
		t.Errorf("FamilyDiscount = %.3f, want close to 1 (no discount) for an uncorrelated family", discount)
	}
	if _, warn := FalseConsensusWarning(path, "famX"); warn {
		t.Error("an uncorrelated family triggered the false-consensus warning")
	}
}

// AllFamilyCoupling derives every family's J by complementation (diff bucket
// = all pairs minus this family's own same-family pairs) instead of rescanning
// the log once per family. It must agree exactly with calling FamilyCoupling
// per family, three families (not two) is the minimum shape that actually
// exercises the "every other family counts toward MY cross-family baseline"
// case the complementation trick depends on.
func TestAllFamilyCoupling_MatchesPerFamilyFamilyCoupling(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")
	for i := 0; i < minCoAgreementSamples; i++ {
		aAnswer, bAnswer := "x", "x"
		if i%3 == 0 {
			bAnswer = "y" // famA's two members occasionally disagree
		}
		cAnswer, dAnswer := "x", "x"
		if i%2 == 0 {
			dAnswer = "y" // famB's two members disagree half the time
		}
		RecordCoAgreement(path, "go",
			[]string{"a1", "a2", "b1", "b2", "c1", "c2"},
			[]string{"famA", "famA", "famB", "famB", "famC", "famC"},
			[]string{aAnswer, bAnswer, cAnswer, dAnswer, "x", "y"}, // famC's two members always disagree
			TextEquivalence)
	}

	all := AllFamilyCoupling(path)
	for _, fam := range []string{"famA", "famB", "famC"} {
		wantJ, wantOK := FamilyCoupling(path, fam)
		got, present := all[fam]
		if !present {
			t.Fatalf("%s: missing from AllFamilyCoupling's result", fam)
		}
		if got.OK != wantOK {
			t.Errorf("%s: AllFamilyCoupling.OK=%v, FamilyCoupling ok=%v", fam, got.OK, wantOK)
			continue
		}
		if wantOK && math.Abs(got.J-wantJ) > 1e-9 {
			t.Errorf("%s: AllFamilyCoupling.J=%.6f, FamilyCoupling J=%.6f, batched computation diverged from the per-family one", fam, got.J, wantJ)
		}
		wantWarn := wantOK && wantJ >= criticalCoupling
		if got.Warn != wantWarn {
			t.Errorf("%s: AllFamilyCoupling.Warn=%v, want %v", fam, got.Warn, wantWarn)
		}
	}
}

func TestKnownFamilies_ReturnsDistinctSortedNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")
	RecordCoAgreement(path, "go", []string{"a", "b"}, []string{"zeta", "alpha"}, []string{"x", "y"}, TextEquivalence)
	RecordCoAgreement(path, "go", []string{"a", "b"}, []string{"zeta", "alpha"}, []string{"x", "y"}, TextEquivalence)

	got := KnownFamilies(path)
	if len(got) != 2 || got[0] != "alpha" || got[1] != "zeta" {
		t.Errorf("KnownFamilies = %v, want [alpha zeta]", got)
	}
}

// A missing log must degrade to "not enough data," never a panic or error.
func TestFamilyCoupling_MissingLogIsGracefullyNotOK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.jsonl")
	if _, ok := FamilyCoupling(path, "anything"); ok {
		t.Error("a missing co-agreement log reported ok")
	}
	if got := FamilyDiscount(path, "anything", nil); math.Abs(got-defaultCorrelationDiscount) > 1e-9 {
		t.Errorf("FamilyDiscount = %v, want the flat default with no log at all", got)
	}
}

// Records from before families were the model's vendor name the provider. Two Claude
// models through two providers were filed as two families.
func TestFamilyDiscount_ReadsRecordsFiledUnderProviders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coagreement.jsonl")
	ids, byProvider := []string{"openrouter/opus", "claude", "codex"}, []string{"openrouter", "anthropic", "openai"}
	for range 40 {
		RecordCoAgreement(path, "summary", ids, byProvider, []string{"x", "x", "y"}, TextEquivalence)
	}
	if got := FamilyDiscount(path, "anthropic", nil); got != defaultCorrelationDiscount {
		t.Fatalf("one source under anthropic is no pair, got discount %v", got)
	}
	now := map[string]string{"openrouter/opus": "anthropic", "claude": "anthropic", "codex": "openai"}
	if got := FamilyDiscount(path, "anthropic", now); got > 0.01 {
		t.Errorf("discount %v, want near 0: the two always agreed in 40 old records", got)
	}
	// The reports know no current sources, so they follow the newest record of each.
	if _, ok := AllFamilyCoupling(path)["anthropic"]; ok {
		t.Error("nothing has filed openrouter/opus under anthropic yet")
	}
	RecordCoAgreement(path, "summary", ids, []string{"anthropic", "anthropic", "openai"}, []string{"x", "x", "y"}, TextEquivalence)
	if got := AllFamilyCoupling(path)["anthropic"]; !got.OK || got.J < 0.99 {
		t.Errorf("coupling %+v, want the old records counted once the family is known", got)
	}
}
