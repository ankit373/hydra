// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/ankit373/hydra/internal/evalset"
)

// printHarnessStats is `hyctl eval stats --by harness`: one row per model, harness,
// edit format and kind of work.
func printHarnessStats(rows []evalset.HarnessStat, jsonOut bool) error {
	if jsonOut {
		raw, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, string(raw))
		return nil
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "No verified examples yet.")
		return nil
	}
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tHARNESS\tEDIT FORMAT\tKIND\tN\tPASSED\tPASS RATE\t95% LOWER\t")
	thin := 0
	for _, r := range rows {
		format, note := r.EditFormat, ""
		if format == "" {
			format = "-"
		}
		if r.Thin {
			note, thin = "thin", thin+1
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%.1f%%\t%.1f%%\t%s\n",
			r.Head, r.Harness, format, r.Kind, r.N, r.Passed, 100*r.PassRate, 100*r.Lower95, note)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for line := range strings.Lines(b.String()) {
		fmt.Fprintln(stdout, strings.TrimRight(line, " \n"))
	}
	if thin > 0 {
		fmt.Fprintf(stdout, "\n%s\n", dimStyle.Render(fmt.Sprintf(
			"thin: under %d answers, too few to compare", evalset.ThinBelow)))
	}
	return nil
}
