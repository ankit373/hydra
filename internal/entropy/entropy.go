// SPDX-License-Identifier: MIT

// Package entropy estimates how many tokens a text is.
package entropy

// TokenEstimate approximates token count as bytes/4 (the same heuristic the agy
// executor uses). It is a proxy, not a real tokenizer.
func TokenEstimate(text string) int { return len(text) / 4 }
