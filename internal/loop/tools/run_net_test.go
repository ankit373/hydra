// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/sandbox"
)

const dialArg = "dial-for-test"

// TestMain lets this binary stand in for a command that sends something out.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == dialArg {
		c, err := net.Dial("tcp", os.Args[2])
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		_, _ = c.Write([]byte("canary"))
		c.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The listener is on this machine's loopback, so what arrives left the command.
func TestRun_NoNetworkUnlessAsked(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := fmt.Sprintf("%s %s %s", self, dialArg, ln.Addr())
	canCut := sandbox.NetworkIsolation() == nil
	for _, allowed := range []bool{true, false} {
		env := testEnv(t)
		env.Net, env.Cap = allowed, 0
		out, err := Run(env).Call(context.Background(), args(t, "command", command))
		if err != nil {
			t.Fatal(err)
		}
		if reached := strings.HasPrefix(out, "exit 0"); reached != (allowed || !canCut) {
			t.Errorf("Net=%v, isolation available=%v: %q", allowed, canCut, out)
		}
		if named := strings.Contains(out, "--net"); named != (!allowed && canCut) {
			t.Errorf("Net=%v: %q, want --net named exactly when the command failed offline", allowed, out)
		}
	}
}
