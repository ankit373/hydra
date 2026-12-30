// SPDX-License-Identifier: MIT

package capabilities

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/trust"
)

func TestKindScore_FallsBackToCapScore(t *testing.T) {
	db, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	score, src := db.KindScore("claude", "summary")
	if score != db.Score("claude") || src != SourceDeclared {
		t.Errorf("KindScore(claude, summary) = %d %q, want %d declared", score, src, db.Score("claude"))
	}
	if score, src := db.KindScore("nobody-knows", "code"); score != db.Score("nobody-knows") || src != SourceDeclared {
		t.Errorf("unknown model = %d %q, want the default score, declared", score, src)
	}
}

func TestKindScore_OverlayWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	e := Entry{ID: "claude", CapScore: 90, Kinds: map[string]KindPrior{
		"summary": {Score: 71, Source: "https://example.org/my-own-run"},
	}}
	if _, err := AddModel(path, e); err != nil {
		t.Fatal(err)
	}
	db, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if score, src := db.KindScore("claude", "summary"); score != 71 || src != "https://example.org/my-own-run" {
		t.Errorf("KindScore(claude, summary) = %d %q, want the overlay's 71", score, src)
	}
	if score, src := db.KindScore("claude", "code"); score != 90 || src != SourceDeclared {
		t.Errorf("KindScore(claude, code) = %d %q, want the overlay's declared 90", score, src)
	}
}

// No number without a source, and only kinds the router knows.
func TestKindScore_EveryShippedPriorHasASource(t *testing.T) {
	var d data
	if err := json.Unmarshal(defaultData, &d); err != nil {
		t.Fatal(err)
	}
	for _, e := range d.Known {
		for kind, p := range e.Kinds {
			if p.Source == "" {
				t.Errorf("%s %s: score %d has no source", e.ID, kind, p.Score)
			}
			if p.Score < 0 || p.Score > 100 {
				t.Errorf("%s %s: score %d outside 0-100", e.ID, kind, p.Score)
			}
			if _, err := trust.Kind(kind, ""); err != nil {
				t.Errorf("%s: %v", e.ID, err)
			}
		}
	}
}
