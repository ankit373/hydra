// SPDX-License-Identifier: MIT

package cache

import "testing"

// Each pair has the same content words in the same order, so with no embedding
// model one used to be answered with the other's answer (#2459).
func TestLookup_ASmallWordIsPartOfTheQuestion(t *testing.T) {
	for _, tc := range [][2]string{
		{"restore from staging to prod", "restore to staging from prod"},
		{"delete the logs and the cache", "delete the logs or the cache"},
		{"why does the deploy fail", "when does the deploy fail"},
		{"delete all logs", "delete any logs"},
		{"delete a branch", "delete the branch"},
		{"how to delete the branch", "delete the branch"},
		{"should I delete the branch", "how do I delete the branch"},
		{"what does the policy do for me", "what does the policy do"},
		{"deploy staging", "deploy from staging"},
		{"can I deploy this", "should I deploy this"},
		{"is the build green", "was the build green"},
		{"do I owe you money", "do you owe me money"},
		{"merge my branch into your branch", "merge your branch into my branch"},
	} {
		for _, p := range [][2]string{tc, {tc[1], tc[0]}} {
			if !sameQuestion(content(Normalize(p[0])), content(Normalize(p[1]))) {
				t.Errorf("%q and %q differ in content, so this pair tests nothing", p[0], p[1])
			}
			if out := storeWith(t, p[0]).Lookup(Query{Prompt: p[1]}, []float32{1}, DefaultThreshold); out.Found {
				t.Errorf("%q was given the answer to %q", p[1], p[0])
			} else if !out.Refused {
				t.Errorf("%q beside %q: want it counted as a refusal", p[1], p[0])
			}
		}
	}
}

// An embedding model is a further check, never a way past this one.
func TestLookup_ACloseVectorDoesNotExcuseASmallWord(t *testing.T) {
	s := open(t)
	vec := []float32{1, 0}
	if err := s.PutVec(Query{Prompt: "restore from staging to prod"}.Answer("x"), vec); err != nil {
		t.Fatal(err)
	}
	if out := s.Lookup(Query{Prompt: "restore to staging from prod"}, vec, DefaultThreshold); out.Found {
		t.Error("an identical vector let the reversed restore through")
	}
}

func TestLookup_ARestatedRequestIsStillServed(t *testing.T) {
	for _, tc := range [][2]string{
		{"how do I delete this branch", "how to delete this branch"},
		{"how do I delete this branch", "how can I delete this branch?"},
		{"how do I rotate the signing key", "how to rotate the signing key"},
		{"rotate the signing key", "please can you rotate the signing key for me"},
		{"rotate the signing key", "Could you please rotate the signing key"},
		{"rotate the signing key", "rotate signing key please"},
		{"what is the blast radius of token.go", "the blast radius of token.go"},
		{"plan a trip from Pune to Goa", "please plan a trip from Pune to Goa for me"},
	} {
		for _, p := range [][2]string{tc, {tc[1], tc[0]}} {
			if out := storeWith(t, p[0]).Lookup(Query{Prompt: p[1]}, nil, DefaultThreshold); !out.Found {
				t.Errorf("%q no longer finds the answer to %q", p[1], p[0])
			}
		}
	}
}
