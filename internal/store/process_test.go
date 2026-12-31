// SPDX-License-Identifier: MIT

package store

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const (
	childEnv = "HYDRA_TEST_STORE_CHILD" // what the child does
	pathEnv  = "HYDRA_TEST_STORE_PATH"

	procs  = 4
	rounds = 50
	// Longer than one buffer or pipe write, so a line in pieces would show.
	lineLen = 100_000
)

// TestChildProcess is the other process of the tests below. It says it is
// ready and waits for the gate, except where it is there to die.
func TestChildProcess(t *testing.T) {
	path := os.Getenv(pathEnv)
	wait := func() {
		fmt.Println("ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	switch mode, who, _ := strings.Cut(os.Getenv(childEnv), " "); mode {
	case "add":
		wait()
		for range rounds {
			if err := Update(path, addOne); err != nil {
				t.Fatal(err)
			}
		}
	case "append":
		wait()
		for i := range rounds {
			if err := Append(path, longLine(who, i)); err != nil {
				t.Fatal(err)
			}
		}
	case "write":
		wait()
		for i := range rounds {
			if err := Write(path, longLine(who, i)); err != nil {
				t.Fatal(err)
			}
		}
	case "die-writing":
		_ = replace(path, 0o600, func(w io.Writer) error {
			_, _ = w.Write(make([]byte, lineLen)) // past the buffer, so on disk
			os.Exit(7)
			return nil
		})
	case "die-holding":
		_ = Update(path, func([]byte) ([]byte, error) {
			os.Exit(7)
			return nil, nil
		})
	}
}

func addOne(old []byte) ([]byte, error) {
	n, _ := strconv.Atoi(string(old))
	return []byte(strconv.Itoa(n + 1)), nil
}

// longLine is one letter over and over, so a mixed or short line is visible.
func longLine(who string, i int) []byte {
	return append([]byte(fmt.Sprintf("%s %03d ", who, i)), bytes.Repeat([]byte(who), lineLen)...)
}

func checkLine(line []byte) error {
	if len(line) != len(longLine("a", 0)) || bytes.Count(line[6:], line[:1]) != lineLen {
		return fmt.Errorf("a line of %d bytes starting %.12q is not one whole line", len(line), line)
	}
	return nil
}

// child starts a contender. gate lets it go; the test waits for it at the end.
func child(t *testing.T, mode, path string) (gate func(), wait func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildProcess$")
	cmd.Env = append(os.Environ(), childEnv+"="+mode, pathEnv+"="+path)
	in, err := cmd.StdinPipe()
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
	if line, err := r.ReadString('\n'); line != "ready\n" {
		t.Fatalf("child said %q, %v", line, err)
	}
	return func() { _ = in.Close() }, func() {
		rest, _ := io.ReadAll(r)
		if err := cmd.Wait(); err != nil {
			t.Errorf("child: %v\n%s", err, rest)
		}
	}
}

// race runs one child per letter against the same path.
func race(t *testing.T, mode, path string) (wait func()) {
	t.Helper()
	var gates, waits []func()
	for i := range procs {
		g, w := child(t, mode+" "+string(rune('a'+i)), path)
		gates, waits = append(gates, g), append(waits, w)
	}
	for _, g := range gates {
		g()
	}
	return func() {
		for _, w := range waits {
			w()
		}
	}
}

func die(t *testing.T, mode, path string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestChildProcess$")
	cmd.Env = append(os.Environ(), childEnv+"="+mode, pathEnv+"="+path)
	if out, err := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("child ended with %v, want exit 7\n%s", err, out)
	}
}

func TestUpdate_ProcessesDoNotLoseEachOthersEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n")
	race(t, "add", path)()
	if got, want := read(t, path), strconv.Itoa(procs*rounds); got != want {
		t.Errorf("count is %s, want %s", got, want)
	}
}

func TestAppend_ProcessesWriteWholeLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.jsonl")
	race(t, "append", path)()
	seen := map[string]bool{}
	for line := range strings.Lines(read(t, path)) {
		line = strings.TrimSuffix(line, "\n")
		if err := checkLine([]byte(line)); err != nil {
			t.Fatal(err)
		}
		seen[line[:5]] = true
	}
	if len(seen) != procs*rounds {
		t.Errorf("%d different lines, want %d", len(seen), procs*rounds)
	}
}

func TestWrite_AReaderNeverSeesHalfAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := Write(path, longLine("z", 0)); err != nil {
		t.Fatal(err)
	}
	wait := race(t, "write", path)
	for range 100 {
		raw, err := os.ReadFile(path)
		if err != nil && runtime.GOOS == "windows" {
			continue // Windows refuses to open a file as it is being replaced
		}
		if err == nil {
			err = checkLine(raw)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	wait()
	if err := checkLine([]byte(read(t, path))); err != nil {
		t.Error(err)
	}
}

func TestReplace_ACrashHalfWayLeavesTheOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := Write(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	die(t, "die-writing", path)
	if got := read(t, path); got != "old" {
		t.Errorf("file holds %d bytes, want the old content", len(got))
	}
	if err := Write(path, []byte("new")); err != nil || read(t, path) != "new" {
		t.Errorf("the next write: %v, file holds %q", err, read(t, path))
	}
}

// The lock goes with the process that held it, or one crash would block every
// later write.
func TestUpdate_ACrashReleasesTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n")
	if err := Write(path, []byte("41")); err != nil {
		t.Fatal(err)
	}
	die(t, "die-holding", path)
	if err := Update(path, addOne); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "42" {
		t.Errorf("file holds %q, want 42", got)
	}
}
