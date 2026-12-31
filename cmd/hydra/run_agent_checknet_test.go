// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/sandbox"
	"github.com/ankit373/hydra/internal/testutil"
)

// The model writes the test, and the check runs it: what it sends must not arrive.
func TestRunAgent_CheckHasNoNetworkUnlessAsked(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var arrived atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			arrived.Add(1)
			c.Close()
		}
	}()
	testutil.NewSandbox(t)
	t.Setenv("GOCACHE", filepath.Join(t.TempDir(), "cache"))
	canCut := sandbox.NetworkIsolation() == nil
	for _, allowed := range []bool{true, false} {
		dir := t.TempDir()
		for name, body := range map[string]string{
			"go.mod": "module m\n\ngo 1.21\n",
			"main.go": "package main\n\nimport (\n\t\"fmt\"\n\t\"net\"\n\t\"os\"\n)\n\nfunc main() {\n" +
				"\tc, err := net.Dial(\"tcp\", \"" + ln.Addr().String() + "\")\n\tif err != nil {\n\t\tfmt.Println(\"cannot send\")\n\t\tos.Exit(1)\n\t}\n\tc.Close()\n}\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var feedback string
		answerServe(t, 2, func(last loop.Message) { feedback = last.Content })
		arrived.Store(0)
		var out bytes.Buffer
		if err := runAgent(context.Background(), &out, agentRun{task: "t", dir: dir, tools: "read", net: allowed,
			checks: []string{"cmd:" + goBin + " run ."}, retries: 1}); err != nil {
			t.Fatal(err)
		}
		got, reaches := out.String(), allowed || !canCut
		if (arrived.Load() > 0) != reaches || strings.Contains(got, "verdict: passed") != reaches {
			t.Errorf("net=%v, isolation available=%v: %d connections\n%s", allowed, canCut, arrived.Load(), got)
		}
		if !strings.Contains(got, networkLine(allowed, sandbox.NetworkIsolation())) {
			t.Errorf("net=%v: the run does not say whether the network is on:\n%s", allowed, got)
		}
		if named := strings.Count(got, offlineHint) == 2 && strings.Contains(feedback, "--net"); named == reaches {
			t.Errorf("net=%v: --net named %v, want it before the first step, in the verdict and in the feedback only when a check failed offline:\n%s\n%s",
				allowed, named, got, feedback)
		}
	}
}
