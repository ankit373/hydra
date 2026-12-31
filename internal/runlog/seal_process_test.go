// SPDX-License-Identifier: MIT

package runlog

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/util"
)

const sealChildEnv = "HYDRA_TEST_SEAL_CHILD"

// TestSealChildProcess is one contender of the test below, in its own process:
// it says it is ready, waits for the gate to open, then seals.
func TestSealChildProcess(t *testing.T) {
	if os.Getenv(sealChildEnv) == "" {
		return
	}
	fmt.Println("ready")
	switch os.Getenv(sealChildEnv) {
	case "loop":
		untilClosed(t, func() error { _, err := Seal(0); return err })
		return
	case "append":
		untilClosed(t, func() error { return New("r").Append(Event{Kind: KindDispatchFinished}) })
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	if _, err := Seal(24 * time.Hour); err != nil {
		t.Fatal(err)
	}
}

// untilClosed does do over and over, at least once, until the gate opens.
func untilClosed(t *testing.T, do func() error) {
	stop := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stop)
	}()
	for {
		if err := do(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stop:
			return
		default:
		}
	}
}

// startSealer launches a contender and returns once it is waiting at the gate.
func startSealer(t *testing.T, mode string) (open func(), wait func() error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSealChildProcess$")
	cmd.Env = append(os.Environ(), sealChildEnv+"="+mode)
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
	r := bufio.NewReader(out)
	if line, err := r.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("contender said %q, err=%v", line, err)
	}
	return func() { _ = gate.Close() }, func() error {
		rest, _ := io.ReadAll(r)
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("%w\n%s", err, rest)
		}
		return nil
	}
}

// Two seals at once used to write index entries from the same offset, so most
// runs read back as another run or not at all (#2344).
func TestSealsInSeparateProcessesKeepEveryRun(t *testing.T) {
	t.Setenv("HYDRA_HOME", t.TempDir())
	const runs, contenders = 120, 4
	want := map[string][]Event{}
	for i := range runs {
		id := runID([]string{"202601", "202602"}[i%2], i)
		writeRun(t, id, 1+i%7, 30*24*time.Hour)
		events, err := Load(id)
		if err != nil {
			t.Fatal(err)
		}
		want[id] = events
	}

	var opens []func()
	var waits []func() error
	for range contenders {
		open, wait := startSealer(t, "once")
		opens, waits = append(opens, open), append(waits, wait)
	}
	for _, open := range opens {
		open()
	}
	for _, wait := range waits {
		if err := wait(); err != nil {
			t.Errorf("seal failed: %v", err)
		}
	}

	wrong := 0
	for id, events := range want {
		got, err := Load(id)
		if err != nil || !reflect.DeepEqual(got, events) {
			wrong++
		}
	}
	if wrong > 0 {
		t.Errorf("%d of %d runs are wrong or unreadable after %d seals at once", wrong, runs, contenders)
	}
	for _, m := range []string{"2026-01", "2026-02"} {
		idx, err := LoadIndex(m)
		if err != nil || len(idx) != runs/2 {
			t.Errorf("%s: %d index entries, want %d, err=%v", m, len(idx), runs/2, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(Dir(), "*.jsonl")); len(left) > 0 {
		t.Errorf("%d loose files left after sealing", len(left))
	}
}

// A verdict can arrive while another process is folding its run away. None may
// go with the loose file that seal deletes (#2345).
func TestScoresSurviveASealRunningInAnotherProcess(t *testing.T) {
	t.Setenv("HYDRA_HOME", t.TempDir())
	id := runID("202601", 1)
	span := NewSpanID()
	if err := New(id).Append(Event{Kind: KindDispatchFinished, TaskID: "t", SpanID: span}); err != nil {
		t.Fatal(err)
	}
	stop, wait := startSealer(t, "loop")
	const scores = 150
	for i := range scores {
		if err := AppendScore(id, span, Score{Name: fmt.Sprint(i), Value: 1}); err != nil {
			t.Errorf("score %d: %v", i, err)
		}
	}
	stop()
	if err := wait(); err != nil {
		t.Errorf("seal failed: %v", err)
	}
	events, err := Load(id)
	if err != nil {
		t.Fatal(err)
	}
	got := ScoresBySpan(events)[span]
	if len(got) != scores {
		t.Fatalf("%d of %d scores left", len(got), scores)
	}
	for i, sc := range got {
		if sc.Name != fmt.Sprint(i) {
			t.Fatalf("score %d is %q: order or content changed", i, sc.Name)
		}
	}
}

// Seal compares a log with its sealed copy and deletes it under the lock beside
// Dir. An event written in between would go with the file (#2381).
func TestNoEventIsWrittenWhileTheLockIsHeld(t *testing.T) {
	t.Setenv("HYDRA_HOME", t.TempDir())
	if err := New("r").Append(Event{Kind: KindDispatchFinished}); err != nil {
		t.Fatal(err)
	}
	size := func() int64 {
		info, err := os.Stat(Path("r"))
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	stop, wait := startSealer(t, "append")
	for range 100 {
		lock, err := util.Lock(util.LockPath(Dir()))
		if err != nil {
			t.Fatal(err)
		}
		before := size()
		for range 200 {
			if now := size(); now != before {
				t.Fatalf("the log grew from %d to %d bytes under the lock", before, now)
			}
		}
		if err := lock.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	if err := wait(); err != nil {
		t.Error(err)
	}
	if events, err := Load("r"); err != nil || len(events) < 2 {
		t.Errorf("%d events, err=%v: the other process wrote none", len(events), err)
	}
}
