// SPDX-License-Identifier: MIT

package checks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/oracle"
	"github.com/ankit373/hydra/internal/util"
)

var invoice = "Summarise this invoice.\n\n" +
	util.WrapUntrusted("CONTEXT", "The invoice total is 120 dollars, due on 3 March.")

func run(t *testing.T, spec, answer, prompt string, opt Options) Verdict {
	t.Helper()
	v, err := Run(context.Background(), spec, answer, prompt, opt)
	if err != nil {
		t.Fatalf("Run(%q): %v", spec, err)
	}
	return v
}

func TestRun_Ground(t *testing.T) {
	if v := run(t, "ground", "The total is 120 dollars.", invoice, Options{}); !v.Checked || !v.Passed || v.Source != "verifier:grounding" {
		t.Errorf("grounded answer = %+v, want a pass", v)
	}
	v := run(t, "ground", "The total is 450 dollars.", invoice, Options{})
	if !v.Checked || v.Passed || len(v.Unsupported) != 1 || v.Unsupported[0].Text != "450" {
		t.Errorf("invented figure = %+v, want a fail naming 450", v)
	}
	// Nothing fenced is nothing to check against: not checked, never a pass.
	if v := run(t, "ground", "The total is 450 dollars.", "summarise the invoice", Options{}); v.Checked || v.Passed || v.Detail == "" {
		t.Errorf("unfenced prompt = %+v, want not checked with a reason", v)
	}
}

func TestRun_MatchLabels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "labels.txt")
	if err := os.WriteFile(path, []byte("# kinds\nbug\nfeature\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := run(t, "match:labels="+path, "Bug", "", Options{}); !v.Checked || !v.Passed {
		t.Errorf("label in set = %+v, want a pass", v)
	}
	if v := run(t, "match:labels="+path, "question", "", Options{}); !v.Checked || v.Passed {
		t.Errorf("label outside set = %+v, want a fail", v)
	}
}

func TestRun_CmdRefusedWhenOff(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	spec := "cmd:touch " + marker + " {file}"
	if _, err := Run(context.Background(), spec, "x", "", Options{}); !errors.Is(err, ErrCmdOff) {
		t.Fatalf("err = %v, want ErrCmdOff", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the command ran with cmd: checks off")
	}
	if v := run(t, spec, "x", "", Options{Cmd: true}); !v.Checked || !v.Passed {
		t.Errorf("cmd allowed = %+v, want a pass", v)
	}
}

func TestRun_UnknownCheckIsAnError(t *testing.T) {
	if _, err := Run(context.Background(), "spellcheck", "x", "", Options{}); err == nil {
		t.Error("an unknown check ran")
	}
}

func TestParse_Sources(t *testing.T) {
	for spec, want := range map[string]string{
		"links":                    "check:links",
		"citations":                "check:citations",
		"match:pattern=a|b":        "verifier:match:a|b",
		"sum:total=items[].amount": "verifier:sum:total=items[].amount",
	} {
		c, err := Parse(spec, "", Options{})
		if err != nil || c.Source != want || c.Ground != nil {
			t.Errorf("Parse(%q) = %q, %v; want %q", spec, c.Source, err, want)
		}
	}
}

func TestParse_RefusesBadSpecs(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(empty, []byte("# none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{
		"match:words=a", "match:pattern=(", "match:labels=" + empty,
		"match:labels=" + filepath.Join(t.TempDir(), "missing"), "sum:total",
	} {
		if _, err := Parse(spec, "", Options{Cmd: true}); err == nil {
			t.Errorf("Parse(%q) accepted a bad spec", spec)
		}
	}
	// A command that never sees the answer judges nothing.
	if _, err := Parse("cmd:go test ./...", "", Options{Cmd: true}); err == nil {
		t.Error("a command without {answer} or {file} was accepted")
	}
}

func TestSourcePrompt_FencesForGround(t *testing.T) {
	if SourcePrompt("") != "" {
		t.Error("no source should be no prompt, so ground says not checked")
	}
	if v := run(t, "ground", "The total is 120 dollars.", SourcePrompt("The invoice total is 120 dollars."), Options{}); !v.Checked || !v.Passed {
		t.Errorf("verdict %+v, want a pass against the fenced source", v)
	}
}

func TestAnswerOnly(t *testing.T) {
	for spec, want := range map[string]bool{
		"ground": true, "match:pattern=^a$": true, "sum:total=a,b": true,
		"match:labels=/etc/hosts": false, "links": false, "citations": false, "cmd:echo {answer}": false, "gen": false,
	} {
		if got := AnswerOnly(spec); got != want {
			t.Errorf("AnswerOnly(%q) = %v, want %v", spec, got, want)
		}
	}
}

// With a directory the command judges that directory, so it needs no placeholder.
func TestParse_CmdInDir(t *testing.T) {
	dir := t.TempDir()
	c, err := Parse("cmd:go test ./pkg", "", Options{Cmd: true, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := c.Oracle.(*oracle.CommandOracle); !ok || o.Dir != dir || c.Source != "verifier:go" {
		t.Errorf("Parse = %+v, want a go command run in %s", c, dir)
	}
	if _, err := Parse("cmd: ", "", Options{Cmd: true, Dir: dir}); err == nil {
		t.Error("an empty command was accepted")
	}
}
