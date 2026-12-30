// SPDX-License-Identifier: MIT

package trust

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DefaultDomain is the calibration domain used when a caller names none.
const DefaultDomain = "default"

// Domain normalizes a caller-supplied calibration domain.
//
// The rule used to live privately in swarm.Run, swarm.SPRT and logTrustRun, so
// a run and its log entry both recorded "default" while the error path saw the
// raw "" and told the user to run `--domain ` with no value (#732). One copy,
// so no caller can be the one that missed it.
//
// Space is trimmed because a domain is a map key: " go" and "go" would be two
// calibration histories that look identical in every report.
//
// A bare file extension is the code cell it was filed as before kinds of
// work, so go reads as code.go and old rows count wherever this is called.
// Any other bare key (billing, bench) is left as it is (#1512).
func Domain(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return DefaultDomain
	case codeExtensions[s]:
		return "code." + s
	}
	return s
}

// codeExtensions is every extension read as an old code cell. An extension
// missing here still gets code.<ext> from DomainForFile; only its bare
// history before #1512 stays in its own cell.
var codeExtensions = func() map[string]bool {
	m := map[string]bool{}
	for _, e := range strings.Fields(`go py pyi ts tsx js jsx mjs cjs rs java kt kts c h cc cpp
		cxx hpp hh cs rb php swift scala sh bash zsh fish ps1 sql lua r m mm dart ex exs erl hs
		ml mli clj cljs vue svelte html htm css scss sass less json jsonc yaml yml toml xml md
		mdx rst proto tf hcl gradle groovy pl pm zig nim jl f90 vb fs fsx sol wasm cmake mk`) {
		m[e] = true
	}
	return m
}()

// DomainForFile derives the calibration domain for work on a file:
// code.<extension>, lowercased, code.general when it has none, and
// DefaultDomain when there is no file.
//
// This has to be one function. editor and review each derived it inline from
// filepath.Ext while `hyctl dispatch --confidence` looked up whatever --domain
// said, so a session that edited Go files filled the "go" cell while every
// confidence run read "default" and found nothing, refusing with ErrNoEvidence
// however much history had accumulated (#785).
//
// Lowercased because a map key is case-sensitive and ".Go" and ".go" are the
// same language; the extension alone rather than anything richer because it is
// what both writers already recorded, and changing the shape would orphan the
// history that exists.
func DomainForFile(path string) string {
	if strings.TrimSpace(path) == "" {
		return DefaultDomain
	}
	ext := strings.TrimPrefix(filepath.Ext(strings.TrimSpace(path)), ".")
	if ext == "" {
		ext = DefaultArea
	}
	return "code." + strings.ToLower(ext)
}

// ErrTaskClass refuses a class outside the key grammar.
var ErrTaskClass = errors.New("task class must be dotted lowercase, e.g. classification.banking77")

// taskClassGrammar requires a dot. A coding cell is code.<ext>, so a served
// class can share its key only by naming code.<ext> on purpose (#888, #1512).
var taskClassGrammar = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(\.[a-z0-9][a-z0-9_-]*)+$`)

// maxTaskClass bounds a client-supplied key before it reaches every log row.
const maxTaskClass = 128

// TaskClass normalises a client- or route-supplied class (trim, lowercase) and
// refuses anything outside the grammar, so a bare extension or a `/` path is
// never accepted as a served class.
func TaskClass(s string) (string, error) {
	c := strings.ToLower(strings.TrimSpace(s))
	if len(c) > maxTaskClass || !taskClassGrammar.MatchString(c) {
		return "", fmt.Errorf("%w: got %q", ErrTaskClass, s)
	}
	return c, nil
}

// unreadableSourcePrefixes are the source-key shapes the router never looks up.
// SPRT keys calibration on a head's own ID (see swarm's trust.Source), so a row
// filed under "model:<name>" is written and never read.
var unreadableSourcePrefixes = []string{"model:", "head:", "provider:"}

// UnreadableSourceKey reports whether a calibration source key is one the SPRT
// ensemble can never match, and why.
//
// The docs told people to record `--source model:claude-sonnet` while the
// router looks up the raw head ID from `hyctl probe`, so those rows accumulated
// somewhere nothing reads (#785). Verifier keys are exempt: `hyctl oracle
// verify` both writes and reads "verifier:<cmd>", so that prefix is coherent.
func UnreadableSourceKey(source string) (reason string, unreadable bool) {
	lower := strings.ToLower(strings.TrimSpace(source))
	for _, p := range unreadableSourcePrefixes {
		if strings.HasPrefix(lower, p) {
			return "the ensemble keys calibration on a head's own ID, not a " +
				strconv.Quote(p) + " prefix, so this row will never be read", true
		}
	}
	return "", false
}
