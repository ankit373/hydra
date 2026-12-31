// SPDX-License-Identifier: MIT

package workflow

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

const beatChildEnv = "HYDRA_TEST_BEAT_CHILD"

// TestBeatChildProcess is one contender of the test below, in its own process:
// for every line it is sent, it tries to take the beat and says how it went.
func TestBeatChildProcess(t *testing.T) {
	path := os.Getenv(beatChildEnv)
	if path == "" {
		return
	}
	in := bufio.NewReader(os.Stdin)
	for {
		if _, err := in.ReadString('\n'); err != nil {
			return
		}
		switch _, err := takeBeat(path); {
		case err == nil:
			fmt.Println("won")
		case errors.Is(err, ErrAlreadyRunning):
			fmt.Println("lost")
		default:
			fmt.Println(err)
		}
	}
}

// Two resumes of a workflow whose runner died both took it over, so both ran
// its paid steps (#2359).
func TestTakeBeat_OneProcessTakesOverAStaleBeat(t *testing.T) {
	testutil.NewSandbox(t)
	w := saved(t, "contended", []Step{{Prompt: "a"}})
	path, err := beatPath(w.ID)
	if err != nil {
		t.Fatal(err)
	}

	type contender struct {
		in  io.WriteCloser
		out *bufio.Reader
	}
	var contenders []contender
	for range 4 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestBeatChildProcess$")
		cmd.Env = append(os.Environ(), beatChildEnv+"="+path)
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
		t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
		contenders = append(contenders, contender{in, bufio.NewReader(out)})
	}

	const rounds = 1000
	wrong := map[int]int{}
	old := time.Now().Add(-beatTimeout - time.Hour)
	for range rounds {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		for _, c := range contenders {
			if _, err := io.WriteString(c.in, "go\n"); err != nil {
				t.Fatal(err)
			}
		}
		won := 0
		for _, c := range contenders {
			switch line, err := c.out.ReadString('\n'); {
			case err != nil:
				t.Fatal(err)
			case line == "won\n":
				won++
			case line != "lost\n":
				t.Fatalf("contender failed: %s", line)
			}
		}
		if won != 1 {
			wrong[won]++
		}
	}
	if len(wrong) > 0 {
		t.Errorf("of %d takeovers, these had a number of winners other than 1 (winners: times): %v", rounds, wrong)
	}
}
