// SPDX-License-Identifier: MIT

// Package checks parses a named check and runs it on one answer, the one path
// dispatch, serve and the MCP server share so they cannot drift apart.
package checks

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ankit373/hydra/internal/cache"
	"github.com/ankit373/hydra/internal/checkgen"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/ground"
	"github.com/ankit373/hydra/internal/linkcheck"
	"github.com/ankit373/hydra/internal/oracle"
	"github.com/ankit373/hydra/internal/trust"
	"github.com/ankit373/hydra/internal/util"
	"github.com/ankit373/hydra/internal/workspace"
)

// Specs are the checks that read the answer itself, so a dispatch, which
// writes no file, can still run them.
var Specs = []string{"ground", "links", "citations", "match:labels=<file>", "match:pattern=<re>", sumSpec, "cmd:<command with {answer} or {file}>"}

const sumSpec = "sum:<total>=<list>[].<field> or sum:<total>=<field>,<field>"

// AnswerSpecs read only the answer and its source: no file, no URL, no command.
// They are all a client or a model may name, since either may not be the local user.
var AnswerSpecs = []string{"ground", "match:pattern=<re>", sumSpec}

// AnswerOnly reports whether spec is one of AnswerSpecs.
func AnswerOnly(spec string) bool {
	return spec == "ground" || strings.HasPrefix(spec, "match:pattern=") || strings.HasPrefix(spec, "sum:")
}

// ReadsAnswer reports whether spec judges the answer text. A cmd: check with no
// placeholder judges its directory, so it can also run before there is an answer.
func ReadsAnswer(spec string) bool {
	return !strings.HasPrefix(spec, "cmd:") || strings.Contains(spec, "{answer}") || strings.Contains(spec, "{file}")
}

// ErrCmdOff refuses a cmd: check where the spec came from outside the machine's user.
var ErrCmdOff = errors.New("cmd: checks run a command and are off here")

// Options says what a caller allows. The zero value is the safe one.
type Options struct {
	Cmd bool // allow cmd: checks; only for specs the local user typed
	// Dir runs cmd: checks there. A command may then leave out {answer} and {file}, since it judges the directory.
	Dir string
	// Offline runs cmd: checks with no network where the platform can cut it.
	Offline bool
}

// Check is one parsed check.
type Check struct {
	Oracle oracle.Oracle
	Source string         // the calibration key
	Ground *ground.Oracle // set for ground only, whose spans a caller may want
}

// Parse builds one check, refusing a bad spec before anything runs.
func Parse(spec, prompt string, opt Options) (Check, error) {
	kind, arg, _ := strings.Cut(spec, ":")
	switch {
	case spec == "ground":
		g := &ground.Oracle{Prompt: prompt}
		return Check{Oracle: g, Source: g.Key(), Ground: g}, nil
	case spec == "links":
		o := &linkcheck.Oracle{Gate: linkcheck.LedgerGate(linkcheck.Source)}
		return Check{Oracle: o, Source: o.Key()}, nil
	case spec == "citations":
		o := &linkcheck.Citations{Gate: linkcheck.LedgerGate(linkcheck.CitationsSource), CacheDir: filepath.Join(cache.Dir(), "citations")}
		return Check{Oracle: o, Source: o.Key()}, nil
	case kind == "match":
		return parseMatch(arg)
	case kind == "sum":
		o, err := checkgen.NewSum(arg)
		if err != nil {
			return Check{}, err
		}
		return Check{Oracle: o, Source: o.Source}, nil
	case kind == "cmd":
		if !opt.Cmd {
			return Check{}, ErrCmdOff
		}
		// Without a placeholder the command never sees the answer, which is why --verify is refused.
		if opt.Dir == "" && !ReadsAnswer(spec) {
			return Check{}, errors.New("the command has no {answer} or {file}, so it cannot see the answer")
		}
		fields := strings.Fields(arg)
		if len(fields) == 0 {
			return Check{}, errors.New("cmd: needs a command")
		}
		o := &oracle.CommandOracle{Template: arg, Source: "verifier:" + fields[0], Dir: opt.Dir, Offline: opt.Offline, Env: workspace.ValidatorEnvNames(config.ScriptHome())}
		return Check{Oracle: o, Source: o.Source}, nil
	}
	return Check{}, errors.New("unknown check, want one of " + strings.Join(Specs, ", "))
}

// parseMatch reads labels=<file> or pattern=<re>; the id is the file's name or the pattern.
func parseMatch(arg string) (Check, error) {
	key, val, _ := strings.Cut(arg, "=")
	var (
		o   *oracle.MatchOracle
		err error
	)
	switch key {
	case "labels":
		var labels []string
		if labels, err = ReadLabels(val); err != nil {
			return Check{}, err
		}
		o, err = oracle.NewMatch(filepath.Base(val), labels, "")
	case "pattern":
		o, err = oracle.NewMatch(val, nil, val)
	default:
		return Check{}, errors.New("match takes labels=<file> or pattern=<re>")
	}
	if err != nil {
		return Check{}, err
	}
	return Check{Oracle: o, Source: o.Source}, nil
}

// ReadLabels is one label per line; blank lines and '#' comments are skipped.
func ReadLabels(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("labels: %w", err)
	}
	defer f.Close()
	var labels []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			labels = append(labels, l)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("labels %s: %w", path, err)
	}
	if len(labels) == 0 {
		return nil, fmt.Errorf("labels %s holds no label", path)
	}
	return labels, nil
}

// Verdict is one check on one answer. Checked false means the check could not
// run, which is never a pass; Detail then says why.
type Verdict struct {
	Source      string         `json:"source"`
	Checked     bool           `json:"checked"`
	Passed      bool           `json:"passed"`
	Detail      string         `json:"detail"`
	Unsupported []ground.Claim `json:"unsupported,omitempty"` // ground only: spans the prompt does not hold
}

// SourcePrompt fences a caller's source the way a dispatch prompt carries
// context, so ground finds it; "" when there is none.
func SourcePrompt(source string) string {
	if source == "" {
		return ""
	}
	return util.WrapUntrusted("SOURCE", source)
}

// Run parses spec and judges answer with it. The error is a bad spec only.
func Run(ctx context.Context, spec, answer, prompt string, opt Options) (Verdict, error) {
	c, err := Parse(spec, prompt, opt)
	if err != nil {
		return Verdict{}, err
	}
	v, err := c.Oracle.Verify(ctx, answer, trust.Task{})
	if err != nil {
		return Verdict{Source: c.Source, Detail: err.Error()}, nil
	}
	out := Verdict{Source: c.Source, Checked: true, Passed: v.Passed, Detail: v.Detail}
	if c.Ground != nil {
		out.Unsupported = c.Ground.Last.Unsupported
	}
	return out, nil
}
