// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// testEnv is a task directory with its own ledger files, so no test reads $HYDRA_HOME.
func testEnv(t *testing.T) Env {
	t.Helper()
	ledgerDir := t.TempDir()
	return Env{
		Dir:    t.TempDir(),
		Cap:    64,
		Policy: filepath.Join(ledgerDir, "policy.json"),
		Ledger: filepath.Join(ledgerDir, "ledger.jsonl"),
	}
}

func args(t *testing.T, kv ...string) json.RawMessage {
	t.Helper()
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// printCmd and sleepCmd are the same command in sh and in cmd.exe.
func printCmd(file string) string {
	if runtime.GOOS == "windows" {
		return "type " + file
	}
	return "cat " + file
}

// On Windows it loops inside cmd.exe itself: Windows cannot kill a timed-out
// command's children yet (#738), and a live child would lock the temp dir.
func sleepCmd() string {
	if runtime.GOOS == "windows" {
		return "for /L %i in (1,0,2) do @rem"
	}
	return "sleep 30"
}

func TestRun_Capped(t *testing.T) {
	env := testEnv(t)
	writeFile(t, filepath.Join(env.Dir, "log.txt"), "START"+strings.Repeat("x", 10_000)+"END")
	out, err := Run(env).Call(context.Background(), args(t, "command", printCmd("log.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "exit 0\nSTART") || !strings.HasSuffix(out, "END") {
		t.Errorf("want the exit status, the first part and the last part, got %q", out)
	}
	if !strings.Contains(out, "bytes cut") || len(out) > 200 {
		t.Errorf("long output was not cut to the cap (%d bytes): %q", len(out), out)
	}
}

func TestRun_ExitStatus(t *testing.T) {
	out, err := Run(testEnv(t)).Call(context.Background(), args(t, "command", "exit 3"))
	if err != nil || !strings.HasPrefix(out, "exit 3") {
		t.Errorf("got %q, %v; a failing command is a result the model reads, not an error", out, err)
	}
}

func TestRun_RefusedByLedger(t *testing.T) {
	for _, decision := range []string{"deny", "ask"} {
		env := testEnv(t)
		writeFile(t, env.Policy, `{"rules":[{"tool":"run","action":"exec","decision":"`+decision+`"}]}`)
		marker := filepath.Join(env.Dir, "ran")
		_, err := Run(env).Call(context.Background(), args(t, "command", "echo x > ran"))
		if err == nil || !strings.Contains(err.Error(), decision) || !strings.Contains(err.Error(), "rule 0") {
			t.Errorf("%s: err = %v, want a refusal naming the decision and the rule", decision, err)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Errorf("%s: the command ran anyway", decision)
		}
		if logged, _ := os.ReadFile(env.Ledger); !strings.Contains(string(logged), `"decision":"`+decision+`"`) {
			t.Errorf("%s: the refusal is not in the ledger: %s", decision, logged)
		}
	}
}

func TestRun_Timeout(t *testing.T) {
	env := testEnv(t)
	env.Timeout = 200 * time.Millisecond
	start := time.Now()
	out, err := Run(env).Call(context.Background(), args(t, "command", sleepCmd()))
	if err != nil || !strings.HasPrefix(out, "timed out") {
		t.Errorf("got %q, %v, want a timed out result", out, err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("took %s; the timeout did not kill the command", took)
	}
}

func TestRead_RefusesOutsideDir(t *testing.T) {
	env := testEnv(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	writeFile(t, outside, "secret")
	paths := []string{"../" + filepath.Base(filepath.Dir(outside)) + "/secret.txt", outside}
	if err := os.Symlink(outside, filepath.Join(env.Dir, "link")); err == nil {
		paths = append(paths, "link")
	}
	for _, p := range paths {
		out, err := Read(env).Call(context.Background(), args(t, "path", p))
		if err == nil || strings.Contains(out, "secret") {
			t.Errorf("read %q gave %q, %v; want a refusal", p, out, err)
		}
	}
}

func TestRead_RefusesDirectory(t *testing.T) {
	env := testEnv(t)
	if err := os.Mkdir(filepath.Join(env.Dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(env).Call(context.Background(), args(t, "path", "sub")); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("err = %v, want a not a regular file refusal", err)
	}
}

func TestRead_Capped(t *testing.T) {
	env := testEnv(t)
	if err := os.Mkdir(filepath.Join(env.Dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(env.Dir, "sub", "big.txt"), "START"+strings.Repeat("y", 5000)+"END")
	out, err := Read(env).Call(context.Background(), args(t, "path", "sub/big.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "\nSTART") || !strings.Contains(out, "END\n") || !strings.Contains(out, "bytes cut") {
		t.Errorf("want the first and last parts with the cut counted, got %q", out)
	}
}

func TestClip_ShortOutputWhole(t *testing.T) {
	c := newClip(10)
	for _, s := range []string{"ab", "cd", "ef"} {
		_, _ = c.Write([]byte(s))
	}
	if got := c.String(); got != "abcdef" {
		t.Errorf("got %q, want the output whole", got)
	}
	_, _ = c.Write([]byte("ghijklmnop"))
	if got := c.String(); got != "abcde\n[... 6 bytes cut ...]\nlmnop" {
		t.Errorf("got %q", got)
	}
}
