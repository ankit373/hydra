// SPDX-License-Identifier: MIT

package trust

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/config"
)

// defaultCorrelationDiscount is FamilyDiscount's fallback below minCoAgreementSamples.
const defaultCorrelationDiscount = 0.5

// minCoAgreementSamples: below this many same-family pairs, trust the flat default.
const minCoAgreementSamples = 20

// criticalCoupling: past this measured excess agreement, a family is flagged
// as effectively one vote. A practical threshold, not one derived from an
// Ising phase-transition calculation.
const criticalCoupling = 0.7

// ClusterByAgreement greedily groups indices into texts whose entries equiv
// treats as the same answer, shared by Run's own co-agreement recording and
// any ensembling caller (e.g. swarm.CalibratedJudge) that needs the same grouping.
func ClusterByAgreement(texts []string, equiv AnswerEquivalence) [][]int {
	if equiv == nil {
		equiv = TextEquivalence
	}
	var groups [][]int
	for i, t := range texts {
		placed := false
		for gi, g := range groups {
			if equiv(texts[g[0]], t) {
				groups[gi] = append(g, i)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, []int{i})
		}
	}
	return groups
}

type coAgreementSource struct {
	ID      string `json:"id"`
	Family  string `json:"family"`
	Cluster int    `json:"cluster"`
}

// coAgreementRecord is one task's participants, grouped by agreement.
type coAgreementRecord struct {
	TS      string              `json:"ts"`
	Domain  string              `json:"domain"`
	Sources []coAgreementSource `json:"sources"`
}

// DefaultCoAgreementPath is where co-agreement observations are persisted.
func DefaultCoAgreementPath() string {
	return filepath.Join(config.Dir(), "coagreement.jsonl")
}

// RecordCoAgreement clusters one task's answers by agreement and appends the
// observation, best-effort, since a logging failure must never affect the
// ensemble it observes. Sources with an empty Family are dropped: a repeat
// vote is only ever discounted when a family is known, so an unfamilied
// source carries no correlation signal to record.
func RecordCoAgreement(path, domain string, ids, families, texts []string, equiv AnswerEquivalence) {
	if path == "" {
		return
	}
	rec, ok := newCoAgreementRecord(domain, ids, families, texts, equiv)
	if !ok {
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(string(raw) + "\n")
}

// newCoAgreementRecord is one task's observation, or false when fewer than two
// familied sources took part, so the file and the in-memory tally agree.
func newCoAgreementRecord(domain string, ids, families, texts []string, equiv AnswerEquivalence) (coAgreementRecord, bool) {
	if len(ids) < 2 {
		return coAgreementRecord{}, false
	}
	groups := ClusterByAgreement(texts, equiv)
	clusterOf := make([]int, len(texts))
	for gi, g := range groups {
		for _, idx := range g {
			clusterOf[idx] = gi
		}
	}
	rec := coAgreementRecord{TS: time.Now().UTC().Format(time.RFC3339), Domain: domain}
	for i := range ids {
		if families[i] == "" {
			continue
		}
		rec.Sources = append(rec.Sources, coAgreementSource{ID: ids[i], Family: families[i], Cluster: clusterOf[i]})
	}
	return rec, len(rec.Sources) >= 2
}

// CoAgreement is co-agreement observations held in memory: the family discount
// fitted from labelled data, with the math FamilyDiscount applies to the file.
// Not safe for concurrent use.
type CoAgreement struct {
	records  []coAgreementRecord
	discount map[string]float64 // per family, cleared by Add
}

// Add records one task's answers, as RecordCoAgreement would append them.
func (c *CoAgreement) Add(domain string, ids, families, texts []string, equiv AnswerEquivalence) {
	if rec, ok := newCoAgreementRecord(domain, ids, families, texts, equiv); ok {
		c.records = append(c.records, rec)
		c.discount = nil
	}
}

// Discount is FamilyDiscount over the observations added, computed once per family.
func (c *CoAgreement) Discount(family string) float64 {
	if d, ok := c.discount[family]; ok {
		return d
	}
	if c.discount == nil {
		c.discount = map[string]float64{}
	}
	d := discountFrom(c.records, family, nil)
	c.discount[family] = d
	return d
}

type coAgreementCacheEntry struct {
	records []coAgreementRecord
	modTime time.Time
	size    int64
}

var (
	coAgreementCacheMu sync.Mutex
	coAgreementCache   = map[string]coAgreementCacheEntry{}
)

// loadCoAgreement reads and caches coagreement.jsonl per path, keyed on
// mtime+size. One SPRT run can call FamilyDiscount once per
// repeated-family source while the file is otherwise untouched (the run's own
// RecordCoAgreement append happens only after sampling finishes), and swarm's
// judge does the same, without this, every one of those calls re-reads and
// re-parses the same file from scratch. A real append (mtime or size changes)
// invalidates the cache on the next call.
func loadCoAgreement(path string) []coAgreementRecord {
	info, statErr := os.Stat(path)
	if statErr == nil {
		coAgreementCacheMu.Lock()
		if cached, ok := coAgreementCache[path]; ok && cached.modTime.Equal(info.ModTime()) && cached.size == info.Size() {
			coAgreementCacheMu.Unlock()
			return cached.records
		}
		coAgreementCacheMu.Unlock()
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []coAgreementRecord
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var r coAgreementRecord
		if json.Unmarshal([]byte(line), &r) != nil {
			continue
		}
		out = append(out, r)
	}
	relabel(out)

	if statErr == nil {
		coAgreementCacheMu.Lock()
		coAgreementCache[path] = coAgreementCacheEntry{records: out, modTime: info.ModTime(), size: info.Size()}
		coAgreementCacheMu.Unlock()
	}
	return out
}

// relabel gives every record of a source the family its newest record names. Records
// from before families were the model's vendor name the provider it was reached through.
func relabel(records []coAgreementRecord) {
	latest := map[string]string{}
	for _, r := range records {
		for _, s := range r.Sources {
			latest[s.ID] = s.Family
		}
	}
	for _, r := range records {
		for i, s := range r.Sources {
			r.Sources[i].Family = latest[s.ID]
		}
	}
}

// measureCoupling is every family's coupling in one pass. Pairs inside some other
// family are neither: counted as different they raise that rate, and hide a coupling.
// known is the family of each source by ID, which wins over the one recorded.
func measureCoupling(records []coAgreementRecord, known map[string]string) map[string]FamilyCouplingResult {
	familyOf := func(s coAgreementSource) string {
		if f, ok := known[s.ID]; ok {
			return f
		}
		return s.Family
	}
	type tally struct{ agree, total int }
	add := func(t *tally, agreed bool) {
		t.total++
		if agreed {
			t.agree++
		}
	}
	same, different := map[string]*tally{}, &tally{}
	for _, r := range records {
		for i, a := range r.Sources {
			for _, b := range r.Sources[i+1:] {
				agreed, fam := a.Cluster == b.Cluster, familyOf(a)
				if fam != familyOf(b) {
					add(different, agreed)
					continue
				}
				if same[fam] == nil {
					same[fam] = &tally{}
				}
				add(same[fam], agreed)
			}
		}
	}

	differentRate := 0.0
	if different.total > 0 {
		differentRate = float64(different.agree) / float64(different.total)
	}
	out := make(map[string]FamilyCouplingResult, len(same))
	for fam, t := range same {
		if t.total < minCoAgreementSamples {
			out[fam] = FamilyCouplingResult{}
			continue
		}
		j := min(max(float64(t.agree)/float64(t.total)-differentRate, 0), 1)
		out[fam] = FamilyCouplingResult{J: j, OK: true, Warn: j >= criticalCoupling}
	}
	return out
}

// FamilyCouplingResult is one family's measured excess agreement: how often two of its
// sources agree, less how often two sources of different families do. OK is false below
// minCoAgreementSamples pairs; Warn says its members are effectively one vote.
type FamilyCouplingResult struct {
	J    float64
	OK   bool
	Warn bool
}

// AllFamilyCoupling measures every family observed in the log.
func AllFamilyCoupling(path string) map[string]FamilyCouplingResult {
	return measureCoupling(loadCoAgreement(path), nil)
}

// FamilyDiscount replaces the flat correlation constant: 1-J, so a family
// with no measured excess correlation (J=0) is not discounted at all, and a
// family whose members are nearly always identical (J→1) contributes almost
// nothing on a repeat vote. Falls back to defaultCorrelationDiscount below
// minCoAgreementSamples. known is each current source's family by ID, so history
// recorded under another name for it still counts.
func FamilyDiscount(path, family string, known map[string]string) float64 {
	return discountFrom(loadCoAgreement(path), family, known)
}

func discountFrom(records []coAgreementRecord, family string, known map[string]string) float64 {
	c := measureCoupling(records, known)[family]
	if !c.OK {
		return defaultCorrelationDiscount
	}
	return 1 - c.J
}

// KnownFamilies returns the distinct families observed in the co-agreement
// log, sorted, for a caller (e.g. `hyctl trust calibration`) that lists
// AllFamilyCoupling in a stable order.
func KnownFamilies(path string) []string {
	seen := map[string]bool{}
	for _, r := range loadCoAgreement(path) {
		for _, s := range r.Sources {
			seen[s.Family] = true
		}
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}
