// SPDX-License-Identifier: MIT

package classify

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/ankit373/hydra/internal/trust"
)

// BasisRule marks a kind named by the plain rules below, with no model asked;
// BasisExamples one the nearest verified examples agreed on.
const (
	BasisRule     = "rule"
	BasisExamples = "examples"
)

// KindGuess is the kind of work a prompt asks for and how it was named. Sure
// is false when no rule fired or rules for two kinds did; Kind is then empty.
type KindGuess struct {
	Kind  string `json:"kind,omitempty"`
	Area  string `json:"area,omitempty"`
	Basis string `json:"basis"`
	Sure  bool   `json:"sure"`
	Rule  string `json:"rule,omitempty"`
}

// kindRule is one named matcher. Any pattern fires it. withSource also needs
// a fenced block to work on, so "in 50 words" alone is not a summary; whole
// reads the fenced blocks too, which only the code-shape rules do.
type kindRule struct {
	name       string
	kind       string
	withSource bool
	whole      bool
	patterns   []*regexp.Regexp
}

func rx(exprs ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(exprs))
	for i, e := range exprs {
		out[i] = regexp.MustCompile(`(?i)` + e)
	}
	return out
}

const codeExt = `go|py|ts|tsx|js|jsx|rs|java|kt|c|cc|cpp|h|hpp|cs|rb|php|swift|scala|sh|sql`

// kindRules is the data a new phrase is added to, one line each.
var kindRules = []kindRule{
	{name: "diff", kind: "code", whole: true, patterns: rx("(?m)^```(diff|patch)\\b", `(?m)^(\+\+\+ b/|--- a/|@@ -\d)`)},
	{name: "code-block", kind: "code", whole: true, patterns: rx("(?m)^```(" + codeExt + `|golang|python|typescript|javascript|rust|bash)\s*$`)},
	{name: "code-file", kind: "code", patterns: rx(`\b[A-Za-z_][\w/-]*\.(` + codeExt + `)\b`)},
	{name: "translate", kind: "translation", patterns: rx(`\btranslat\w*\b.*\b(into|to)\s+\w+`)},
	{name: "extract", kind: "extraction", patterns: rx(`\bextract\b`, `\bpull out\b`, `\bas json\b`, `\bfields?\s*:`)},
	{name: "classify", kind: "classification", patterns: rx(`\bclassify\b`, `\blabel (this|these|each|it|every)\b`, `\bwhich category\b`, `\b(labels|categories)\s*:`)},
	{name: "summarise", kind: "summary", patterns: rx(`\bsummar(is|iz)e\b`, `\bsummary of\b`, `\btl;?dr\b`)},
	{name: "summary-length", kind: "summary", withSource: true, patterns: rx(`\bin \d+ words\b`)},
	{name: "draft", kind: "writing", patterns: rx(`\bdraft\b`, `\bwrite (a |an )?(reply|response|email|letter|post)\b`, `\brewrite\b`)},
	{name: "analyse", kind: "analysis", patterns: rx(`\bcompare\b`, `\bwhy did\b`, `\banaly[sz]e\b`)},
	{name: "question", kind: "answer", withSource: true, patterns: rx(`\?\s*$`, `^\s*(what|who|when|where|which|how|does|is|are|can)\b`)},
}

var fencedSource = regexp.MustCompile("(?m)^```")

// KindOf names the kind of work a prompt asks for with plain rules. Tool
// definitions decide alone: whatever the text says, the head runs a loop.
func KindOf(prompt string, hasTools bool) KindGuess {
	if hasTools {
		return KindGuess{Kind: "agent", Basis: BasisRule, Sure: true, Rule: "tools"}
	}
	instruction := instructionOf(prompt)
	hasSource := fencedSource.MatchString(prompt)
	kinds := map[string]bool{}
	var fired []string
	for _, r := range kindRules {
		if r.withSource && !hasSource {
			continue
		}
		text := instruction
		if r.whole {
			text = prompt
		}
		for _, p := range r.patterns {
			if p.MatchString(text) {
				kinds[r.kind] = true
				fired = append(fired, r.name)
				break
			}
		}
	}
	g := KindGuess{Basis: BasisRule, Rule: strings.Join(fired, ",")}
	if len(kinds) == 1 {
		for k := range kinds {
			g.Kind, g.Sure = k, true
		}
	}
	return g
}

// instructionOf drops fenced blocks, so words inside the source being worked
// on never name the kind.
func instructionOf(prompt string) string {
	var b strings.Builder
	inFence := false
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// KindShare and KindMinVotes are how clearly the nearest examples must agree:
// one kind holding this share of the votes, from at least this many examples.
const (
	KindShare    = 0.7
	KindMinVotes = MinNeighbours
)

// KindNear lets the k nearest verified examples vote on the kind. Sure only
// when the neighbourhood is closer than the corpus baseline and one kind holds
// KindShare of the votes; the area is theirs when they agree on it too.
func KindNear(c *Corpus, vec []float32) KindGuess {
	return c.kindNear(vec, -1, KindShare)
}

func (c *Corpus) kindNear(vec []float32, holdOut int, share float64) KindGuess {
	g := KindGuess{Basis: BasisExamples}
	if c == nil {
		return g
	}
	idx, _, err := c.nearest(vec, DefaultK, holdOut)
	if err != nil {
		return g
	}
	kinds, areas := map[string]int{}, map[string]map[string]int{}
	votes := 0
	for _, i := range idx {
		kind, area, ok := kindKey(c.Examples[i].Domain)
		if !ok {
			continue
		}
		votes++
		kinds[kind]++
		if areas[kind] == nil {
			areas[kind] = map[string]int{}
		}
		areas[kind][area]++
	}
	top, n := majority(kinds)
	if n < KindMinVotes || float64(n) < share*float64(votes) {
		g.Rule = fmt.Sprintf("%d of %d", n, votes)
		return g
	}
	g.Kind, g.Sure, g.Rule = top, true, fmt.Sprintf("%d of %d", n, votes)
	g.Area = trust.DefaultArea
	if area, m := majority(areas[top]); float64(m) >= share*float64(n) {
		g.Area = area
	}
	return g
}

// majority is the key with the most votes, ties to the smaller key.
func majority(votes map[string]int) (string, int) {
	best, n := "", 0
	for k, v := range votes {
		if v > n || (v == n && k < best) {
			best, n = k, v
		}
	}
	return best, n
}

// kindKey splits a <kind>.<area> domain, refusing a kind outside trust.Kinds.
func kindKey(domain string) (kind, area string, ok bool) {
	kind, area, _ = strings.Cut(trust.Domain(domain), ".")
	if !slices.Contains(trust.Kinds, kind) {
		return "", "", false
	}
	return kind, cmp.Or(area, trust.DefaultArea), true
}

// Classify names the kind of work: the rules first, then the nearest verified
// examples when the rules are not sure. Not sure when neither is.
func Classify(prompt string, hasTools bool, vec []float32, c *Corpus) KindGuess {
	rules := KindOf(prompt, hasTools)
	if rules.Sure {
		return rules
	}
	if g := KindNear(c, vec); g.Sure {
		return g
	}
	return rules
}
