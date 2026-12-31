// SPDX-License-Identifier: MIT

package runlog

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const editChildEnv = "HYDRA_TEST_EDIT_CHILD"

// TestEditChildProcess is one process of the test below: it says it is ready,
// waits for the gate to open, then logs its edits.
func TestEditChildProcess(t *testing.T) {
	who := os.Getenv(editChildEnv)
	if who == "" {
		return
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	for i := range 25 {
		file := fmt.Sprintf("%s-%d.go", who, i)
		LogEdit("shared-run", who, file, []byte("before "+file), []byte("after "+file), 1, 1)
	}
}

// Every process counted its snapshots from 1, so two that share a run wrote
// the same files, and an edit came back as another file's (#2480).
func TestLogEdit_ProcessesSharingARunKeepTheirOwnSnapshots(t *testing.T) {
	t.Setenv("HYDRA_HOME", t.TempDir())
	const procs = 4
	var gates []io.Closer
	var cmds []*exec.Cmd
	for p := range procs {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEditChildProcess$")
		cmd.Env = append(os.Environ(), fmt.Sprintf("%s=p%d", editChildEnv, p))
		cmd.Stderr = os.Stderr
		gate, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(out, make([]byte, len("ready\n"))); err != nil {
			t.Fatal(err)
		}
		gates, cmds = append(gates, gate), append(cmds, cmd)
	}
	for _, g := range gates {
		_ = g.Close()
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}

	events, err := Load("shared-run")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != procs*25 {
		t.Fatalf("%d edits logged, want %d", len(events), procs*25)
	}
	wrong := 0
	for _, e := range events {
		before, after, err := LoadEdit("shared-run", e.Ref)
		if err != nil || string(before) != "before "+e.File || string(after) != "after "+e.File {
			wrong++
			t.Logf("%s (ref %s) came back as %q and %q, err=%v", e.File, e.Ref, before, after, err)
		}
	}
	if wrong > 0 {
		t.Errorf("%d of %d edits came back as something else", wrong, len(events))
	}
}

// A ref that is taken, sealed or not, keeps the content it has.
func TestSaveEdit_NeverReplacesASnapshot(t *testing.T) {
	tempHome(t)
	id := runID("202601", 5)
	spanRun(t, id, 1)
	if err := SaveEdit(id, "taken", []byte("b1"), []byte("a1")); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"loose", "sealed"} {
		if err := SaveEdit(id, "taken", []byte("b2"), []byte("a2")); !errors.Is(err, fs.ErrExist) {
			t.Errorf("%s: saving over it returned %v, want %v", state, err, fs.ErrExist)
		}
		if before, after, err := LoadEdit(id, "taken"); err != nil || string(before) != "b1" || string(after) != "a1" {
			t.Errorf("%s: came back as %q and %q, err=%v", state, before, after, err)
		}
		if state == "loose" {
			sealAll(t, id)
		}
	}
}

// Half a pair in the way: the save fails whole, and leaves no new half that
// would pair with the old one.
func TestSaveEdit_AFailedSaveLeavesNothing(t *testing.T) {
	tempHome(t)
	dir := EditsDir("r")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.after"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveEdit("r", "x", []byte("new"), []byte("new")); !errors.Is(err, fs.ErrExist) {
		t.Errorf("err = %v, want %v", err, fs.ErrExist)
	}
	if _, _, err := LoadEdit("r", "x"); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("LoadEdit err = %v, want %v", err, ErrNoSnapshot)
	}
}

// Files as an older hyctl left them stay readable: loose, sealed, and next to
// the new ones in a run that is picked up again.
func TestLoadEdit_ReadsSnapshotsUnderTheOldNames(t *testing.T) {
	tempHome(t)
	id := runID("202601", 6)
	if err := os.MkdirAll(EditsDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"000001", "000002"} {
		for _, side := range []string{"before", "after"} {
			if err := os.WriteFile(filepath.Join(EditsDir(id), ref+"."+side), []byte(side+" "+ref), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := New(id).Append(Event{Kind: KindEdit, File: ref, Ref: ref}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, want int) {
		t.Helper()
		events, err := Load(id)
		if err != nil || len(events) != want {
			t.Fatalf("%s: %d events, want %d, err=%v", when, len(events), want, err)
		}
		for _, e := range events {
			before, after, err := LoadEdit(id, e.Ref)
			if err != nil || string(before) != "before "+e.File || string(after) != "after "+e.File {
				t.Errorf("%s: %s came back as %q and %q, err=%v", when, e.File, before, after, err)
			}
		}
	}
	check("loose", 2)
	sealAll(t, id)
	check("sealed", 2)
	LogEdit(id, "", "new.go", []byte("before new.go"), []byte("after new.go"), 1, 1)
	check("resumed", 3)
	sealAll(t, id)
	check("sealed again", 3)
}
