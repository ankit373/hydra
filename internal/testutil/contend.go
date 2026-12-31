// SPDX-License-Identifier: MIT

package testutil

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

const contenderEnv = "HYDRA_TEST_CONTENDER"

// Contend runs work in n other processes at once, all on one new HYDRA_HOME
// that seed has filled. Each is this test run again, so call it first and
// return when it reports true: that is such a process, and its work is done.
func Contend(t *testing.T, n int, seed func(), work func(who int)) bool {
	t.Helper()
	if who, err := strconv.Atoi(os.Getenv(contenderEnv)); err == nil {
		fmt.Println("ready")
		_, _ = io.Copy(io.Discard, os.Stdin) // until every process is ready
		work(who)
		return true
	}
	t.Setenv("HYDRA_HOME", t.TempDir())
	if seed != nil {
		seed()
	}
	var gates []io.Closer
	var waits []func()
	for who := range n {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), contenderEnv+"="+strconv.Itoa(who))
		cmd.Stderr = os.Stderr
		gate, inErr := cmd.StdinPipe()
		out, outErr := cmd.StdoutPipe()
		if err := errors.Join(inErr, outErr, cmd.Start()); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(out)
		if line, err := r.ReadString('\n'); line != "ready\n" {
			t.Fatalf("process %d said %q, %v", who, line, err)
		}
		gates = append(gates, gate)
		waits = append(waits, func() {
			rest, _ := io.ReadAll(r)
			if err := cmd.Wait(); err != nil {
				t.Errorf("process %d: %v\n%s", who, err, rest)
			}
		})
	}
	for _, g := range gates {
		_ = g.Close()
	}
	for _, wait := range waits {
		wait()
	}
	return false
}
