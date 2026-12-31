// SPDX-License-Identifier: MIT

package diff

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// numbered is n distinct lines, each with prefix.
func numbered(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s %d", prefix, i)
	}
	return out
}

func text(lines []string) []byte { return []byte(strings.Join(lines, "\n") + "\n") }

// Two small changes far apart used to count every line between them, because
// the region was too large for the LCS table (#2343).
func TestCount_SmallChangesInALargeFile(t *testing.T) {
	before := numbered("line", 3000)
	after := append([]string(nil), before...)
	after[0], after[2999] = "new first", "new last"

	added, removed, exact := Count(text(before), text(after))
	if added != 2 || removed != 2 || !exact {
		t.Errorf("Count = +%d/-%d, exact %v, want +2/-2 exact", added, removed, exact)
	}
}

// Past the limit the count is an upper bound and says so, without a long search.
func TestCount_FullRewriteOfALargeFileIsBounded(t *testing.T) {
	before, after := numbered("old", 100_000), numbered("new", 90_000)
	start := time.Now()
	added, removed, exact := Count(text(before), text(after))
	if added != 90_000 || removed != 100_000 || exact {
		t.Errorf("Count = +%d/-%d, exact %v, want +90000/-100000 as an upper bound", added, removed, exact)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("took %v", took)
	}
}

// Line endings and a missing last newline count the same on both paths.
func TestCount_LineEndings(t *testing.T) {
	for _, n := range []int{3, 3000} {
		before := numbered("line", n)
		after := append([]string(nil), before...)
		after[0], after[n-1] = "new first", "new last"
		crlf := []byte(strings.ReplaceAll(string(text(before)), "\n", "\r\n"))
		open := []byte(strings.TrimSuffix(string(text(after)), "\n"))

		if a, r, _ := Count(crlf, text(before)); a != 0 || r != 0 {
			t.Errorf("%d lines, CRLF against LF: +%d/-%d, want no change", n, a, r)
		}
		if a, r, _ := Count(crlf, open); a != 2 || r != 2 {
			t.Errorf("%d lines, no newline at the end: +%d/-%d, want +2/-2", n, a, r)
		}
	}
}

// randomEdit deletes, inserts and replaces a few lines of before. Few distinct
// lines, so the two sides have many ways to line up.
func randomEdit(r *rand.Rand, before []string) []string {
	var after []string
	for _, l := range before {
		switch r.Intn(8) {
		case 0:
		case 1:
			after = append(after, l, fmt.Sprint(r.Intn(5)))
		case 2:
			after = append(after, fmt.Sprint(r.Intn(5)))
		default:
			after = append(after, l)
		}
	}
	return after
}

func randomLines(r *rand.Rand, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprint(r.Intn(5))
	}
	return out
}

// The search and the LCS table are two routes to one number.
func TestDistance_MatchesTheTable(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 500 {
		a := randomLines(r, r.Intn(40))
		b := randomEdit(r, a)
		want := 0
		for _, o := range middle(a, b) {
			if o.kind != opEqual {
				want++
			}
		}
		if got, ok := distance(a, b, len(a)+len(b)); got != want || !ok {
			t.Fatalf("distance = %d, %v, want %d\n a=%q\n b=%q", got, ok, want, a, b)
		}
		if want > 0 {
			if _, ok := distance(a, b, want-1); ok {
				t.Fatalf("a limit of %d was not kept for a distance of %d", want-1, want)
			}
		}
	}
}

func TestCount_MatchesGitNumstat(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed on this machine")
	}
	r := rand.New(rand.NewSource(2))
	dir := t.TempDir()
	for i, n := range []int{5, 20, 60, 200, 2500, 4000} {
		before := randomLines(r, n)
		after := randomEdit(r, before)
		x, y := filepath.Join(dir, fmt.Sprint("a", i)), filepath.Join(dir, fmt.Sprint("b", i))
		for path, lines := range map[string][]string{x: before, y: after} {
			if err := os.WriteFile(path, text(lines), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Exits 1 when the files differ.
		out, _ := exec.Command(git, "diff", "--no-index", "--minimal", "--numstat", x, y).Output()
		var wantAdded, wantRemoved int
		if _, err := fmt.Sscanf(string(out), "%d\t%d", &wantAdded, &wantRemoved); err != nil {
			t.Fatalf("git numstat %q: %v", out, err)
		}
		added, removed, exact := Count(text(before), text(after))
		if added != wantAdded || removed != wantRemoved || !exact {
			t.Errorf("%d lines: Count = +%d/-%d, exact %v, git says +%d/-%d",
				n, added, removed, exact, wantAdded, wantRemoved)
		}
	}
}
