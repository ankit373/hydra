// SPDX-License-Identifier: MIT

// Command mutationreport turns Gremlins JSON reports into one Markdown summary:
// a score per package and the mutants no test caught. It reports, it never fails a run.
//
// Usage:
//
//	go run ./ci/mutationreport -title "Changed lines" -out summary.md shard-*.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
)

// maxLived caps the surviving-mutant list; a job summary holds at most 1 MiB.
const maxLived = 300

func main() {
	title := flag.String("title", "Mutation testing", "heading of the summary")
	out := flag.String("out", "", "write the Markdown here instead of stdout")
	flag.Parse()

	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "mutationreport: name at least one Gremlins JSON report")
		os.Exit(2)
	}
	var mutants []mutant
	for _, p := range flag.Args() {
		ms, err := load(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "mutationreport: %v\n", err)
			os.Exit(2)
		}
		mutants = append(mutants, ms...)
	}

	var b strings.Builder
	render(&b, *title, mutants)
	if *out == "" {
		fmt.Print(b.String())
		return
	}
	if err := os.WriteFile(*out, []byte(b.String()), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "mutationreport: %v\n", err)
		os.Exit(2)
	}
}

type mutant struct {
	ID, File, Type, Status string
	Line, Column           int
}

type report struct {
	Files []struct {
		Name      string `json:"file_name"`
		Mutations []struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			Status string `json:"status"`
			Line   int    `json:"line"`
			Column int    `json:"column"`
		} `json:"mutations"`
	} `json:"files"`
}

func load(p string) ([]mutant, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var r report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	var out []mutant
	for _, f := range r.Files {
		for _, m := range f.Mutations {
			// Outside --diff, or not compilable: Gremlins leaves both out of every score.
			if m.Status == "SKIPPED" || m.Status == "NOT VIABLE" {
				continue
			}
			// The ID starts with the module-relative path; file_name is relative
			// to the scanned directory when Gremlins is given only one.
			file, _, ok := strings.Cut(m.ID, ":")
			if !ok {
				file = f.Name
			}
			out = append(out, mutant{ID: m.ID, File: file, Type: m.Type, Status: m.Status, Line: m.Line, Column: m.Column})
		}
	}
	return out, nil
}

type tally struct {
	pkg                                 string
	killed, lived, notCovered, timedOut int
}

func (t *tally) add(status string) {
	switch status {
	case "KILLED":
		t.killed++
	case "LIVED":
		t.lived++
	case "NOT COVERED":
		t.notCovered++
	case "TIMED OUT", "RUN TIMED OUT":
		t.timedOut++
	}
}

// efficacy and coverage are Gremlins' own formulas (gremlins.dev, unleash flags).
func (t tally) efficacy() string { return pct(t.killed, t.killed+t.lived) }
func (t tally) coverage() string {
	return pct(t.killed+t.lived, t.killed+t.lived+t.notCovered)
}

func pct(n, d int) string {
	if d == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(d))
}

func render(w io.Writer, title string, mutants []mutant) {
	byPkg := map[string]*tally{}
	total := tally{pkg: "**Total**"}
	var lived []mutant
	for _, m := range mutants {
		pkg := path.Dir(m.File)
		t := byPkg[pkg]
		if t == nil {
			t = &tally{pkg: pkg}
			byPkg[pkg] = t
		}
		t.add(m.Status)
		total.add(m.Status)
		if m.Status == "LIVED" {
			lived = append(lived, m)
		}
	}

	fmt.Fprintf(w, "## %s\n\n", title)
	if len(mutants) == 0 {
		fmt.Fprintln(w, "No mutants in scope.")
		return
	}

	pkgs := make([]*tally, 0, len(byPkg))
	for _, t := range byPkg {
		pkgs = append(pkgs, t)
	}
	// Most survivors first: that is where a missing test is most likely.
	sort.Slice(pkgs, func(i, j int) bool {
		if pkgs[i].lived != pkgs[j].lived {
			return pkgs[i].lived > pkgs[j].lived
		}
		return pkgs[i].pkg < pkgs[j].pkg
	})

	fmt.Fprintln(w, "| Package | Killed | Lived | Not covered | Timed out | Efficacy | Mutant coverage |")
	fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|---:|")
	for _, t := range append(pkgs, &total) {
		fmt.Fprintf(w, "| %s | %d | %d | %d | %d | %s | %s |\n",
			t.pkg, t.killed, t.lived, t.notCovered, t.timedOut, t.efficacy(), t.coverage())
	}
	fmt.Fprintln(w, "\nEfficacy is killed / (killed + lived). Mutant coverage is (killed + lived) / (killed + lived + not covered).")

	if len(lived) == 0 {
		return
	}
	sort.Slice(lived, func(i, j int) bool {
		a, b := lived[i], lived[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Column != b.Column {
			return a.Column < b.Column
		}
		return a.ID < b.ID
	})
	fmt.Fprintf(w, "\n### Surviving mutants (%d)\n\n", len(lived))
	fmt.Fprintln(w, "| Where | Mutation | ID |")
	fmt.Fprintln(w, "|---|---|---|")
	for _, m := range lived[:min(len(lived), maxLived)] {
		fmt.Fprintf(w, "| %s:%d:%d | %s | `%s` |\n", m.File, m.Line, m.Column, m.Type, m.ID)
	}
	if len(lived) > maxLived {
		fmt.Fprintf(w, "\nShowing %d of %d; the JSON artifact has all of them.\n", maxLived, len(lived))
	}
	fmt.Fprintln(w, "\nRerun one after adding a test: `scripts/mutation.sh --mutant '<ID>' ./<package>`")
}
