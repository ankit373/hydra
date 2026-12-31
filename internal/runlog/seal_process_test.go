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
)

const sealChildEnv = "HYDRA_TEST_SEAL_CHILD"

// TestSealChildProcess is one contender of the test below, in its own process:
// it says it is ready, waits for the gate to open, then seals.
func TestSealChildProcess(t *testing.T) {
	if os.Getenv(sealChildEnv) == "" {
		return
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	if _, err := Seal(24 * time.Hour); err != nil {
		t.Fatal(err)
	}
}

// startSealer launches a contender and returns once it is waiting at the gate.
func startSealer(t *testing.T) (open func(), wait func() error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSealChildProcess$")
	cmd.Env = append(os.Environ(), sealChildEnv+"=1")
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
		open, wait := startSealer(t)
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
