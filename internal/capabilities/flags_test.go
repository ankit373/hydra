// SPDX-License-Identifier: MIT

package capabilities

import (
	"path/filepath"
	"testing"
)

func TestEntry_FlagsRoundTripThroughOverlay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	no, yes := false, true
	in := Entry{ID: "env/small", CapScore: 60, EffectiveContext: 32000, StrictJSON: &no, Tools: &yes}
	if _, err := AddModel(path, in); err != nil {
		t.Fatal(err)
	}
	db, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := db.Entry("env/small")
	if !ok {
		t.Fatal("overlay entry missing")
	}
	if e.EffectiveContext != 32000 || e.StrictJSON == nil || *e.StrictJSON || e.Tools == nil || !*e.Tools {
		t.Errorf("flags after round trip = %d %v %v, want 32000 false true", e.EffectiveContext, e.StrictJSON, e.Tools)
	}
	if got, want := e.Flags(), "context 32000, no strict json, tools"; got != want {
		t.Errorf("Flags() = %q, want %q", got, want)
	}
}

func TestEntry_UnknownFlagsStayUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	if _, err := AddModel(path, Entry{ID: "env/plain", CapScore: 60}); err != nil {
		t.Fatal(err)
	}
	db, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range db.Entries() {
		if e.Source != "user" && (e.EffectiveContext != 0 || e.StrictJSON != nil || e.Tools != nil) {
			t.Errorf("builtin %s carries a flag with no source behind it", e.ID)
		}
	}
	e, _ := db.Entry("env/plain")
	if e.EffectiveContext != 0 || e.StrictJSON != nil || e.Tools != nil || e.Flags() != "" {
		t.Errorf("unset flags read as %+v, want unknown", e)
	}
}
