// SPDX-License-Identifier: MIT

package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/aver"
)

// trustDocs are the pages that say what a checked answer is worth.
var trustDocs = []string{"README.md", "docs/llms.txt", "docs/docs.html", "docs/index.html"}

// The docs once promised a third outcome, "certified under any dependence", that only
// the bench replay computes. A mode belongs in them once dispatch can return it.
func TestDocs_CertifyNamesOnlyTheModesDispatchReturns(t *testing.T) {
	dispatch := repoFile(t, "cmd", "hydra", "dispatch_certify.go")
	returned := map[string]bool{
		aver.ModeIndependence:  strings.Contains(dispatch, "aver.ModeIndependence"),
		aver.ModeAnyDependence: strings.Contains(dispatch, "aver.ModeAnyDependence"),
	}
	if !returned[aver.ModeIndependence] {
		t.Fatal("dispatch_certify.go no longer sets aver.ModeIndependence; this test has stopped testing anything")
	}
	named := map[string]bool{}
	for _, f := range trustDocs {
		text := strings.ToLower(repoFile(t, f))
		for mode, ok := range returned {
			if !strings.Contains(text, mode) {
				continue
			}
			named[mode] = true
			if !ok {
				t.Errorf("%s says an answer can be certified %q, which hyctl dispatch never returns", f, mode)
			}
		}
		if m := regexp.MustCompile(`(error bound|certif\w*)[^.]{0,40}(planned|not shipped)`).FindString(text); m != "" {
			t.Errorf("%s calls certified mode unshipped: %q", f, m)
		}
	}
	if !named[aver.ModeIndependence] {
		t.Errorf("no page says an answer is certified %q", aver.ModeIndependence)
	}
}

// --confidence stops on an estimate. Its own help says so, and so must every page that
// says when it stops.
func TestDocs_ConfidenceIsCalledAnEstimate(t *testing.T) {
	const caveat = "an estimate, not a guarantee"
	if usage := cmdDispatch().Flags().Lookup("confidence").Usage; !strings.Contains(usage, caveat) {
		t.Errorf("dispatch --confidence help is %q, want it to say %q", usage, caveat)
	}
	for _, f := range []string{"README.md", "docs/llms.txt", "docs/index.html"} {
		if !strings.Contains(repoFile(t, f), caveat) {
			t.Errorf("%s explains --confidence without saying it is %s", f, caveat)
		}
	}
}
