// SPDX-License-Identifier: MIT

package cache

import (
	"slices"
	"strings"

	"github.com/ankit373/hydra/internal/retrieve"
)

// sameWording reports whether two prompts use the same function words between the
// same words: "from staging to prod" is not "to staging from prod" (#2459).
func sameWording(a, b string) bool { return slices.Equal(wording(a), wording(b)) }

// wording is every word but "the", which a restatement drops freely, and the
// referents, which sameReferents compares.
func wording(normalized string) []string {
	return slices.DeleteFunc(unframed(normalized), func(w string) bool {
		_, referent := referents[w]
		return referent || w == "the"
	})
}

// unframed is a prompt's words without the few openings and endings known to leave
// the question alone. Any other difference counts, since a refusal costs one model
// call and a wrong match serves a wrong answer.
func unframed(normalized string) []string {
	// Lowercased first, or HowTo is also split into two function words and HOWTO is not.
	words := retrieve.Tokenize(strings.ToLower(normalized))
	request := false
	for _, opening := range [][]string{{"please"}, {"can", "you"}, {"could", "you"}, {"please"}} {
		if startsWith(words, opening...) {
			words, request = words[len(opening):], true
		}
	}
	words = trimEnd(words, "please")
	// Only on a request: "what does the policy do for me" asks about me.
	if request {
		words = trimEnd(words, "for", "me")
	}
	switch {
	case startsWith(words, "how", "do", "i"), startsWith(words, "how", "can", "i"):
		return append([]string{"how", "to"}, words[3:]...)
	case startsWith(words, "what", "is", "the"):
		return words[2:]
	}
	return words
}

func startsWith(words []string, prefix ...string) bool {
	return len(words) >= len(prefix) && slices.Equal(words[:len(prefix)], prefix)
}

func trimEnd(words []string, suffix ...string) []string {
	if n := len(words) - len(suffix); n >= 0 && slices.Equal(words[n:], suffix) {
		return words[:n]
	}
	return words
}
