// SPDX-License-Identifier: MIT

package cache

import (
	"slices"
	"strings"
	"unicode"

	"github.com/ankit373/hydra/internal/retrieve"
)

// sameMarks reports whether two prompts carry the same symbols between the same
// words. The tokenizer drops every symbol, so "12 * 4" and "12 + 4" reach
// sameQuestion as one question (#2350).
func sameMarks(a, b string) bool { return slices.Equal(marks(a), marks(b)) }

// marks lists each symbol with the word on either side, lowercased, which ties it to
// its place. Function words are passed over, but not a single letter: in "a < b" it
// is an operand. A run too long for the tokenizer is listed too, since it drops that.
func marks(normalized string) []string {
	rs := []rune(normalized)
	var out []string
	pending := 0 // out[pending:] still waits for the word on its right
	word := ""
	for i := 0; i < len(rs); {
		r := rs[i]
		if isWord(r) {
			start := i
			for i < len(rs) && isWord(rs[i]) {
				i++
			}
			w := strings.ToLower(string(rs[start:i]))
			if stopwords[w] && len(w) > 1 {
				continue
			}
			word = w
			for ; pending < len(out); pending++ {
				out[pending] += " " + word
			}
			if len(word) > retrieve.MaxTermLen {
				out = append(out, word)
				pending = len(out)
			}
			continue
		}
		if !unicode.IsSpace(r) && !endsPhrase(rs, i) {
			out = append(out, word+" "+string(r))
		}
		i++
	}
	return out
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// endsPhrase reports ordinary punctuation: the last thing in the prompt, or written
// against a word with a space after it. "3.5", "a ? b" and "5!" are not, so they count.
func endsPhrase(rs []rune, i int) bool {
	if !strings.ContainsRune(".,;:?", rs[i]) {
		return false
	}
	return i+1 == len(rs) || (i > 0 && isWord(rs[i-1]) && unicode.IsSpace(rs[i+1]))
}
