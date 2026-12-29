// SPDX-License-Identifier: MIT

package budget

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Every shape state.json is found in must read as the quotas it states.
func TestParseState_ReadsEveryShape(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		want  []Quota
	}{
		{"no file", "", nil},
		{"malformed JSON", "{truncated", nil},
		{"legacy keys only", `{"claude_pct":52,"claude_pct_history":[40,52]}`,
			[]Quota{{Scope: SessionClaudeCode, ContextFrac: 0.52, History: []int{40, 52}}}},
		{"negative claude_pct clamps to 0", `{"claude_pct":-5}`,
			[]Quota{{Scope: SessionClaudeCode, ContextFrac: 0}}},
		{"claude_pct over 100 clamps to 100", `{"claude_pct":140}`,
			[]Quota{{Scope: SessionClaudeCode, ContextFrac: 1}}},
		{"string claude_pct is absent", `{"claude_pct":"fifty"}`, nil},
		// develop decoded claude_pct as an int, so a fraction was unset; dispatch
		// and the frozen TUI and desktop must keep agreeing on that.
		{"a fractional claude_pct is unset", `{"claude_pct":79.6}`, nil},
		{"a huge claude_pct clamps before conversion", `{"claude_pct":1e19}`,
			[]Quota{{Scope: SessionClaudeCode, ContextFrac: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseState([]byte(tc.state)).Quotas
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseState(%s)\n got %+v\nwant %+v", tc.state, got, tc.want)
			}
		})
	}
}

// One bad point used to read as 0, a 60-point drop and recovery that faked a
// burn; the whole series is unknown instead, so the level band governs alone.
func TestParseState_NonNumericHistoryIsNoHistory(t *testing.T) {
	for _, hist := range []string{`[60,null,62]`, `[60,"x",62]`, `[60,61.5,62]`, `"60,62"`} {
		qs := ParseState([]byte(`{"claude_pct":62,"claude_pct_history":` + hist + `}`)).Quotas
		if len(qs) != 1 || qs[0].History != nil || qs[0].Mode() != ModeCompact {
			t.Errorf("history %s: got %+v, want no history and mode compact", hist, qs)
		}
	}
}

// After /compact the orchestrator writes 20 before any sync trims the history,
// and the old session's climb to 75 must not govern the new one (#1326).
func TestParseState_LevelBelowHistoryDropsIt(t *testing.T) {
	qs := ParseState([]byte(`{"claude_pct":20,"claude_pct_history":[55,65,75]}`)).Quotas
	if len(qs) != 1 || qs[0].History != nil || qs[0].Mode() != ModeNormal {
		t.Errorf("got %+v, want no history and mode normal", qs)
	}
}

// Nothing writes the quotas key at checkpoint A; reading it safely needs
// validation and timestamps, which is #1326 (E2). Until then it is ignored.
func TestParseState_IgnoresTheQuotasKey(t *testing.T) {
	got := ParseState([]byte(`{"claude_pct":30,"quotas":{"session:claude-code":{"context_frac":0.9},` +
		`"session:codex":{"context_frac":40}}}`)).Quotas
	want := []Quota{{Scope: SessionClaudeCode, ContextFrac: 0.3}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Quotas = %+v, want only the claude_pct alias %+v", got, want)
	}
	if got := ParseState([]byte(`{"quotas":{"session:codex":{"context_frac":0.95}}}`)).Quotas; got != nil {
		t.Errorf("a quotas key alone produced %+v, want no quota", got)
	}
}

// The table is decoded only on demand. A null entry stays an empty row, as it
// always rendered; a non-object entry is skipped; a malformed table costs nothing else.
func TestParseState_Budget(t *testing.T) {
	got := ParseState([]byte(`{"budget":{"m":{"pct":40},"bad":"x","gone":null}}`)).Budget()
	if _, gone := got["gone"]; len(got) != 2 || got["m"]["pct"] != float64(40) || !gone {
		t.Errorf("Budget() = %v, want m at 40 and gone as an empty row, without bad", got)
	}
	if s := ParseState([]byte(`{"claude_pct":30,"budget":"x"}`)); len(s.Budget()) != 0 || len(s.Quotas) != 1 {
		t.Errorf("a malformed budget key cost the quotas or read as a table: %+v", s)
	}
}

func TestGoverning_PicksTheMostUrgent(t *testing.T) {
	if _, _, ok := Governing(nil); ok {
		t.Error("Governing(nil) reported a quota; none means normal, not a zero-value scope")
	}
	qs := []Quota{
		{Scope: "session:a", ContextFrac: 0.10},
		{Scope: "session:b", ContextFrac: 0.77},
		{Scope: "session:c", ContextFrac: 0.72},
	}
	if q, mode, _ := Governing(qs); q.Scope != "session:b" || mode != ModeCritical {
		t.Errorf("Governing = %s (%s), want session:b, the critical one", q.Scope, mode)
	}
	// Equal modes tie on scope, so the same file always names the same quota.
	tied := []Quota{{Scope: "session:z", ContextFrac: 0.76}, {Scope: "session:m", ContextFrac: 0.78}}
	if q, _, _ := Governing(tied); q.Scope != "session:m" {
		t.Errorf("Governing on a tie = %s, want session:m, the first by scope", q.Scope)
	}
}

// The writer half of the alias: the history keeps growing, bounded, a level
// of 0 (unknown) adds no observation, and a fractional level rounds the way
// the reader rounds it, so the level and its newest point agree.
func TestMirrorLegacyHistory(t *testing.T) {
	state := map[string]any{"claude_pct": float64(40), "claude_pct_history": []any{float64(20), float64(30)}}
	MirrorLegacyHistory(state)
	if got := state["claude_pct_history"]; !reflect.DeepEqual(got, []int{20, 30, 40}) {
		t.Errorf("history = %v, want [20 30 40]", got)
	}
	empty := map[string]any{"claude_pct": float64(0)}
	MirrorLegacyHistory(empty)
	if _, ok := empty["claude_pct_history"]; ok {
		t.Error("an unknown level of 0 started a history")
	}

	// The writer reads the level as the reader does: a fraction is unset, so it
	// adds no point the governor would never see as a level.
	frac := map[string]any{"claude_pct": 79.6}
	MirrorLegacyHistory(frac)
	if _, ok := frac["claude_pct_history"]; ok {
		t.Errorf("a fractional claude_pct started a history: %v", frac["claude_pct_history"])
	}
	whole := map[string]any{"claude_pct": float64(29)}
	MirrorLegacyHistory(whole)
	hist, _ := whole["claude_pct_history"].([]int)
	level := ParseState([]byte(`{"claude_pct":29}`)).Quotas[0].Pct()
	if level != 29 || len(hist) != 1 || hist[0] != 29 {
		t.Errorf("claude_pct 29: level %d, newest history point %v; want both 29", level, hist)
	}
}

// G2 (RFC 0001 T1): no Go outside internal/budget names the legacy key in
// code. The frozen readers below are the only exceptions (RFC §6).
func TestT1_NoLegacyKeyOutsideBudget(t *testing.T) {
	allowed := map[string]bool{
		"internal/budget": true, // the alias and its mirror
		"internal/tui":    true, // frozen legacy reader
		"desktop/api":     true, // frozen legacy reader
	}
	root := filepath.Join("..", "..")
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" ||
				d.Name() == "node_modules" || allowed[rel]) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		scanned++
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if x.Kind == token.STRING && strings.Contains(x.Value, "claude_pct") {
					t.Errorf("%s names %q; only internal/budget may read the legacy key (RFC 0001 T1)",
						fset.Position(x.Pos()), "claude_pct")
				}
			case *ast.Ident:
				if x.Name == "claudeMode" {
					t.Errorf("%s names %q; only internal/budget may read the legacy key (RFC 0001 T1)",
						fset.Position(x.Pos()), "claudeMode")
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 100 {
		t.Fatalf("scanned only %d Go files from %s; the guard would pass vacuously", scanned, root)
	}
}

// A level hyctl first saw more than StaleAfter ago stops governing, so a stale
// 90 cannot force emergency on every request for ever (#1326).
func TestParseState_StaleLevelDoesNotGovern(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	now = func() time.Time { return t0 }
	t.Cleanup(func() { now = time.Now })
	state := func(pct int, ago time.Duration) []byte {
		at := t0.Add(-ago).Format(time.RFC3339)
		return []byte(fmt.Sprintf(`{"claude_pct":%d,"claude_pct_seen":{"pct":90,"at":%q}}`, pct, at))
	}

	if qs := ParseState(state(90, StaleAfter+time.Minute)).Quotas; len(qs) != 0 {
		t.Errorf("stale 90 still governs: %+v", qs)
	}
	if qs := ParseState(state(90, time.Hour)).Quotas; len(qs) != 1 || qs[0].Mode() != ModeEmergency {
		t.Errorf("fresh 90: %+v, want emergency", qs)
	}
	// jq wrote a new level after the stamp: it is fresh until a sync stamps it.
	if qs := ParseState(state(92, StaleAfter+time.Minute)).Quotas; len(qs) != 1 {
		t.Errorf("new level 92 under an old stamp for 90: %+v, want it to govern", qs)
	}
}

// The stamp is set when a level is first seen and kept while it is unchanged.
func TestMirrorLegacyHistory_StampsANewLevelOnly(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	clock := t0
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	stamp := func(s map[string]any) any { return s["claude_pct_seen"].(map[string]any)["at"] }

	state := map[string]any{"claude_pct": float64(85)}
	MirrorLegacyHistory(state)
	clock = t0.Add(time.Hour)
	MirrorLegacyHistory(state)
	if got := stamp(state); got != t0.Format(time.RFC3339) {
		t.Errorf("unchanged level restamped: at = %v, want %v", got, t0.Format(time.RFC3339))
	}
	state["claude_pct"] = float64(88)
	MirrorLegacyHistory(state)
	if got := stamp(state); got != clock.Format(time.RFC3339) {
		t.Errorf("new level kept the old stamp: at = %v", got)
	}
}
