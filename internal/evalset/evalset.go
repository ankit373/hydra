// SPDX-License-Identifier: MIT

// Package evalset is Hydra's store of oracle-verified examples.
//
// A dispatch an oracle checked is a *labelled* example: a task, a candidate,
// and ground truth about whether it worked. That is the rarest and most
// valuable thing Hydra produces, and it is the only class of trace data worth
// keeping verbatim and forever, everything else is better as a statistic.
//
// It lives outside the trace store on purpose. Traces expire; this must not,
// or the router loses the only corpus it could ever be improved against.
package evalset

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/stats"
	"github.com/ankit373/hydra/internal/trust"
	"github.com/ankit373/hydra/internal/util"
)

// SchemaVersion is stamped on every example so readers can branch, not guess.
const SchemaVersion = 1

// MinObservationsPerHead is how many examples one (enum, head) pair needs before
// that head's rate is worth ranking on. Measured: under ~10 a fitted table loses
// to the strongest head outright, and 25 is the first gain interval excluding zero.
const MinObservationsPerHead = 25

// MinComparableHeads is how many heads must clear that floor before an enum's
// routing choice can be fitted. Ranking needs something to rank: 25 examples all
// from one head say nothing about whether a different head would have done better.
const MinComparableHeads = 2

// ErrNoCandidate reports an example with nothing to learn from. A verdict with
// no candidate is a statistic, and belongs in calibration rather than here.
var ErrNoCandidate = errors.New("evalset: example has no candidate")

// Example is one labelled observation.
type Example struct {
	V  int    `json:"v"`
	TS string `json:"ts"`

	TaskHash string `json:"task_hash"`
	// Task is the instruction, kept verbatim like Candidate so a verified answer
	// can be shown with its question. Empty on examples written before #1661.
	Task   string `json:"task,omitempty"`
	Domain string `json:"domain"`
	Source string `json:"source"` // the oracle that produced the verdict
	Head   string `json:"head,omitempty"`

	// Enum and Tier are the routing decision this example judges. Recorded
	// rather than re-derived: routing.yaml is editable, so the map in force
	// when the head ran is not recoverable afterwards.
	Enum string `json:"enum,omitempty"`
	Tier int    `json:"tier,omitempty"`

	// Harness is the loop around the model that wrote the candidate, and
	// EditFormat how it wrote a file; see HarnessDirect and EditFormatWhole.
	Harness    string `json:"harness,omitempty"`
	EditFormat string `json:"edit_format,omitempty"`

	CandidateHash string `json:"candidate_hash"`
	Candidate     string `json:"candidate"`
	Passed        bool   `json:"passed"`
	Detail        string `json:"detail,omitempty"`

	// Config is the deployment-identity breadcrumb, so an example can be tied
	// back to the routing rules in effect when it was produced. Without it a
	// corpus spanning a config change is summarising two different systems.
	Config string `json:"config,omitempty"`

	// Embedding is the task's vector and EmbedModel is what produced it. Two
	// models put one sentence in different spaces and a []float32 names
	// neither, so a vector kept without its model is a cosine against an
	// incompatible basis that still returns a number.
	Embedding  string `json:"embedding,omitempty"`
	EmbedModel string `json:"embed_model,omitempty"`

	// PII marks a candidate that tripped policy detection. The example is still
	// kept, it is ground truth, and dropping it would bias the corpus toward
	// whatever contains no PII, but any export path must refuse it.
	PII bool `json:"pii,omitempty"`
}

// Harness values hydra sets itself. Any other value is a CLI head's binary or
// what a served client named, through CleanHarness.
const (
	// HarnessDirect is hydra calling the model with no loop around it, and
	// what an example written before #1893 reads as.
	HarnessDirect = "direct"
	// HarnessUnknown is an answer hydra did not produce and no one named the loop of.
	HarnessUnknown = "unknown"
)

// EditFormatWhole is a whole file returned between markers, as hyctl edit asks.
const EditFormatWhole = "whole"

// maxHarnessLen caps a harness name a client sent, since it is stored forever.
const maxHarnessLen = 32

// CleanHarness turns a client-supplied harness name into one safe to store and
// print: lowercase letters, digits, '.', '_' and '-', spaces as '-', capped.
// Empty means nothing usable was sent.
func CleanHarness(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		}
		if b.Len() == maxHarnessLen {
			break
		}
	}
	return b.String()
}

// DefaultPath is where the eval set lives. Deliberately not under logs/:
// nothing that prunes logs may ever walk this directory.
func DefaultPath() string {
	return filepath.Join(config.Dir(), "evalset", "examples.jsonl")
}

// Hash is the canonical content hash used for both task and candidate.
func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// TaskHashFor identifies a task a writer actually knows, and is the one
// derivation for all of them: normalising a key on one write path and not
// another is worse than not normalising at all (#888).
//
// Empty in, empty out, so a caller can pass what it has and let Add fall back
// rather than deciding the unknown case for itself.
func TaskHashFor(task string) string {
	task = strings.TrimSpace(task)
	if task == "" {
		return ""
	}
	return Hash(task)
}

// taskHashFallback identifies an example whose task nobody named. Domain and
// source stay in the key, so a Go answer and a Rust answer that happen to share
// text are still two examples, and a corpus written before #973 keys the same
// way it always did. What it cannot do is tell two tasks in one domain apart,
// which is exactly why a writer that knows the task passes TaskHashFor.
func taskHashFallback(domain, source string) string {
	return Hash(domain + "\x00" + source)
}

// The dedup sidecar holds only the two hashes Add compares, so a duplicate
// check reads tens of bytes per example rather than unmarshalling every stored
// candidate. Rescanning the corpus made filling it quadratic (#796).
const (
	idxMagic = "hydra-evalset-idx 1 "
	// Fixed width, so committing a new corpus size is one WriteAt.
	idxHdrLen = len(idxMagic) + 20 + 1
	// maxLineBytes bounds one record. A candidate is a source file, and a
	// bufio.Scanner refuses a longer line rather than truncating it.
	maxLineBytes = 16 << 20
)

func indexPath(corpus string) string { return corpus + ".idx" }

func idxHeader(corpusSize int64) []byte {
	return []byte(fmt.Sprintf("%s%020d\n", idxMagic, corpusSize))
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// dedupKey identifies an example for dedup. Not fixed width: a caller may set
// its own TaskHash, and a wrong-length key would silently corrupt the sidecar.
func dedupKey(taskHash, candidateHash string) string {
	return taskHash + ":" + candidateHash
}

// loadKeys returns the corpus's dedup keys, rebuilding the sidecar when it is
// absent, malformed, or does not describe this corpus size. The corpus is
// append-only, so size equality is exact currency and costs one stat.
func loadKeys(corpus string, corpusSize int64) (map[string]struct{}, error) {
	raw, err := os.ReadFile(indexPath(corpus))
	if err == nil && len(raw) >= idxHdrLen && string(raw[:len(idxMagic)]) == idxMagic {
		n, perr := strconv.ParseInt(strings.TrimSpace(string(raw[len(idxMagic):idxHdrLen])), 10, 64)
		if perr == nil && n == corpusSize {
			keys := make(map[string]struct{})
			for _, line := range strings.Split(string(raw[idxHdrLen:]), "\n") {
				if line != "" {
					keys[line] = struct{}{}
				}
			}
			return keys, nil
		}
	}
	return rebuildIndex(corpus, corpusSize)
}

// rebuildIndex derives the sidecar from the corpus, decoding only the two hash
// fields. Runs once per staleness: no sidecar yet, or a crash between the
// corpus append and the header commit.
func rebuildIndex(corpus string, corpusSize int64) (map[string]struct{}, error) {
	keys := make(map[string]struct{})
	var order []string

	f, err := os.Open(corpus)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var rec struct {
				TaskHash      string `json:"task_hash"`
				CandidateHash string `json:"candidate_hash"`
			}
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue // a torn tail must not hide the corpus before it
			}
			k := dedupKey(rec.TaskHash, rec.CandidateHash)
			if _, seen := keys[k]; !seen {
				keys[k] = struct{}{}
				order = append(order, k)
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return keys, writeIndex(corpus, order, corpusSize)
}

func writeIndex(corpus string, keys []string, corpusSize int64) error {
	var b bytes.Buffer
	b.Write(idxHeader(corpusSize))
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('\n')
	}
	tmp := indexPath(corpus) + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, indexPath(corpus))
}

// commitKey appends the key, then rewrites the header. Header last, because it
// is the commit: a crash before it leaves the size stale and the next Add
// rebuilds, where a crash after would claim a key the corpus does not hold.
func commitKey(corpus, key string, corpusSize int64) error {
	// No O_CREATE: loadKeys has already written a headered sidecar, so a
	// missing one here is a real error rather than something to paper over
	// by writing a key where the header belongs.
	f, err := os.OpenFile(indexPath(corpus), os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if _, err := f.WriteString(key + "\n"); err != nil {
		return err
	}
	_, err = f.WriteAt(idxHeader(corpusSize), 0)
	return err
}

// Add appends an example unless an identical (task, candidate) pair is already
// present, and reports whether it wrote. Re-running the same verification is
// normal and must not inflate the corpus, a duplicated example would weight
// that case twice in anything computed from the set.
// ignoreCorpusDir keeps a corpus out of version control.
//
// hyverify's default puts one inside the repository it verifies, and an Example
// carries the whole text of the file it judged, so `git add -A` would commit
// the user's own source back to them, PII-marked records included. Self-ignoring
// rather than an entry in the repository's .gitignore, so it needs nothing from
// the repository and works for any --out path.
//
// Rewritten whenever absent rather than only at creation, which also guards a
// corpus that predates this. Sharing one is meant to go through an explicit
// opt-in and a separate redacted corpus, never this file, so restoring the
// guard is the design rather than an override of it.
//
// Best effort: the example is the work, and failing to write a guard must not
// lose a verdict.
func ignoreCorpusDir(dir string) {
	p := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(p); err == nil {
		return
	}
	_ = os.WriteFile(p, []byte("*\n"), 0o600)
}

func Add(path string, e Example) (bool, error) {
	if strings.TrimSpace(e.Candidate) == "" {
		return false, ErrNoCandidate
	}
	e.V = SchemaVersion
	if e.TS == "" {
		e.TS = time.Now().UTC().Format(time.RFC3339)
	}
	e.CandidateHash = Hash(e.Candidate)
	e.Domain = domainOf(e.Domain)
	if strings.TrimSpace(e.Task) == "" {
		e.Task = ""
	}
	if e.TaskHash == "" {
		e.TaskHash = TaskHashFor(e.Task)
	}
	if e.TaskHash == "" {
		e.TaskHash = taskHashFallback(hashedDomain(e.Domain), e.Source)
	}
	if !e.PII {
		e.PII = policy.Classify(e.Candidate).PII || policy.Classify(e.Task).PII
	}
	// Half a pair is unusable either way, and keeping it would make every
	// reader re-check what the writer already knows.
	if e.Embedding == "" || e.EmbedModel == "" {
		e.Embedding, e.EmbedModel = "", ""
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	line := append(raw, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	ignoreCorpusDir(filepath.Dir(path))
	// Corpus and sidecar must not diverge, and under O_APPEND two hyctl
	// processes can interleave: the kernel writes at the end as it is at write
	// time. The same hazard internal/payload takes a store-wide lock against.
	lock, err := util.Lock(util.LockPath(path))
	if err != nil {
		return false, err
	}
	defer lock.Unlock()

	size := fileSize(path)
	keys, err := loadKeys(path, size)
	if err != nil {
		return false, err
	}
	key := dedupKey(e.TaskHash, e.CandidateHash)
	if _, dup := keys[key]; dup {
		return false, nil
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	return true, commitKey(path, key, size+int64(len(line)))
}

// Load reads every example. A missing file is not an error, nothing has been
// verified yet.
func Load(path string) ([]Example, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []Example
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Example
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue // a torn tail must not hide the corpus before it
		}
		if e.Harness == "" {
			e.Harness = HarnessDirect
		}
		e.Domain = domainOf(e.Domain)
		out = append(out, e)
	}
	return out, sc.Err()
}

// domainOf reads an old bare-extension row as its code.<ext> key (#1512); an
// empty domain stays empty, since nobody named one.
func domainOf(d string) string {
	if strings.TrimSpace(d) == "" {
		return ""
	}
	return trust.Domain(d)
}

// hashedDomain is the key a fallback task hash was built on before #1512, so
// code.go hashes as go and a row re-added after the upgrade still dedups.
func hashedDomain(d string) string {
	if rest, ok := strings.CutPrefix(d, "code."); ok && trust.Domain(rest) == d {
		return rest
	}
	return d
}

// DomainStat summarises one domain's examples.
type DomainStat struct {
	Domain   string  `json:"domain"`
	Total    int     `json:"total"`
	Passed   int     `json:"passed"`
	Failed   int     `json:"failed"`
	PassRate float64 `json:"pass_rate"`
	WithPII  int     `json:"with_pii"`
}

// EnumStat is one enum's progress toward a sample its routing choice could be
// fitted from.
type EnumStat struct {
	Enum     string  `json:"enum"`
	Total    int     `json:"total"`
	Passed   int     `json:"passed"`
	PassRate float64 `json:"pass_rate"`

	// PerHead counts examples per head, and Comparable is how many of those
	// heads clear MinObservationsPerHead.
	PerHead    map[string]int `json:"per_head"`
	Comparable int            `json:"comparable_heads"`
	Ready      bool           `json:"ready"`
}

// Readiness reports per enum whether its examples could yet support fitting a
// routing choice, most examples first. Those with no recorded enum count under
// "(none)": still ground truth, but nothing can route on them.
func Readiness(examples []Example) []EnumStat {
	acc := map[string]*EnumStat{}
	for _, e := range examples {
		k := e.Enum
		if k == "" {
			k = "(none)"
		}
		s := acc[k]
		if s == nil {
			s = &EnumStat{Enum: k, PerHead: map[string]int{}}
			acc[k] = s
		}
		s.Total++
		if e.Passed {
			s.Passed++
		}
		h := e.Head
		if h == "" {
			h = "(none)"
		}
		s.PerHead[h]++
	}
	out := make([]EnumStat, 0, len(acc))
	for _, s := range acc {
		if s.Total > 0 {
			s.PassRate = float64(s.Passed) / float64(s.Total)
		}
		for h, n := range s.PerHead {
			// An unattributed head is not a head one could route to, so it
			// never counts toward comparability however many examples it has.
			if h != "(none)" && n >= MinObservationsPerHead {
				s.Comparable++
			}
		}
		s.Ready = s.Enum != "(none)" && s.Comparable >= MinComparableHeads
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Enum < out[j].Enum
	})
	return out
}

// Stats summarises the corpus by domain, largest first.
func Stats(examples []Example) []DomainStat {
	acc := map[string]*DomainStat{}
	for _, e := range examples {
		d := e.Domain
		if d == "" {
			d = "(none)"
		}
		s := acc[d]
		if s == nil {
			s = &DomainStat{Domain: d}
			acc[d] = s
		}
		s.Total++
		if e.Passed {
			s.Passed++
		} else {
			s.Failed++
		}
		if e.PII {
			s.WithPII++
		}
	}
	out := make([]DomainStat, 0, len(acc))
	for _, s := range acc {
		if s.Total > 0 {
			s.PassRate = float64(s.Passed) / float64(s.Total)
		}
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Domain < out[j].Domain
	})
	return out
}

// ThinBelow is the answer count under which a HarnessStat row is marked thin.
const ThinBelow = 10

// HarnessStat is one (head, harness, edit format, kind of work) cell of the corpus,
// so one model through two harnesses reads as two rows.
type HarnessStat struct {
	Head       string  `json:"head"`
	Harness    string  `json:"harness"`
	EditFormat string  `json:"edit_format"`
	Kind       string  `json:"kind"`
	N          int     `json:"n"`
	Passed     int     `json:"passed"`
	PassRate   float64 `json:"pass_rate"`
	Lower95    float64 `json:"lower95"` // Wilson, two-sided 95%
	Thin       bool    `json:"thin"`
}

type harnessKey struct{ head, harness, format, kind string }

// HarnessStats groups examples by head, harness, edit format and kind of work,
// sorted on those four. A missing head or kind is "(none)"; a missing harness is direct.
func HarnessStats(examples []Example) []HarnessStat {
	acc := map[harnessKey]*HarnessStat{}
	for _, e := range examples {
		k := harnessKey{e.Head, e.Harness, e.EditFormat, e.Domain}
		if k.head == "" {
			k.head = "(none)"
		}
		if k.harness == "" {
			k.harness = HarnessDirect
		}
		if k.kind == "" {
			k.kind = "(none)"
		}
		s := acc[k]
		if s == nil {
			s = &HarnessStat{Head: k.head, Harness: k.harness, EditFormat: k.format, Kind: k.kind}
			acc[k] = s
		}
		s.N++
		if e.Passed {
			s.Passed++
		}
	}
	out := make([]HarnessStat, 0, len(acc))
	for _, s := range acc {
		s.PassRate = float64(s.Passed) / float64(s.N)
		s.Lower95, _, _ = stats.Wilson(s.Passed, s.N, stats.Z95) // 0 <= Passed <= N, N > 0
		s.Thin = s.N < ThinBelow
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Head != b.Head {
			return a.Head < b.Head
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Harness != b.Harness {
			return a.Harness < b.Harness
		}
		return a.EditFormat < b.EditFormat
	})
	return out
}

// TrainStat is one embedding model's share of the corpus. Never aggregated
// across models: two models put one sentence in different spaces, so a total
// summed over both describes a corpus that does not exist.
type TrainStat struct {
	Model   string         `json:"model"`
	Dim     int            `json:"dim"`
	Total   int            `json:"total"`
	PerEnum map[string]int `json:"per_enum"`

	// MixedDims is a second vector length under one model name. Cosine between
	// two lengths is not a worse number, it is undefined, so the count is
	// reported carrying this rather than quietly filtered.
	MixedDims bool `json:"mixed_dims,omitempty"`

	// Separable says the vectors span more than one enum. One enum is not a
	// choice, so a classifier fitted on it can only answer what it was given. A
	// floor above two is a number to measure on a held-out split, not assert.
	Separable bool `json:"separable"`
}

// Trainable reports what a prompt classifier could be fitted on. Readiness asks
// the different question of whether a routing table can be fitted from
// outcomes; this asks whether the corpus holds any vectors at all.
func Trainable(examples []Example) []TrainStat {
	acc := map[string]*TrainStat{}
	for _, e := range examples {
		if e.EmbedModel == "" {
			continue
		}
		v := util.DecodeVec(e.Embedding)
		if len(v) == 0 {
			continue
		}
		s := acc[e.EmbedModel]
		if s == nil {
			s = &TrainStat{Model: e.EmbedModel, Dim: len(v), PerEnum: map[string]int{}}
			acc[e.EmbedModel] = s
		}
		if len(v) != s.Dim {
			s.MixedDims = true
		}
		s.Total++
		k := e.Enum
		if k == "" {
			k = "(none)"
		}
		s.PerEnum[k]++
	}
	out := make([]TrainStat, 0, len(acc))
	for _, s := range acc {
		named := 0
		for k := range s.PerEnum {
			if k != "(none)" {
				named++
			}
		}
		s.Separable = named >= 2
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		return out[i].Model < out[j].Model
	})
	return out
}
