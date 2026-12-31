// SPDX-License-Identifier: MIT

package evalset

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ex(domain, candidate string, passed bool) Example {
	return Example{Domain: domain, Source: "verifier:go", Candidate: candidate, Passed: passed}
}

func TestAddAndLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	added, err := Add(p, ex("go", "func main() {}", true))
	if err != nil || !added {
		t.Fatalf("added=%v err=%v", added, err)
	}
	got, err := Load(p)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d examples, err=%v", len(got), err)
	}
	if got[0].V != SchemaVersion || got[0].TS == "" {
		t.Errorf("stamping missing: %+v", got[0])
	}
	if got[0].CandidateHash == "" || got[0].TaskHash == "" {
		t.Errorf("hashes not derived: %+v", got[0])
	}
}

// Re-running the same verification is normal. A duplicate would weight that
// case twice in anything computed from the corpus.
func TestAddIsIdempotentOnIdenticalTaskAndCandidate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	e := ex("go", "func main() {}", true)
	for i := 0; i < 5; i++ {
		added, err := Add(p, e)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && !added {
			t.Fatal("first add did not write")
		}
		if i > 0 && added {
			t.Fatalf("add %d wrote a duplicate", i)
		}
	}
	got, _ := Load(p)
	if len(got) != 1 {
		t.Errorf("corpus has %d examples, want 1", len(got))
	}
}

// A different candidate for the same task is a genuinely new example, that is
// the interesting case, two heads answering the same question differently.
func TestDifferentCandidateForSameTaskIsKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	a := ex("go", "func main() {}", true)
	b := ex("go", "func main() { return }", false)
	a.TaskHash, b.TaskHash = "same-task", "same-task"
	if _, err := Add(p, a); err != nil {
		t.Fatal(err)
	}
	added, err := Add(p, b)
	if err != nil || !added {
		t.Fatalf("added=%v err=%v", added, err)
	}
	got, _ := Load(p)
	if len(got) != 2 {
		t.Errorf("got %d, want 2", len(got))
	}
}

// A verdict with no candidate is a statistic, and belongs in calibration.
func TestEmptyCandidateRejected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	for _, c := range []string{"", "   ", "\n\t"} {
		if _, err := Add(p, ex("go", c, true)); !errors.Is(err, ErrNoCandidate) {
			t.Errorf("candidate %q: err=%v, want ErrNoCandidate", c, err)
		}
	}
	if got, _ := Load(p); len(got) != 0 {
		t.Errorf("rejected examples reached the corpus: %d", len(got))
	}
}

// Ground truth containing PII is still ground truth: dropping it would bias the
// corpus toward whatever happens to contain no PII. It must be marked instead.
func TestPIIIsMarkedNotDropped(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	if _, err := Add(p, ex("go", "user email is alice.smith@example.com in the fixture", true)); err != nil {
		t.Fatal(err)
	}
	got, _ := Load(p)
	if len(got) != 1 {
		t.Fatalf("got %d, want 1, a PII example must be kept", len(got))
	}
	if !got[0].PII {
		t.Error("PII not marked; an export path has nothing to refuse on")
	}
}

func TestLoadMissingFileIsNotAnError(t *testing.T) {
	got, err := Load(filepath.Join(t.TempDir(), "nope.jsonl"))
	if err != nil || got != nil {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestLoadSkipsTornTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	if _, err := Add(p, ex("go", "ok", true)); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"v":1,"domain":"go`)
	f.Close()
	got, err := Load(p)
	if err != nil || len(got) != 1 {
		t.Errorf("got %d examples, err=%v; want 1", len(got), err)
	}
}

func TestStats(t *testing.T) {
	in := []Example{
		{Domain: "go", Passed: true}, {Domain: "go", Passed: true}, {Domain: "go", Passed: false},
		{Domain: "ts", Passed: false},
		{Domain: "", Passed: true},
	}
	got := Stats(in)
	if len(got) != 3 {
		t.Fatalf("got %d domains, want 3", len(got))
	}
	if got[0].Domain != "go" || got[0].Total != 3 || got[0].Passed != 2 || got[0].Failed != 1 {
		t.Errorf("go: %+v", got[0])
	}
	if got[0].PassRate < 0.66 || got[0].PassRate > 0.67 {
		t.Errorf("pass rate %v, want ~0.667", got[0].PassRate)
	}
	var unnamed bool
	for _, s := range got {
		if s.Domain == "(none)" {
			unnamed = true
		}
	}
	if !unnamed {
		t.Error("an example with no domain must still be counted")
	}
}

// The eval set must live outside anything a retention pass walks.
// The routing decision must survive the write, or the corpus cannot be grouped
// by the thing routing.yaml is keyed on, which is the only reason to keep it.
func TestEnumAndTierRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	e := ex("go", "func main() {}", true)
	e.Enum, e.Tier, e.Head = "SIMPLE", 8, "ollama/qwen3"
	if _, err := Add(p, e); err != nil {
		t.Fatalf("add: %v", err)
	}
	got, err := Load(p)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d, err=%v", len(got), err)
	}
	if got[0].Enum != "SIMPLE" || got[0].Tier != 8 || got[0].Head != "ollama/qwen3" {
		t.Errorf("routing decision lost: enum=%q tier=%d head=%q",
			got[0].Enum, got[0].Tier, got[0].Head)
	}
}

func withHead(enum, head string, n int) []Example {
	out := make([]Example, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Example{Enum: enum, Head: head, Passed: i%2 == 0})
	}
	return out
}

func statFor(t *testing.T, rd []EnumStat, enum string) EnumStat {
	t.Helper()
	for _, s := range rd {
		if s.Enum == enum {
			return s
		}
	}
	t.Fatalf("no stat for enum %q in %+v", enum, rd)
	return EnumStat{}
}

// Volume on one head is not evidence about a different head, and choosing
// between heads is the whole point. Four times the floor on a single head must
// still read as not ready.
func TestReadinessNeedsSeveralHeadsNotJustVolume(t *testing.T) {
	lopsided := withHead("SIMPLE", "head-a", MinObservationsPerHead*4)
	if s := statFor(t, Readiness(lopsided), "SIMPLE"); s.Ready || s.Comparable != 1 {
		t.Errorf("one head at 4x the floor read as ready: %+v", s)
	}

	spread := append(withHead("SIMPLE", "head-a", MinObservationsPerHead),
		withHead("SIMPLE", "head-b", MinObservationsPerHead)...)
	s := statFor(t, Readiness(spread), "SIMPLE")
	if !s.Ready || s.Comparable != MinComparableHeads {
		t.Errorf("two heads at the floor did not read as ready: %+v", s)
	}
	if s.Total != MinObservationsPerHead*2 {
		t.Errorf("total = %d, want %d", s.Total, MinObservationsPerHead*2)
	}
}

// One short of the floor is short of the floor: rounding it up would recommend
// fitting on the sample size measured to lose to the strongest head.
func TestReadinessIsStrictAtTheFloor(t *testing.T) {
	just := append(withHead("SIMPLE", "head-a", MinObservationsPerHead),
		withHead("SIMPLE", "head-b", MinObservationsPerHead-1)...)
	if s := statFor(t, Readiness(just), "SIMPLE"); s.Ready {
		t.Errorf("one example short read as ready: %+v", s)
	}
}

// A verdict with no head is still ground truth, but it names nothing routable,
// so it can never make an enum fittable however many there are.
func TestReadinessIgnoresUnattributedHead(t *testing.T) {
	s := statFor(t, Readiness(withHead("SIMPLE", "", MinObservationsPerHead*3)), "SIMPLE")
	if s.Ready || s.Comparable != 0 {
		t.Errorf("unattributed heads counted toward comparability: %+v", s)
	}
	if s.Total != MinObservationsPerHead*3 {
		t.Errorf("unattributed examples were dropped: %+v", s)
	}
}

// Examples predating attribution land in "(none)". They are the gap this
// measures, so they must be visible and never ready.
func TestReadinessNeverReadyWithoutEnum(t *testing.T) {
	plenty := append(withHead("", "head-a", MinObservationsPerHead*2),
		withHead("", "head-b", MinObservationsPerHead*2)...)
	s := statFor(t, Readiness(plenty), "(none)")
	if s.Ready {
		t.Errorf("examples with no enum read as ready: %+v", s)
	}
	if s.Total != MinObservationsPerHead*4 {
		t.Errorf("total = %d, want %d", s.Total, MinObservationsPerHead*4)
	}
}

func TestDefaultPathIsNotUnderLogs(t *testing.T) {
	t.Setenv("HYDRA_HOME", t.TempDir())
	p := DefaultPath()
	if filepath.Base(filepath.Dir(p)) != "evalset" {
		t.Errorf("path %q is not under evalset/", p)
	}
	if got := filepath.Dir(p); filepath.Base(got) == "logs" || filepath.Base(filepath.Dir(got)) == "logs" {
		t.Errorf("eval set is under logs/ (%q), a retention pass would delete it", p)
	}
}

// The defect: every task in one domain hashed to one identity, so dedup fell
// back to the candidate alone and two different questions answered identically
// were filed as one example (#973).
func TestAdd_TwoTasksSharingAnAnswerStayTwoExamples(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")

	a := ex("go", "return nil", true)
	a.TaskHash = TaskHashFor("make Close a no-op when already closed")
	b := ex("go", "return nil", true)
	b.TaskHash = TaskHashFor("make Flush a no-op when the buffer is empty")

	if added, err := Add(p, a); err != nil || !added {
		t.Fatalf("first: added=%v err=%v", added, err)
	}
	added, err := Add(p, b)
	if err != nil {
		t.Fatal(err)
	}
	if !added {
		t.Fatal("second task was deduped against the first; they share only the answer")
	}
	if got, _ := Load(p); len(got) != 2 {
		t.Fatalf("corpus holds %d examples, want 2", len(got))
	}
}

// Dedup still has to work, or the store grows a copy per run.
func TestAdd_SameTaskAndAnswerIsStillOneExample(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	e := ex("go", "return nil", true)
	e.TaskHash = TaskHashFor("make Close a no-op when already closed")

	if _, err := Add(p, e); err != nil {
		t.Fatal(err)
	}
	added, err := Add(p, e)
	if err != nil || added {
		t.Fatalf("added=%v err=%v, want false: same task, same answer", added, err)
	}
}

// An unnamed task falls back to domain and source, and the domain has to stay in
// the key: dropping it would make one answer in two languages a single example.
func TestAdd_UnnamedTasksInDifferentDomainsDoNotCollide(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	if _, err := Add(p, ex("go", "return nil", true)); err != nil {
		t.Fatal(err)
	}
	added, err := Add(p, ex("rust", "return nil", true))
	if err != nil {
		t.Fatal(err)
	}
	if !added {
		t.Fatal("a rust answer deduped against a go one; domain left the dedup key")
	}
}

// A corpus written before #973 keys on the fallback. Upgrading must not re-add
// every example anyone already had.
func TestAdd_ACorpusWrittenBeforeTheChangeStillDedups(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	legacy := ex("go", "func main() {}", true)
	if _, err := Add(p, legacy); err != nil {
		t.Fatal(err)
	}
	// Same example, same writer, after the change: still one record.
	added, err := Add(p, ex("go", "func main() {}", true))
	if err != nil || added {
		t.Fatalf("added=%v err=%v, want false: upgrading must not duplicate the corpus", added, err)
	}
}

// Empty in, empty out, so a caller passes what it has and Add decides the
// unknown case in one place rather than every writer inventing its own.
func TestTaskHashFor_EmptyTaskIsEmpty(t *testing.T) {
	if got := TaskHashFor("   "); got != "" {
		t.Errorf("TaskHashFor(blank) = %q, want empty", got)
	}
	if TaskHashFor("a") == TaskHashFor("b") {
		t.Error("different tasks hashed the same")
	}
}

// hyverify's default corpus is a directory inside the repository it verifies,
// and an Example carries the whole text of the file it judged, so an unguarded
// one is the user's own source staged by `git add -A` (#1011).
func TestAdd_CorpusDirectoryIgnoresItself(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "corpus", "examples.jsonl")

	if _, err := Add(path, Example{Domain: "go", Source: "hyverify", Candidate: "package v"}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "corpus", ".gitignore"))
	if err != nil {
		t.Fatalf("the corpus directory has no .gitignore: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "*" {
		t.Errorf(".gitignore = %q, want it to ignore everything including itself", raw)
	}
}

// A corpus written before the guard existed gains one, and a guard the user has
// already customised is left alone.
func TestAdd_RestoresAMissingGuardAndKeepsAnExistingOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "corpus", "examples.jsonl")
	add := func(candidate string) {
		t.Helper()
		if _, err := Add(path, Example{Domain: "go", Source: "hyverify", Candidate: candidate}); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	guard := filepath.Join(dir, "corpus", ".gitignore")

	add("package a")
	if err := os.Remove(guard); err != nil {
		t.Fatal(err)
	}
	add("package b")
	if _, err := os.Stat(guard); err != nil {
		t.Errorf("a corpus that lost its guard did not get one back: %v", err)
	}

	if err := os.WriteFile(guard, []byte("examples.jsonl\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	add("package c")
	raw, _ := os.ReadFile(guard)
	if strings.TrimSpace(string(raw)) != "examples.jsonl" {
		t.Errorf(".gitignore = %q, want the user's own content untouched", raw)
	}
}

func TestAdd_KeepsTask(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	e := ex("summary", "Revenue rose 4%.", true)
	e.Task = "  Summarise the Q3 report in one line.\n"
	if _, err := Add(p, e); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %d, err=%v", len(got), err)
	}
	if got[0].Task != e.Task || got[0].TaskHash != TaskHashFor(e.Task) || got[0].PII {
		t.Errorf("task %q, hash %q, pii %v; want it verbatim, keyed by TaskHashFor", got[0].Task, got[0].TaskHash, got[0].PII)
	}
	// The task is held to the candidate's rule: PII in either marks the row.
	pii := ex("summary", "Done.", true)
	pii.Task = "email alice.smith@example.com the summary"
	if _, err := Add(p, pii); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(p); len(got) != 2 || !got[1].PII {
		t.Errorf("PII in the task did not mark the example: %+v", got)
	}
	blank := ex("summary", "Other.", true)
	blank.Task = " \n"
	if _, err := Add(p, blank); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(p); got[2].Task != "" || got[2].TaskHash != taskHashFallback("summary", "verifier:go") {
		t.Errorf("a blank task is no task: %+v", got[2])
	}
}

func TestLoad_OldExampleWithoutTask(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	old := `{"v":1,"ts":"2026-01-02T03:04:05Z","task_hash":"abc","domain":"go","source":"verifier:go","candidate_hash":"def","candidate":"package a","passed":true}` + "\n"
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || len(got) != 1 || got[0].Task != "" || got[0].TaskHash != "abc" || !got[0].Passed {
		t.Fatalf("old example: %+v, %v", got, err)
	}
}

// The next example used to be glued to the cut one, and both were lost.
func TestAddAfterATornTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "examples.jsonl")
	if _, err := Add(p, ex("go", "one", true)); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"domain":"go`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, err := Add(p, ex("go", "two", true)); err != nil || !ok {
		t.Fatalf("Add = %v, %v", ok, err)
	}
	if got, err := Load(p); err != nil || len(got) != 2 {
		t.Errorf("%d examples, err=%v, want 2", len(got), err)
	}
	// The sidecar still describes the corpus, so nothing is rebuilt for it.
	raw, err := os.ReadFile(indexPath(p))
	if err != nil || !strings.HasPrefix(string(raw), string(idxHeader(fileSize(p)))) {
		t.Errorf("the index does not carry the corpus size, err=%v", err)
	}
	if ok, err := Add(p, ex("go", "two", true)); err != nil || ok {
		t.Errorf("a duplicate: Add = %v, %v", ok, err)
	}
}
