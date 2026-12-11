// SPDX-License-Identifier: MIT

//go:build !windows

package suites

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEvalPlus_PassingSolutionPasses(t *testing.T) {
	s, it := loadEvalPlus(t)
	answer := "Here it is:\n```python\ndef add(a, b):\n    return a + b\n```"
	for name, run := range map[string]func() (bool, error){
		"grade": func() (bool, error) { g, err := s.Grade(t.Context(), it, answer); return g.Passed, err },
		"base":  func() (bool, error) { g, err := s.BaseTests(t.Context(), it, answer); return g.Passed, err },
	} {
		if ok, err := run(); err != nil || !ok {
			t.Errorf("%s: passed=%v, %v", name, ok, err)
		}
	}
}

func TestEvalPlus_BaseOnlySolutionFailsPlus(t *testing.T) {
	s, it := loadEvalPlus(t)
	answer := "def add(a, b):\n    return abs(a) + abs(b)\n" // right only on non-negative inputs
	base, err := s.BaseTests(t.Context(), it, answer)
	if err != nil || !base.Passed {
		t.Fatalf("base: %+v, %v", base, err)
	}
	plus, err := s.Grade(t.Context(), it, answer)
	if err != nil || plus.Passed || plus.Timeout || !strings.Contains(plus.Detail, "wrong output") {
		t.Fatalf("plus: %+v, %v; want a plain fail", plus, err)
	}
}

func TestEvalPlus_TimeoutCountedApart(t *testing.T) {
	s, it := loadEvalPlus(t)
	s.deadline = 5 * time.Second
	for name, body := range map[string]string{
		"the runner's limit": "    while True:\n        pass\n",
		"a swallowed alarm":  "    import time\n    while True:\n        try:\n            time.sleep(1)\n        except BaseException:\n            pass\n",
		// This loop never lets Python run the alarm handler, so the deadline ends it.
		"the deadline": "    while True:\n        try:\n            pass\n        except BaseException:\n            pass\n",
	} {
		g, err := s.Grade(t.Context(), it, "def add(a, b):\n"+body)
		if err != nil || g.Passed || !g.Timeout || !strings.HasPrefix(g.Detail, "timeout:") {
			t.Errorf("%s: got %+v, %v; want a fail marked as a timeout", name, g, err)
		}
	}
}

func TestEvalPlus_NoNetwork(t *testing.T) {
	s, it := loadEvalPlus(t)
	escape := filepath.Join(t.TempDir(), "escaped.txt")
	for name, body := range map[string]string{
		"socket":     "    import socket\n    socket.socket().connect(('127.0.0.1', 9))\n    return a + b\n",
		"dns":        "    import socket\n    socket.getaddrinfo('example.com', 80)\n    return a + b\n",
		"subprocess": "    import subprocess\n    subprocess.run(['true'])\n    return a + b\n",
		"ctypes":     "    import ctypes\n    return a + b\n",
		"write":      "    open(" + "'" + escape + "'" + ", 'w').write('x')\n    return a + b\n",
	} {
		g, err := s.Grade(t.Context(), it, "def add(a, b):\n"+body)
		if err != nil || g.Passed || g.Timeout || !strings.Contains(g.Detail, "sandbox:") {
			t.Errorf("%s: got %+v, %v; want a fail from the sandbox", name, g, err)
		}
	}
	if _, err := os.Stat(escape); !os.IsNotExist(err) {
		t.Errorf("a solution wrote outside its directory: %v", err)
	}
}

// A grader that cannot run says so; it never reads as a failed answer.
func TestEvalPlus_NoVerdictIsAnErrorNotAFail(t *testing.T) {
	s, it := loadEvalPlus(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if g, err := s.Grade(ctx, it, "def add(a, b):\n    return a + b\n"); err == nil {
		t.Errorf("a cancelled grade returned %+v", g)
	}
	t.Setenv("PATH", t.TempDir())
	if g, err := s.Grade(t.Context(), it, "def add(a, b):\n    return a + b\n"); err == nil || !strings.Contains(err.Error(), "python3") {
		t.Errorf("no python3 gave %+v, %v", g, err)
	}
}

// Each answer is graded as EvalPlus 0.3.1 grades it: inputs it stores as lists reach
// the function as tuples, Mbpp/2 compares as sets, and Infinity reads as a float.
func TestEvalPlus_MbppGradesLikeEvalPlus(t *testing.T) {
	s, items := loadMbpp(t)
	for _, c := range []struct {
		name, id, answer string
		pass             bool
	}{
		{"tuple input", "Mbpp/116", "def tuple_to_int(nums):\n    assert isinstance(nums, tuple)\n    return int(''.join(map(str, nums)))\n", true},
		{"wrong on plus", "Mbpp/116", "def tuple_to_int(nums):\n    return int(''.join(map(str, nums))) if nums[-1] else 0\n", false},
		{"set order", "Mbpp/2", "```python\ndef similar_elements(a, b):\n    return tuple(sorted(set(a) & set(b), reverse=True))\n```", true},
		{"set wrong", "Mbpp/2", "def similar_elements(a, b):\n    return tuple(set(a) | set(b))\n", false},
		{"infinity", "Mbpp/404", "def minimum(a, b):\n    return a if a <= b else b\n", true},
		{"infinity wrong", "Mbpp/404", "def minimum(a, b):\n    return max(a, b) if abs(a) == float('inf') else min(a, b)\n", false},
	} {
		g, err := s.Grade(t.Context(), items[c.id], c.answer)
		if err != nil || g.Passed != c.pass || g.Timeout {
			t.Errorf("%s: got %+v, %v; want passed=%v", c.name, g, err, c.pass)
		}
	}
}
