// SPDX-License-Identifier: MIT

package cache

import (
	"strings"
	"testing"
)

func storeWith(t *testing.T, prompt string) *Store {
	t.Helper()
	s := open(t)
	if err := s.Put(Query{Prompt: prompt}.Answer("the stored answer")); err != nil {
		t.Fatal(err)
	}
	return s
}

// With no embedding model there is no second check, so each of these used to be
// answered with the other's answer.
func TestLookup_ASymbolOrNumberIsPartOfTheQuestion(t *testing.T) {
	long := strings.Repeat("ab12", 20)
	for _, tc := range [][2]string{
		{"explain pointers in C++", "explain pointers in C#"},
		{"explain pointers in C++", "explain pointers in C"},
		{"what is 12 + 4", "what is 12 * 4"},
		{"what is 12 + 4", "what is 12 4"},
		{"is a > b", "is a < b"},
		{"is a < b", "is i < b"},
		{"simplify a * (b + c)", "simplify (a * b) + c"},
		{"what is 3.5 rounded", "what is 3 5 rounded"},
		{"what is 5!", "what is 5"},
		{"what is -5 squared", "what is 5 squared"},
		{"convert $20", "convert €20"},
		{"is x == y", "is x != y"},
		{"raise the price 5%", "raise the price 5"},
		{"translate की", "translate का"},
		{"decode " + long + "1", "decode " + long + "2"},
	} {
		if out := storeWith(t, tc[0]).Lookup(Query{Prompt: tc[1]}, nil, 0.95); out.Found {
			t.Errorf("%q was given the answer to %q", tc[1], tc[0])
		} else if !out.Refused {
			t.Errorf("%q beside %q: want it counted as a refusal", tc[1], tc[0])
		}
	}
}

// An embedding model is a further check, never a way past this one.
func TestLookup_ACloseVectorDoesNotExcuseASymbol(t *testing.T) {
	s := open(t)
	if err := s.PutVec(Query{Prompt: "what is 12 + 4"}.Answer("16"), []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if out := s.Lookup(Query{Prompt: "what is 12 * 4"}, []float32{1, 0}, 0.95); out.Found {
		t.Error("an identical vector let a different sum through")
	}
}

// Restating a question still finds its answer, symbols and all.
func TestLookup_ARestatementWithSymbolsIsStillServed(t *testing.T) {
	for _, tc := range [][2]string{
		{"what is 12 + 4", "What is 12 + 4?"},
		{"explain pointers in C++", "please can you explain pointers in C++ for me"},
		{"list the files, then sort them", "list the files then sort them."},
		{"how do I use --max-cost", "how to use --max-cost?"},
	} {
		if out := storeWith(t, tc[0]).Lookup(Query{Prompt: tc[1]}, nil, 0.95); !out.Found {
			t.Errorf("%q no longer finds the answer to %q", tc[1], tc[0])
		}
	}
}
