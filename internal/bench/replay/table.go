// SPDX-License-Identifier: MIT

package replay

import (
	"fmt"
	"math"
	"strings"
	"text/tabwriter"
)

// Table prints one line per (kind, policy, alpha). The interval is the first seed's.
func Table(rep Report) string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(append([]string{"kind", "policy"}, header(rep)...), "\t"))
	for _, s := range rep.Summaries {
		fmt.Fprintln(w, strings.Join(append([]string{s.Kind, s.Policy}, cells(s)...), "\t"))
	}
	w.Flush()
	b.WriteString(notes(rep))
	fmt.Fprintf(&b, "seeds: %s\n", strings.Trim(fmt.Sprint(rep.Seeds), "[]"))
	return b.String()
}

// Markdown is Table as a page: one section per kind, every policy and alpha in it,
// then the notes and the seeds, so the page is generated and never typed.
func Markdown(rep Report) string {
	var b strings.Builder
	head := append([]string{"policy"}, header(rep)...)
	kind := ""
	for _, s := range rep.Summaries {
		if s.Kind != kind {
			kind = s.Kind
			fmt.Fprintf(&b, "\n## %s\n\n%d splits per row.\n\n| %s |\n|%s\n", kind, s.Splits,
				strings.Join(head, " | "), strings.Repeat("---|", len(head)))
		}
		fmt.Fprintf(&b, "| %s |\n", strings.Join(append([]string{s.Policy}, cells(s)...), " | "))
	}
	if n := notes(rep); n != "" {
		b.WriteString("\n- " + strings.ReplaceAll(strings.TrimSuffix(n, "\n"), "\n", "\n- ") + "\n")
	}
	fmt.Fprintf(&b, "\nSeeds: %s.\n", strings.Join(strings.Fields(strings.Trim(fmt.Sprint(rep.Seeds), "[]")), ", "))
	return b.String()
}

func header(rep Report) []string {
	first := "-"
	if len(rep.Seeds) > 0 {
		first = fmt.Sprint(rep.Seeds[0])
	}
	return []string{"alpha", "false accept per task (mean)", "95% CI, seed " + first, "worst split",
		"splits over alpha", "refusal", "$ per task", "$ per correct accepted", "wrong when accepted"}
}

func cells(s Summary) []string {
	return []string{fmt.Sprintf("%.2f", s.Alpha), fmt.Sprintf("%.4f", s.MeanFalseAccept),
		fmt.Sprintf("[%.4f, %.4f]", s.FirstLo, s.FirstHi), fmt.Sprintf("%.4f", s.WorstFalseAccept),
		fmt.Sprintf("%.0f%%", 100*s.OverAlpha), fmt.Sprintf("%.1f%%", 100*s.Refusal),
		fmt.Sprintf("%.6f", s.CostPerTask), dollars(s.CostPerCorrect), wrongWhenAccepted(s)}
}

// wrongWhenAccepted is P(wrong | accepted), pooled over splits: what a user of an
// accepted answer meets, next to the per-task rate alpha bounds.
func wrongWhenAccepted(s Summary) string {
	if s.Accepted == 0 {
		return "n/a (none accepted)"
	}
	return fmt.Sprintf("%.4f (%d/%d)", float64(s.WrongAccepted)/float64(s.Accepted), s.WrongAccepted, s.Accepted)
}

func notes(rep Report) string {
	var b strings.Builder
	for _, s := range rep.Summaries {
		if len(s.Bars) > 0 {
			fmt.Fprintf(&b, "bars per candidate, %s %s alpha %.2f: %s\n", s.Kind, s.Policy, s.Alpha, bars(s.Bars))
		}
		if s.Untestable > 0 {
			fmt.Fprintf(&b, "%s %s alpha %.2f: %d check pair(s) linked for lack of shared wrong answers (first split)\n",
				s.Kind, s.Policy, s.Alpha, s.Untestable)
		}
	}
	return b.String()
}

func dollars(u USD) string {
	if math.IsNaN(float64(u)) {
		return "n/a (none correct)"
	}
	return fmt.Sprintf("%.6f", float64(u))
}

func bars(b []float64) string {
	parts := make([]string, len(b))
	for i, x := range b {
		parts[i] = fmt.Sprintf("%.4g", x)
	}
	return strings.Join(parts, ", ")
}
