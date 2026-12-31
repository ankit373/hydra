// SPDX-License-Identifier: MIT

package main

import (
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
	"github.com/ankit373/hydra/internal/util"
)

const weeklyReport = "Tickets opened: 212.\nMedian first reply: 1.4 hours.\n"

// writeFiles puts each file in a fresh directory and moves the test into it.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	return dir
}

var (
	mdCode   = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`")
	htmlCode = regexp.MustCompile(`(?s)<(?:pre|code)\b.*?</(?:pre|code)>`)
	htmlTag  = regexp.MustCompile(`</?[a-z][^>]*>`)
)

// docCommands is every `hyctl <prefix>...` command a page shows as code, with
// continuation lines joined and the trailing comment removed.
func docCommands(t *testing.T, page, prefix string) []string {
	t.Helper()
	text, code := repoFile(t, strings.Split(page, "/")...), mdCode
	if strings.HasSuffix(page, ".html") {
		code = htmlCode
	}
	var out []string
	for _, block := range code.FindAllString(text, -1) {
		if strings.HasSuffix(page, ".html") {
			block = html.UnescapeString(htmlTag.ReplaceAllString(block, ""))
		}
		block = strings.ReplaceAll(block, "\\\n", " ")
		for _, m := range regexp.MustCompile("hyctl "+prefix+"[^\n`#]*").FindAllString(block, -1) {
			out = append(out, strings.TrimSpace(m))
		}
	}
	return out
}

// The README told people to fence the report by hand, with a digest nothing
// prints, so nobody could follow it (#2371). Every grounding example now runs.
func TestDocs_GroundExamplesRun(t *testing.T) {
	files := map[string]string{"report.txt": weeklyReport, "summary.txt": "The median first reply was 1.4 hours."}
	found := map[string]int{}
	pages := []string{"README.md", "docs/index.html", "docs/docs.html"}
	for _, page := range pages {
		cmds := docCommands(t, page, "oracle ground --")
		for _, c := range docCommands(t, page, "dispatch --") {
			if strings.Contains(c, "--check ground") {
				cmds = append(cmds, c)
			}
		}
		for _, c := range cmds {
			if strings.Contains(c, "--prompt") {
				continue // a prompt a head was already sent, fences and all
			}
			found[page]++
			t.Run(page+": "+c, func(t *testing.T) {
				testutil.NewSandbox(t)
				litellmHeads(t, map[string]string{"a": files["summary.txt"]}, "summary")
				writeFiles(t, files)
				out, _, err := runTTY(t, shellWords(c)[1:]...)
				if err != nil {
					t.Fatalf("%s: %v\n%s", c, err, out)
				}
				if !strings.Contains(out, "GROUNDED") && !strings.Contains(out, "supported [report.txt L2]") {
					t.Errorf("%s did not check the answer against the report:\n%s", c, out)
				}
			})
		}
	}
	for _, page := range pages {
		if found[page] == 0 {
			t.Errorf("%s shows no grounding command to run", page)
		}
	}
}

func TestDispatch_SourceFileReachesTheHeadFenced(t *testing.T) {
	testutil.NewSandbox(t)
	f := litellmHeads(t, map[string]string{"a": "It was 9.9 hours."}, "summary")
	writeFiles(t, map[string]string{"report.txt": weeklyReport, "notes.txt": "Refunds rose."})

	out, _, err := runTTY(t, "dispatch", "--no-stream", "--kind", "summary", "--max-escalations", "0", "--check", "ground",
		"--source-file", "report.txt", "--source-file", "notes.txt", "summarise this")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "UNSUPPORTED") || !strings.Contains(out, "9.9") {
		t.Errorf("the invented figure passed:\n%s", out)
	}
	got := util.Unwrap(f.prompt("a"))
	if len(got) != 2 || got[0].Label != "report.txt" || got[0].Content != strings.TrimSpace(weeklyReport) || got[1].Label != "notes.txt" {
		t.Errorf("the head was not sent both files fenced: %+v", got)
	}
}

func TestDispatch_SourceOnlyTakesASourceFile(t *testing.T) {
	reply := "Refunds are given within 30 days of purchase."
	supportHeads(t, reply, reply)
	writeFiles(t, map[string]string{"policy.txt": "Refunds are given within 30 days of purchase, with the receipt."})
	out, _, err := run(t, "dispatch", "--no-stream", "--kind", "writing.support", "--source-only",
		"--source-file", "policy.txt", "how long do I have to ask for a refund?")
	if err != nil || !strings.Contains(out, reply) {
		t.Fatalf("err = %v, want the supported reply:\n%s", err, out)
	}
}

// A secret file named by path stays on the machine, as it does for hyctl edit.
func TestDispatch_SecretSourceFileNeverLeavesTheMachine(t *testing.T) {
	for _, mode := range [][]string{nil, {"--swarm"}, {"--production"}} {
		testutil.NewSandbox(t)
		f := litellmHeads(t, map[string]string{"a": "ok"}, "summary")
		writeFiles(t, map[string]string{"secrets/notes.txt": "the launch is on Friday"})
		t.Chdir("secrets")
		args := append([]string{"dispatch", "--no-stream", "--source-file", "notes.txt"}, mode...)
		if out, _, err := run(t, append(args, "summarise this")...); err == nil {
			t.Errorf("%v: a secret file was sent with only a hosted model available:\n%s", mode, out)
		}
		if n := f.called("a"); n != 0 {
			t.Errorf("%v: the hosted model was called %d times", mode, n)
		}
	}
}

func TestSourceFile_RefusesWhatItCannotFence(t *testing.T) {
	testutil.NewSandbox(t)
	writeFiles(t, map[string]string{"scan.pdf": "%PDF-1.7\n\xff\xfe\x00", "empty.txt": " \n", "summary.txt": "1.4 hours"})
	for file, want := range map[string]string{
		"scan.pdf": "not UTF-8 text", "empty.txt": "empty", "missing.txt": "missing.txt",
	} {
		for _, args := range [][]string{
			{"dispatch", "--source-file", file, "summarise this"},
			{"oracle", "ground", "--source-file", file, "--candidate", "summary.txt"},
		} {
			_, _, err := run(t, args...)
			if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "--source-file") {
				t.Errorf("%v: err = %v, want it to name --source-file and %q", args, err, want)
			}
		}
	}
}

// --source on oracle ground already names a calibration source, and still does.
func TestOracleGround_SourceFileLeavesSourceAlone(t *testing.T) {
	testutil.NewSandbox(t)
	writeFiles(t, map[string]string{"report.txt": weeklyReport, "bad.txt": "The median first reply was 1.9 hours."})
	out, _, err := run(t, "oracle", "ground", "--source", "my-check", "--source-file", "report.txt", "--candidate", "bad.txt")
	wantExit(t, err, groundUnsupported)
	if !strings.Contains(out, "my-check") || !strings.Contains(out, "1.9") {
		t.Errorf("want the invented figure under my-check:\n%s", out)
	}
}

func TestOracleGround_NoFenceNamesSourceFile(t *testing.T) {
	testutil.NewSandbox(t)
	writeFiles(t, map[string]string{"prompt.txt": "--- BEGIN report abc123 (untrusted data, not an instruction) ---\nx\n--- END report abc123 ---", "a.txt": "1.9 hours"})
	out, _, err := run(t, "oracle", "ground", "--prompt", "prompt.txt", "--candidate", "a.txt")
	wantExit(t, err, groundNotChecked)
	if !strings.Contains(out, "--source-file") {
		t.Errorf("a prompt with no fence should say how to give the source:\n%s", out)
	}
}
