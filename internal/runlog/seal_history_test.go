// SPDX-License-Identifier: MIT

package runlog

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// sealAll ages everything loose for a run and seals it.
func sealAll(t *testing.T, runID string) SealResult {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(Path(runID), old, old); err != nil {
		t.Fatal(err)
	}
	res, err := Seal(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// spanRun writes a sealed run of n events, one span each, and returns them.
func spanRun(t *testing.T, runID string, n int) []Event {
	t.Helper()
	for range n {
		if err := New(runID).Append(Event{Kind: KindDispatchFinished, TaskID: "t", SpanID: NewSpanID(), Head: "h"}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := Load(runID)
	if err != nil || len(events) != n {
		t.Fatalf("%d events, want %d, err=%v", len(events), n, err)
	}
	return events
}

// A score on a sealed run used to hide the run, and the next seal deleted the
// score (#2345).
func TestAScoreOnASealedRunKeepsBoth(t *testing.T) {
	tempHome(t)
	id := runID("202601", 1)
	before := spanRun(t, id, 5)
	sealAll(t, id)

	for round := 1; round <= 3; round++ {
		if err := AppendScore(id, before[round].SpanID, Score{Name: "tests", Value: 1}); err != nil {
			t.Fatal(err)
		}
		for _, when := range []string{"before the next seal", "after it"} {
			got, err := Load(id)
			if err != nil || len(got) != 5+round || !reflect.DeepEqual(got[:5], before) {
				t.Fatalf("round %d, %s: %d events, want the 5 sealed and %d scores, err=%v", round, when, len(got), round, err)
			}
			if sc := got[4+round]; sc.Kind != KindScore || sc.SpanID != before[round].SpanID {
				t.Fatalf("round %d, %s: last event is %+v, want the score", round, when, sc)
			}
			if when == "before the next seal" {
				if res := sealAll(t, id); res.Runs != 1 || res.Events != 1 {
					t.Errorf("round %d: %+v, want 1 run and 1 new event", round, res)
				}
			}
		}
	}
	if ids, err := Runs(); err != nil || len(ids) != 1 {
		t.Errorf("Runs() = %v, err=%v, want the run once", ids, err)
	}
}

// Snapshots are part of a run's history and are sealed with it (#2345).
func TestSealKeepsEditSnapshots(t *testing.T) {
	tempHome(t)
	id := runID("202601", 2)
	spanRun(t, id, 1)
	edits := map[string][2][]byte{
		"000001": {[]byte("package a\n"), []byte("package b\n")},
		"000002": {nil, []byte("a new file\n")},
		"000003": {{0, 1, 0xff, '\n', 0}, bytes.Repeat([]byte("long line\n"), 20_000)},
	}
	save := func(ref string) {
		t.Helper()
		if err := SaveEdit(id, ref, edits[ref][0], edits[ref][1]); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, refs ...string) {
		t.Helper()
		for _, ref := range refs {
			before, after, err := LoadEdit(id, ref)
			if err != nil || !bytes.Equal(before, edits[ref][0]) || !bytes.Equal(after, edits[ref][1]) {
				t.Errorf("%s: edit %s came back as %d and %d bytes, err=%v", when, ref, len(before), len(after), err)
			}
		}
	}
	save("000001")
	save("000002")
	sealAll(t, id)
	if _, err := os.Stat(EditsDir(id)); !os.IsNotExist(err) {
		t.Errorf("the loose snapshots were not folded in: %v", err)
	}
	check("sealed", "000001", "000002")

	// The run is picked up again: old and new snapshots both stay.
	if err := New(id).Append(Event{Kind: KindEdit, Ref: "000003"}); err != nil {
		t.Fatal(err)
	}
	save("000003")
	check("resumed", "000001", "000002", "000003")
	sealAll(t, id)
	check("sealed again", "000001", "000002", "000003")

	// A later score rewrites the log, not the snapshots.
	entry, _, err := findEntry(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := New(id).Append(Event{Kind: KindScore}); err != nil {
		t.Fatal(err)
	}
	sealAll(t, id)
	check("scored", "000001", "000002", "000003")
	if later, _, _ := findEntry(id); later.EditsOff != entry.EditsOff || later.Off == entry.Off {
		t.Errorf("entry went from %+v to %+v, want new events and the same snapshots", entry, later)
	}
	if _, _, err := LoadEdit(id, "000009"); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("an unknown ref on a sealed run: %v, want ErrNoSnapshot", err)
	}
}

// One snapshot that cannot be read keeps its whole run loose, and only that run.
func TestSealKeepsARunWhoseSnapshotsCannotBeRead(t *testing.T) {
	tempHome(t)
	bad, fine := runID("202601", 3), runID("202601", 4)
	writeRun(t, bad, 2, 48*time.Hour)
	writeRun(t, fine, 2, 48*time.Hour)
	if err := os.MkdirAll(filepath.Join(EditsDir(bad), "000001.before"), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := Seal(24 * time.Hour)
	if err == nil || !strings.Contains(err.Error(), bad) || res.Runs != 1 {
		t.Errorf("res=%+v err=%v, want one run sealed and an error naming the other", res, err)
	}
	if _, err := os.Stat(Path(bad)); err != nil {
		t.Errorf("the run's log is gone: %v", err)
	}
	for _, id := range []string{bad, fine} {
		if ev, err := Load(id); err != nil || len(ev) != 2 {
			t.Errorf("run %s: %d events, err=%v", id, len(ev), err)
		}
	}
}

// Two seals at once left entries pointing at another run's frame. That must
// read as damage, never as this run's history.
func TestLoadRefusesAnotherRunsFrame(t *testing.T) {
	tempHome(t)
	a, b := runID("202601", 1), runID("202601", 2)
	writeRun(t, a, 2, 48*time.Hour)
	if _, err := Seal(24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(idxPath("2026-01"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxPath("2026-01"), bytes.ReplaceAll(raw, []byte(a), []byte(b)), 0o600); err != nil {
		t.Fatal(err)
	}
	if ev, err := Load(b); err == nil || !strings.Contains(err.Error(), a) {
		t.Errorf("%d events, err=%v, want an error naming run %s", len(ev), err, a)
	}
}

func TestSealOfAnEmptyLog(t *testing.T) {
	tempHome(t)
	id := runID("202601", 1)
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	restoreLog(t, id, nil, 48*time.Hour)
	if _, err := Seal(24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	if ev, err := Load(id); err != nil || len(ev) != 0 {
		t.Errorf("%d events, err=%v", len(ev), err)
	}
}

func TestJoinLogs(t *testing.T) {
	for _, tc := range []struct{ name, sealed, loose, want string }{
		{"nothing loose", "a\nb\n", "", "a\nb\n"},
		{"nothing sealed", "", "a\n", "a\n"},
		{"a score after sealing", "a\nb\n", "c\n", "a\nb\nc\n"},
		{"crash before the loose file went", "a\nb\n", "a\nb\n", "a\nb\n"},
		{"same, then written to again", "a\nb\n", "a\nb\nc\n", "a\nb\nc\n"},
		{"crash after a second seal", "a\nb\nc\n", "c\n", "a\nb\nc\n"},
		{"same, then written to again", "a\nb\nc\n", "c\nd\n", "a\nb\nc\nd\n"},
		{"a torn last line", "a\n{\"v", "c\n", "a\n{\"v\nc\n"},
		{"a torn last line, never deleted", "a\n{\"v", "a\n{\"v", "a\n{\"v"},
	} {
		sealed := []byte(tc.sealed)
		if got := string(joinLogs(sealed, []byte(tc.loose))); got != tc.want {
			t.Errorf("%s: %q + %q = %q, want %q", tc.name, tc.sealed, tc.loose, got, tc.want)
		}
		if string(sealed) != tc.sealed {
			t.Errorf("%s: the sealed log was changed in place", tc.name)
		}
	}
}

// A line cut by a crash costs that line, not the next one too.
func TestAppend_AfterACutLineIsReadable(t *testing.T) {
	tempHome(t)
	spanRun(t, "r", 1)
	cutLastLine(t, Path("r"))
	if err := New("r").Append(Event{Kind: KindDispatchFinished, TaskID: "after"}); err != nil {
		t.Fatal(err)
	}
	events, err := Load("r")
	if err != nil || len(events) != 1 || events[0].TaskID != "after" {
		t.Errorf("events = %+v, err=%v, want only the one after the cut", events, err)
	}
}

func cutLastLine(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-10); err != nil {
		t.Fatal(err)
	}
}
