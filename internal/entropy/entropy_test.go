// SPDX-License-Identifier: MIT

package entropy

import (
	"strings"
	"testing"
)

func TestTokenEstimate_FourBytesPerToken(t *testing.T) {
	for text, want := range map[string]int{"": 0, "abc": 0, "abcd": 1, strings.Repeat("a", 4000): 1000} {
		if got := TokenEstimate(text); got != want {
			t.Errorf("TokenEstimate(%d bytes) = %d, want %d", len(text), got, want)
		}
	}
}
