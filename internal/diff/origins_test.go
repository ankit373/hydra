// SPDX-License-Identifier: MIT

package diff

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestOrigins(t *testing.T) {
	for _, tc := range []struct {
		old, new string
		want     []int
	}{
		{"a\r\nb\nc\n", "a\nb\nc\n", []int{0, 1, 2}},
		{"a\nb\nc\nd\n", "a\nX\nc\nd\ne\n", []int{0, -1, 2, 3, -1}},
		{"a\nb\nc\n", "c\n", []int{2}},
		{"", "a\n", []int{-1}},
	} {
		if got, ok := Origins([]byte(tc.old), []byte(tc.new)); !ok || !slices.Equal(got, tc.want) {
			t.Errorf("Origins(%q, %q) = %v, %v, want %v", tc.old, tc.new, got, ok, tc.want)
		}
	}
}

func TestOrigins_RefusesWhatIsTooLargeToMatch(t *testing.T) {
	var a, b strings.Builder
	for i := range 2100 {
		fmt.Fprintf(&a, "old %d\n", i)
		fmt.Fprintf(&b, "new %d\n", i)
	}
	if from, ok := Origins([]byte(a.String()), []byte(b.String())); ok {
		t.Errorf("matched %d lines past maxCells", len(from))
	}
}
