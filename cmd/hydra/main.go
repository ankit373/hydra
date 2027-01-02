// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/ankit373/hydra/internal/budget"
	"github.com/ankit373/hydra/internal/build"
	"github.com/ankit373/hydra/internal/capabilities"
	namedchecks "github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/classify"
	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/cost"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/editor"
	"github.com/ankit373/hydra/internal/egress"
	"github.com/ankit373/hydra/internal/entropy"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/graph"
	"github.com/ankit373/hydra/internal/health"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/mcpregistry"
	"github.com/ankit373/hydra/internal/ope"
	"github.com/ankit373/hydra/internal/optimal"
	"github.com/ankit373/hydra/internal/oracle"
	"github.com/ankit373/hydra/internal/otlp"
	"github.com/ankit373/hydra/internal/parallel"
	"github.com/ankit373/hydra/internal/payload"
	"github.com/ankit373/hydra/internal/pending"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/pricing"
	"github.com/ankit373/hydra/internal/probe"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/recipe"
	"github.com/ankit373/hydra/internal/review"
	"github.com/ankit373/hydra/internal/rollup"
	"github.com/ankit373/hydra/internal/runid"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/sandbox"
	"github.com/ankit373/hydra/internal/security"
	"github.com/ankit373/hydra/internal/shellpath"
	"github.com/ankit373/hydra/internal/signals"
	"github.com/ankit373/hydra/internal/swarm"
	"github.com/ankit373/hydra/internal/trust"
	"github.com/ankit373/hydra/internal/tui"
	"github.com/ankit373/hydra/internal/update"
	"github.com/ankit373/hydra/internal/util"
	"github.com/ankit373/hydra/internal/waterfall"
	"github.com/ankit373/hydra/internal/workspace"

	_ "github.com/ankit373/hydra/internal/provider/acp"
	_ "github.com/ankit373/hydra/internal/provider/agy"
	_ "github.com/ankit373/hydra/internal/provider/cli"
	envprovider "github.com/ankit373/hydra/internal/provider/env"
	_ "github.com/ankit373/hydra/internal/provider/port"
)

func main() {
	// Cancelling this is what tears a run's heads down, now that each has a
	// process group of its own and the terminal's Ctrl+C no longer reaches it
	// (#738). First, because Adopt below can spend 3s in a login shell.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		// Restore the default action, so a second Ctrl+C kills a teardown that
		// has itself wedged rather than being swallowed like the first.
		stop()
	}()

	// Before any command discovers heads. A hyctl or `hyctl tui` started by
	// something other than a shell, a launcher or an IDE, gets a PATH with no
	// CLI head in it at all (#689). No-op when a shell already set one.
	shellpath.Adopt()

	// Fire update check in the background, never blocks startup.
	updateCh := update.CheckAsync()

	if err := rootCmd().ExecuteContext(ctx); err != nil {
		var status exitStatus
		if errors.As(err, &status) {
			os.Exit(int(status))
		}
		if ctx.Err() != nil {
			// 130 is the shell's convention for "killed by SIGINT", and exit
			// codes are a contract here (see exit_code_test.go).
			fmt.Fprintln(stderr, "  interrupted")
			os.Exit(130)
		}
		fmt.Fprintln(stderr, "Error:", err)
		os.Exit(1)
	}

	select {
	case latest := <-updateCh:
		if latest != "" {
			fmt.Fprintf(stderr, "\n  %s  hyctl %s is available → %s\n",
				lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("✦"),
				latest, upgradeCommand(),
			)
		}
	default:
		// Check still in flight, skip notification rather than block.
	}
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "hyctl",
		Short: "Send each AI task to the model best suited to it, and check the answer",
		// `hyctl --version` used to answer "unknown flag" even though a version
		// subcommand existed. It is the near-universal convention, so people
		// type it first. Same text as the subcommand, from one function.
		Version: build.Version,
		// A runtime error (e.g. "no hydra config") used to dump the full flags
		// block for every one of ~25 subcommands, drowning the one line that
		// actually mattered. Propagates to every subcommand, including a
		// flag-parsing error (unknown flag, bad value), which now reads the
		// same way: one line naming the problem. Run --help for the flag list
		// (#464).
		SilenceUsage: true,
		// main prints the error instead, in Cobra's own format, so that a
		// cancelled run can read as "interrupted" rather than as a failure.
		SilenceErrors: true,
		// Before any command discovers heads, so a key saved in the desktop
		// app reaches every reader of the environment with no second lookup.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := config.CheckHome(); err != nil {
				return err
			}
			if err := envprovider.LoadStoredKeys(); err != nil {
				fmt.Fprintf(stderr, "  ⚠ stored API keys could not be read: %v\n", err)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !config.Exists() {
				return runInit(cmd.Context())
			}
			return cmd.Help()
		},
	}
	root.SetVersionTemplate(versionText())
	// Help lists commands by group, so code reads as one capability among several.
	groups := []struct {
		id, title string
		cmds      []*cobra.Command
	}{
		{"route", "Route and check:", []*cobra.Command{
			cmdDispatch(), cmdServe(), cmdRun(), cmdParallel(), cmdWorkflow(), cmdRecipe(),
			cmdOracle(), cmdTrust(), cmdCompare(), cmdEval(), cmdAsk(),
		}},
		{"code", "For code:", []*cobra.Command{cmdEdit(), cmdReview(), cmdVet(), cmdGraph()}},
		{"cost", "Cost and logs:", []*cobra.Command{cmdCost(), cmdStats(), cmdPricing(), cmdTrace(), cmdBench()}},
		{"security", "Security:", []*cobra.Command{cmdSecurity(), cmdPolicy(), cmdEgress(), cmdMCP()}},
		{"setup", "Setup:", []*cobra.Command{
			cmdInit(), cmdProbe(), cmdStatus(), cmdModels(), cmdTui(), cmdContext(), cmdIdle(),
			cmdVersion(), cmdUpgrade(),
		}},
	}
	for _, g := range groups {
		root.AddGroup(&cobra.Group{ID: g.id, Title: g.title})
		for _, c := range g.cmds {
			c.GroupID = g.id
			root.AddCommand(c)
		}
	}
	root.SetHelpCommandGroupID("setup")
	root.SetCompletionCommandGroupID("setup")
	root.AddCommand(cmdRlimitExec())
	return root
}

// ── version ───────────────────────────────────────────────────────────────────

// versionText is shared by the `version` subcommand and the root `--version`
// flag, so the two can never drift into reporting differently.
func versionText() string { return build.Text("hydra") }

func cmdVersion() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version, commit, and build info",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Fprint(stdout, versionText())
			// Update notice is printed by main() after Execute returns.
		},
	}
}

// ── upgrade ───────────────────────────────────────────────────────────────────

func cmdUpgrade() *cobra.Command {
	return &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade hyctl to the latest release",
		Long: "Downloads the latest release archive for this platform, checks it " +
			"against the release's checksums.txt (and its build provenance when " +
			"`gh` is installed and signed in), then renames the new binary over " +
			"the old one. Nothing is installed if a check cannot run. This " +
			"process keeps running on the old code; the next invocation uses " +
			"the new one.\n\n" +
			"Skipped for a Homebrew, npm, pip, .deb or .rpm install: overwriting the binary " +
			"there would desync it from the package manager's own bookkeeping. " +
			"It prints that manager's upgrade command instead.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUpgrade(cmd.Context(), stdout)
		},
	}
}

// windowsUpgrade replaces a standalone install there, where a running binary cannot be renamed over.
const windowsUpgrade = "re-run install.ps1"

// executablePath is a var so a test can point runUpgrade at a fake path
// (e.g. one inside a fake Cellar) without depending on where the test binary lives.
var executablePath = os.Executable

// runUpgrade replaces the hyctl next to the running binary, or installs to
// install.sh's default directory when the running path cannot be found.
func runUpgrade(ctx context.Context, w io.Writer) error {
	exe, exeErr := executablePath()
	if exeErr == nil {
		if manager, command := packageManager(exe); manager != "" {
			fmt.Fprintln(w, dimStyle.Render("  hyctl was installed via "+manager+", run: "+command))
			return nil
		}
	}
	if runtime.GOOS == "windows" {
		return errors.New("hyctl upgrade does not run on Windows, " + windowsUpgrade + " or `npm install -g hyctl`")
	}
	dir := update.DefaultBinDir()
	if exeErr == nil {
		dir = filepath.Dir(exe)
	}
	return update.InstallCLI(ctx, filepath.Join(dir, "hyctl"), w)
}

// pipBinary matches where the pip launcher caches the binary:
// $XDG_CACHE_HOME/hyctl/<version>/hyctl (pip/hyctl/__init__.py).
var pipBinary = regexp.MustCompile(`/hyctl/\d+\.\d+\.\d+[^/]*/hyctl(\.exe)?$`)

// upgradeCommand is what upgrades this install: its package manager's own
// command, or for a standalone binary the way it was installed.
func upgradeCommand() string {
	if exe, err := executablePath(); err == nil {
		if manager, command := packageManager(exe); manager != "" {
			return command
		}
	}
	if runtime.GOOS == "windows" {
		return windowsUpgrade
	}
	return "hyctl upgrade"
}

// packageManager names the package manager that owns the binary at exePath
// and the command that upgrades it, or "" for a standalone install. Replacing
// a managed binary would leave the manager's recorded version behind.
func packageManager(exePath string) (manager, command string) {
	real, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		real = exePath
	}
	p := filepath.ToSlash(real)
	switch {
	case strings.Contains(p, "/Cellar/"):
		return "Homebrew", "brew upgrade hyctl"
	case strings.Contains(p, "/node_modules/hyctl/bin/"):
		return "npm", "npm install -g hyctl@latest"
	case pipBinary.MatchString(p):
		return "pip", "pip install -U hyctl"
	case p == "/usr/bin/hyctl":
		pkg := "./hydra_<version>_linux_" + runtime.GOARCH
		return "a .deb or .rpm package", "sudo apt install " + pkg + ".deb or sudo dnf install " + pkg +
			".rpm, with the file from https://github.com/ankit373/hydra/releases/latest"
	}
	return "", ""
}

// ── tui (interactive cockpit) ───────────────────────────────────────────────────

func cmdTui() *cobra.Command {
	var snapshot bool
	var snapView int
	c := &cobra.Command{
		Use:   "tui",
		Short: "Interactive cockpit, chat, route work, and watch spend live",
		RunE: func(cmd *cobra.Command, _ []string) error {
			viewSet := cmd.Flags().Changed("view")
			if viewSet {
				if ok, names := tui.ValidSnapshotView(snapView); !ok {
					return fmt.Errorf("--view %d is out of range: valid values are 0..%d (%s)",
						snapView, len(names)-1, strings.Join(names, ", "))
				}
				if !snapshot {
					return fmt.Errorf("--view applies only with --snapshot")
				}
			}
			if snapshot {
				if viewSet {
					fmt.Fprint(stdout, tui.CockpitSnapshotView(snapView))
				} else {
					fmt.Fprint(stdout, tui.CockpitSnapshot())
				}
				fmt.Fprintln(stdout)
				return nil
			}
			if err := requireTerminal("hyctl tui"); err != nil {
				return err
			}
			// Mouse support is for wheel scrolling; ctrl+s hands the mouse back
			// to the terminal for selecting text.
			defer tui.OwnTerminal()()
			p := tui.NewProgram(tui.NewCockpit())
			_, err := p.Run()
			return err
		},
	}
	c.Flags().BoolVar(&snapshot, "snapshot", false, "Render one static frame and exit (docs/preview)")
	c.Flags().IntVar(&snapView, "view", 0, "With --snapshot: render a single view (0 chat, 1 agents, 2 models, 3 activity, 4 usage, 5 audit)")
	return c
}

// ── init ──────────────────────────────────────────────────────────────────────

func cmdInit() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "First-run wizard: discover Heads and choose your Cortex",
		RunE:  func(cmd *cobra.Command, _ []string) error { return runInit(cmd.Context()) },
	}
}

// requireTerminal refuses to open an interactive UI when there is nothing to
// render it on.
//
// Without this the wizard hangs. On unix Bubble Tea fails opening /dev/tty, so
// the symptom is at least an error; on Windows there is no equivalent failure
// and it blocks reading stdin forever, so `hyctl init` in a Dockerfile, a CI
// job, or any piped invocation wedges the build with no output. Found by the
// Windows leg of the test matrix, which is the only place the difference shows.
//
// stdin *and* stdout: a piped stdin with a terminal stdout still has no way to
// answer a prompt.
func requireTerminal(cmd string) error {
	if isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd()) {
		return nil
	}
	return fmt.Errorf("%s needs an interactive terminal, and this one is not "+
		"attached to a TTY.\n  In a script or container, configure Hydra by "+
		"writing ~/.hydra/config.toml directly, or run this from a real shell", cmd)
}

func runInit(ctx context.Context) error {
	if err := requireTerminal("hyctl init"); err != nil {
		return err
	}
	// Provision the access policy before anything else. Until #722 nothing
	// ever wrote this file, so LoadPolicy returned a default-allow policy on
	// every install and the gate in the dispatch path recorded without ever
	// blocking. Failing to write it is not fatal: init's job is to get the
	// user running, and hyctl security reports the fail-open state loudly.
	if created, err := ledger.EnsurePolicy(ledger.DefaultPolicyPath()); err != nil {
		fmt.Fprintln(stdout, warnStyle.Render("  could not write the access policy: "+err.Error()))
	} else if created {
		fmt.Fprintln(stdout, dimStyle.Render("  Wrote access policy to "+ledger.DefaultPolicyPath()))
	}

	fmt.Fprintln(stdout, dimStyle.Render("  Scanning your machine for AI models..."))
	result := probe.Run(ctx)
	// Best effort, like the policy above: hyctl security says when none is recorded.
	_, _ = security.RecordHeads(result.Heads)
	m, notes := firstRunModel(result)
	for _, n := range notes {
		fmt.Fprintln(stdout, dimStyle.Render("  "+n))
	}
	defer tui.OwnTerminal()()
	_, err := tui.NewProgram(m).Run()
	return err
}

// firstRunModel is the wizard over the heads that can run, or the install guide
// when none can, with one note per reason the ones found cannot (#2372).
func firstRunModel(result *probe.Result) (m tea.Model, notes []string) {
	found := result.Heads
	if result.Heads = result.Runnable(); len(result.Heads) > 0 {
		return tui.NewInitModel(result), nil
	}
	count := map[string]int{}
	var reasons []string
	for _, h := range found {
		why := executor.Unroutable(h)
		if count[why]++; count[why] == 1 {
			reasons = append(reasons, why)
		}
	}
	for _, why := range reasons {
		notes = append(notes, fmt.Sprintf("%d found but cannot run: %s", count[why], why))
	}
	return tui.NewInstallModel(), notes
}

// ── probe ─────────────────────────────────────────────────────────────────────

// probeHeadJSON is probe --json's per-head shape. provider.Head has no json
// tags of its own, it is an internal discovery record, not a wire format,
// so this stays a local, deliberately-chosen subset rather than exposing
// every internal field probe.Run happens to populate.
type probeHeadJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	Source    string `json:"source"`
	CapScore  int    `json:"cap_score"`
	LocalOnly bool   `json:"local_only"`
	IsCortex  bool   `json:"is_cortex"`
	// CapScoreEffective is what the head was ranked on: cap_score updated by
	// this machine's own verified history, and equal to it until there is
	// enough of that history to move it. Commitments is how many judged
	// answers stood behind the update, absent when none did (#815).
	CapScoreEffective int `json:"cap_score_effective"`
	Commitments       int `json:"commitments,omitempty"`
	// Routable is false when discovery found the head but no executor can
	// drive it (e.g. the Ollama binary with its server not running), the
	// same distinction the human table marks with ✗ (#248).
	Routable         bool   `json:"routable"`
	UnroutableReason string `json:"unroutable_reason,omitempty"`
	// What the provider reports about the weights actually loaded, omitted
	// when it reports nothing. Ollama is the only source of these today.
	Quant  string `json:"quant,omitempty"`
	Params string `json:"params,omitempty"`
	// CtxMax is the architectural ceiling, not the window the head runs at:
	// a 40960 model still runs at its server's default. It is what caps a
	// declared window in internal/budget (#764).
	CtxMax int `json:"ctx_max,omitempty"`
}

// routingEvidence says why a head ranks where it does, for --dry-run. Empty
// when nothing measured it, so the declared score beside it stands alone
// rather than being restated as an adjustment that did not happen.
func routingEvidence(r *dispatch.Result, h provider.Head) string {
	sc, ok := r.Scores[h.ID]
	if !ok {
		return ""
	}
	if sc.N == 0 {
		// Nothing was measured, so there is nothing to say about this head in
		// particular. When that is true of every head the requirement line
		// says so once, rather than once per row.
		return ""
	}
	// The in-domain count is what separates "measured here" from "measured
	// somewhere else and borrowed", which is the whole reason to print it.
	line := fmt.Sprintf("  → %d on %d judged, %d in %s", sc.Effective, sc.N, sc.InDomain, r.Domain)
	if sc.Measured() {
		line += fmt.Sprintf(", at least %d at %.0f%%", sc.Lower, rank.ClearLevel*100)
	}
	if r.Requirement > 0 {
		line += fmt.Sprintf(", $%.5f, %s", sc.CostUSD, clearance(sc))
	}
	return dimStyle.Render(line)
}

// clearance separates the two reasons a head is not chosen: it was judged and
// fell short, or it was never judged enough here to be asked. Reporting both
// as a failure would blame a head for evidence nobody collected.
func clearance(sc rank.Score) string {
	switch {
	case sc.Clears:
		return "clears"
	case sc.Measured():
		return fmt.Sprintf("below the bar at %.0f%%", rank.ClearLevel*100)
	}
	return "too little in-domain evidence"
}

// routingRequirement is the bar the cost constraint applied, and is printed
// only when the constraint is what ordered the candidates. A pinned tier is
// still a pinned tier, and prints exactly what it always did.
//
// It also reports whether anything cleared, which is the difference between
// "the cheapest competent head took this" and "the ranking stands because
// nothing here has been measured". Read off the verdicts the ordering
// recorded, not recomputed, so the line cannot contradict the chain below it.
func routingRequirement(r *dispatch.Result) string {
	if r.Requirement <= 0 {
		return ""
	}
	measured := false
	for _, sc := range r.Scores {
		measured = measured || sc.N > 0
		if sc.Clears {
			return dimStyle.Render(fmt.Sprintf(
				"  needs %.1f%% correct in %s; the cheapest head measured that competent runs it ($ per 1.5k tokens)",
				r.Requirement*100, r.Domain))
		}
	}
	if !measured {
		// Nothing has been judged in this domain at all, so the constraint had
		// nothing to decide with and there is no choice to explain. Reporting
		// a bar as unmet would name a comparison that never happened.
		return ""
	}
	return dimStyle.Render(fmt.Sprintf(
		"  needs %.1f%% correct in %s; nothing here is measured that well, so the ranking stands",
		r.Requirement*100, r.Domain))
}

// probeColumn is one column of the probe table. A zero width is the last
// column, which is not padded, so no trailing run of spaces reaches a terminal.
type probeColumn struct {
	head  string
	width int
	cell  func(provider.Head) string
}

// probeColumns decides which columns this head set needs. A column appears
// only when something fills it: Quant is dead space on a machine with no local
// models (#762), and Declared is dead space until a measurement has actually
// moved a head off its catalogue score (#815).
func probeColumns(heads []provider.Head, scores map[string]rank.Score) []probeColumn {
	// A name past the column pushed every later column right. The fixed width
	// had always done that; adding one made it plain, so size the column to
	// the names, capped to stay inside a normal terminal.
	const minHead, maxHead = 30, 44
	headWidth := minHead
	var anyQuant, anyAdjusted bool
	for _, h := range heads {
		anyQuant = anyQuant || h.Meta["model_quant"] != ""
		anyAdjusted = anyAdjusted || scores[h.ID].Adjusted()
		if n := utf8.RuneCountInString(h.Name); n > headWidth {
			headWidth = min(n, maxHead)
		}
	}

	cols := []probeColumn{{"Head", headWidth, func(h provider.Head) string { return h.Name }}}
	if anyQuant {
		cols = append(cols, probeColumn{"Quant", 8, func(h provider.Head) string { return h.Meta["model_quant"] }})
	}
	// Score is what the head was ranked on, so it is the effective one. With
	// no measurement anywhere that is the declared score and the two columns
	// would be identical, which is why the second only appears beside an
	// adjustment.
	cols = append(cols, probeColumn{"Score", 5, func(h provider.Head) string {
		return strconv.Itoa(scores[h.ID].Effective)
	}})
	if anyAdjusted {
		cols = append(cols, probeColumn{"Declared", 12, func(h provider.Head) string {
			sc := scores[h.ID]
			if !sc.Adjusted() {
				return ""
			}
			return fmt.Sprintf("%d (n=%d)", sc.Declared, sc.N)
		}})
	}
	cols = append(cols,
		probeColumn{"Src", 5, func(h provider.Head) string { return h.Source }},
		probeColumn{"Provider", 0, func(h provider.Head) string { return h.Provider }})
	return fitColumns(cols, heads, maxHead)
}

// fitColumns widens each column to the widest thing it has to show, its header
// included, and caps it. The declared widths are minimums: "registry" is eight
// characters in a column declared five, so cells are cut to a width that has
// to fit them rather than to a number written down once.
func fitColumns(cols []probeColumn, heads []provider.Head, cap_ int) []probeColumn {
	for i, c := range cols {
		if c.width == 0 {
			continue // the last column runs to the end of the line
		}
		w := max(c.width, utf8.RuneCountInString(c.head))
		for _, h := range heads {
			w = max(w, utf8.RuneCountInString(c.cell(h)))
		}
		cols[i].width = min(w, cap_)
	}
	return cols
}

// probeRow renders one row, taking each cell from val so the header and the
// body cannot drift apart into two format strings that need keeping in sync.
func probeRow(cols []probeColumn, val func(probeColumn) string) string {
	var b strings.Builder
	for i, c := range cols {
		if i > 0 {
			b.WriteString("  ")
		}
		if c.width == 0 {
			b.WriteString(val(c))
			continue
		}
		// Cut as well as pad. The Head column is already sized to the names and
		// capped, but %-*s only ever pads, so the cap never bit: a llama.cpp
		// head is named after the file it serves, and one long GGUF name pushed
		// every later column right (#913).
		fmt.Fprintf(&b, "%-*s", c.width, truncLabel(val(c), c.width))
	}
	return b.String()
}

func cmdProbe() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "probe",
		Short: "Scan machine for available AI Heads",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !jsonOut {
				fmt.Fprintln(stdout, dimStyle.Render("  Scanning..."))
			}
			result := probe.Run(cmd.Context())
			cortexName := "none"
			if result.Cortex != nil {
				cortexName = result.Cortex.Name
			}
			if jsonOut {
				hs, now := health.Open(health.DefaultPath()), time.Now()
				heads := make([]probeHeadJSON, len(result.Heads))
				for i, h := range result.Heads {
					why := health.Reason(hs, h, now)
					ctxMax, _ := budget.ContextCeiling(h)
					heads[i] = probeHeadJSON{
						ID: h.ID, Name: h.Name, Provider: h.Provider, Source: h.Source,
						CapScore: h.CapScore, LocalOnly: h.LocalOnly,
						IsCortex: result.Cortex != nil && h.ID == result.Cortex.ID,
						Routable: why == "", UnroutableReason: why,
						Quant: h.Meta["model_quant"], Params: h.Meta["model_params"],
						CtxMax:            ctxMax,
						CapScoreEffective: result.Scores[h.ID].Effective,
						Commitments:       result.Scores[h.ID].N,
					}
				}
				warnings := result.Warnings
				if warnings == nil {
					warnings = []string{}
				}
				// A JSON caller cannot derive the catalogue size from the heads,
				// so it would have no way to tell an allowlist of 12 from all
				// there is (#752).
				enabled, catalogue := openRouterCounts()
				return json.NewEncoder(os.Stdout).Encode(map[string]any{
					"cortex": cortexName, "heads": heads, "warnings": warnings,
					"openrouter": map[string]int{"enabled": enabled, "catalogue": catalogue},
				})
			}
			fmt.Fprintln(stdout, tui.Splash(cortexName))
			// A provider that failed outright (e.g. a corrupted models.json
			// overlay) doesn't even reach the unroutable-head accounting below,
			// its heads never existed here, so without this it degrades to a
			// silently smaller head list, contradicting probe's own "marks
			// unroutable heads with the reason" promise (#248).
			for _, w := range result.Warnings {
				fmt.Fprintf(stdout, "  %s %s\n", warnStyle.Render("⚠"), dimStyle.Render(w))
			}
			if len(result.Heads) == 0 {
				fmt.Fprintln(stdout, "  No models found.")
				return nil
			}
			cols := probeColumns(result.Heads, result.Scores)
			header := "  " + probeRow(cols, func(c probeColumn) string { return c.head })
			rowOf := func(h provider.Head) string {
				return probeRow(cols, func(c probeColumn) string { return c.cell(h) })
			}
			fmt.Fprintln(stdout, header)
			// Derived, not a second constant to keep in sync with the widths.
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", len(strings.TrimSpace(header))))
			// Discovery finding a head is not the same as Hydra being able to
			// drive it. Listing both identically is what let `probe` advertise
			// the Ollama binary that `dispatch --local` then refused (#248), so
			// unroutable heads are marked and carry their reason.
			var unroutable int
			hs, now := health.Open(health.DefaultPath()), time.Now()
			for _, h := range result.Heads {
				marker := "  "
				if result.Cortex != nil && h.ID == result.Cortex.ID {
					marker = cortexStyle.Render("→ ")
				}
				why := health.Reason(hs, h, now)
				if why != "" {
					marker = warnStyle.Render("✗ ")
					unroutable++
				}
				row := rowOf(h)
				if why == "" {
					fmt.Fprintf(stdout, "%s%s\n", marker, row)
					continue
				}
				fmt.Fprintf(stdout, "%s%s\n", marker, dimStyle.Render(row))
				fmt.Fprintf(stdout, "    %s\n", dimStyle.Render("↳ "+why))
			}
			if unroutable > 0 {
				fmt.Fprintf(stdout, "\n  %s\n", dimStyle.Render(fmt.Sprintf(
					"✗ = discovered but not routable (%d of %d), dispatch will skip these.",
					unroutable, len(result.Heads))))
			}
			if enabled, catalogue := openRouterCounts(); enabled > 0 {
				fmt.Fprintf(stdout, "\n  %s\n", dimStyle.Render(
					openRouterNote(enabled, catalogue, config.Path())))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

// ── status ────────────────────────────────────────────────────────────────────

func cmdStatus() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show current Cortex, Head configuration, and budget utilisation",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "  %s  %s\n",
				dimStyle.Render("Cortex :"),
				cortexStyle.Render(cfg.Cortex),
			)
			fmt.Fprintf(stdout, "  %s  %s\n",
				dimStyle.Render("Skills :"),
				strings.Join(cfg.Skills, ", "),
			)
			if len(cfg.Policies) > 0 {
				for name, p := range cfg.Policies {
					fmt.Fprintf(stdout, "  %s  %s → %s\n",
						dimStyle.Render("Policy :"),
						name, p.Action,
					)
				}
			}
			// Discovery, not cfg.Tiers: that is a snapshot `hyctl init` wrote
			// once, and it advertised three heads that could not serve (#714).
			// Measured at 10-40ms, so there is nothing to save by trusting it.
			result := probe.Run(cmd.Context())
			hs, now := health.Open(health.DefaultPath()), time.Now()
			reason := func(h provider.Head) string { return health.Reason(hs, h, now) }

			fmt.Fprintln(stdout)
			for _, w := range result.Warnings {
				fmt.Fprintf(stdout, "  %s %s\n", warnStyle.Render("⚠"), dimStyle.Render(w))
			}
			fmt.Fprint(stdout, headTiers(result.Heads, reason))
			fmt.Fprintln(stdout)

			// Budget section, read from state.json (written by dispatcher).
			names := make(map[string]string, len(result.Heads))
			for _, h := range result.Heads {
				names[h.ID] = h.Name
			}
			printBudgetStatus(names)
			return nil
		},
	}
}

// names maps a head ID to its display name; a nil map leaves every row on its ID.
func printBudgetStatus(names map[string]string) {
	statePath := filepath.Join(config.Dir(), "logs", "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return
	}
	state := budget.ParseState(raw)

	// The session quota with its rate-aware mode, labelled as it always was: a
	// fast burn escalates above the static level band before it crosses a line.
	for _, q := range state.Quotas {
		pct, eff := q.Pct(), q.Mode()
		if pct <= 0 {
			continue
		}
		line := fmt.Sprintf("  %s  %s %3d%%  %s",
			dimStyle.Render("Claude  :"),
			budgetBar(pct), pct, budgetModeStyle(eff.String()).Render(eff.String()),
		)
		if eff > budget.ModeFor(pct) {
			burnRate, risk := q.Burn()
			line += "  " + dimStyle.Render(fmt.Sprintf("↑ burning +%.0f%%/step, %.0f%% risk of 80%%",
				burnRate, risk*100))
		}
		fmt.Fprintln(stdout, line)
	}

	models := state.Budget()
	if len(models) == 0 {
		return
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	fmt.Fprintf(stdout, "  %-20s  %6s  %8s  %s\n", "Model", "  Used", " Window", "Mode")
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	// Sorted on the label, because ranging the map reordered the table on every
	// invocation, and ordering by an ID the table does not show reads as random.
	type row struct {
		label string
		id    string
	}
	rows := make([]row, 0, len(models))
	for id := range models {
		// Discovery's display name where it has one, so this table names a head
		// the way `probe` and the tier table above do (#714).
		label := id
		if n := names[id]; n != "" {
			label = n
		}
		rows = append(rows, row{label: label, id: id})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].label != rows[j].label {
			return rows[i].label < rows[j].label
		}
		return rows[i].id < rows[j].id
	})
	for _, r := range rows {
		snap := models[r.id]
		pct := int(toFloat(snap["pct"]))
		used := int(toFloat(snap["used"]))
		window := int(toFloat(snap["window"]))
		mode, _ := snap["mode"].(string)
		bar := budgetBar(pct)
		fmt.Fprintf(stdout, "  %-20s  %s %3d%%  %-8s  %s\n",
			truncLabel(r.label, 20),
			bar, pct,
			tokenLabel(used, window),
			budgetModeStyle(mode).Render(mode),
		)
	}
	fmt.Fprintln(stdout)
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	}
	return 0
}

func budgetBar(pct int) string {
	const width = 10
	filled := pct * width / 100
	if filled > width {
		filled = width
	}
	// state.json is written by another process, and by hand, per the
	// orchestrator protocol's `jq '.claude_pct = 52'`. A negative value there
	// reached strings.Repeat with a negative count, which panics: `hyctl status`
	// crashed on a malformed field it only meant to display.
	if filled < 0 {
		filled = 0
	}
	bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
	return budgetModeStyle(budget.ModeFor(pct).String()).Render(bar)
}

// tokenLabel formats used/window as a human-readable string without integer truncation.
func tokenLabel(used, window int) string {
	f := func(n int) string {
		if n >= 1_000_000 {
			return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
		}
		if n >= 1_000 {
			return fmt.Sprintf("%dk", n/1000)
		}
		return fmt.Sprintf("%d", n)
	}
	return fmt.Sprintf("%s/%s", f(used), f(window))
}

func budgetModeStyle(mode string) lipgloss.Style {
	switch mode {
	case "emergency":
		return lipgloss.NewStyle().Foreground(lipgloss.Color("196")).Bold(true)
	case "critical":
		return lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	case "warning":
		return lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	case "caution":
		return lipgloss.NewStyle().Foreground(lipgloss.Color("226"))
	case "compact":
		return lipgloss.NewStyle().Foreground(lipgloss.Color("250"))
	default:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("82"))
	}
}

func truncLabel(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// ── dispatch ──────────────────────────────────────────────────────────────────

// costCeiling picks the denial-of-wallet ceiling from a decided policy and
// names its source. An explicit --max-cost wins, including --max-cost 0, which
// lifts a policy ceiling for one run: hence flagSet rather than a zero check (#838).
func costCeiling(fp policy.FilePolicy, flagSet bool, flagVal float64) (float64, string) {
	if flagSet {
		return flagVal, "--max-cost"
	}
	return fp.MaxCostUSD, "policy.yaml max_cost_usd"
}

func cmdDispatch() *cobra.Command {
	var (
		tier        string
		localOnly   bool
		dryRun      bool
		system      string
		handoffFile string
		enumKey     string
		maxCost     float64
		maxUSD      float64
		noStream    bool
		redact      string
		// swarm flags
		doSwarm       bool
		swarmMode     string
		swarmHeads    string
		swarmMaxHeads int
		swarmMaxCost  float64
		swarmRetries  int
		swarmJudge    string
		// trust / SPRT flags
		confidence   float64
		domain       string
		kind         string
		recipeSkips  []recipe.Skip
		file         string
		graphPath    string
		irreversible bool
		production   bool
		verifyRun    bool
		checks       []string
		schemaPath   string
		maxFields    int
		maxEsc       int
		certify      float64
		certifyN     int
		requirePass  bool
		sourceOnly   bool
		sourceFiles  []string
		jsonOut      bool
	)

	cmd := &cobra.Command{
		Use:   "dispatch <prompt>",
		Short: "Route a prompt to the best available Head",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			if jsonOut && dryRun {
				return errors.New("--json reports an answer, and --dry-run asks no model for one")
			}
			// Piped, stdout holds the answer alone (#2373). A dry run's plan is
			// what was asked for, so it stays on stdout.
			alone := jsonOut || (!dryRun && !stdoutIsTerminal())
			rep := &dispatchReport{Verdict: verdictNotChecked}
			if alone {
				to := answerOut
				if jsonOut {
					to = io.Discard
				}
				restore := answerAlone(to)
				defer func() {
					restore()
					if jsonOut {
						err = rep.finish(err)
					}
				}()
			}
			// An unrecognized --enum must fail here, before anything routes: its
			// zero value is byte-identical to "no enum given" everywhere else in
			// this function, so a typo silently routed to the single strongest
			// (most expensive) head instead of being reported (#501).
			if err := knownEnum(enumKey); err != nil {
				return err
			}
			// Checked here for the same reason: a bad --kind must fail before routing.
			if cmd.Flags().Changed("kind") {
				if cmd.Flags().Changed("domain") {
					return errors.New("--kind and --domain both name the routing cell; give one")
				}
				k, err := trust.ParseKind(kind)
				if err != nil {
					return err
				}
				domain = k
				// Loaded here so a bad recipes.yaml fails before routing, with its line.
				book, err := recipe.Load(config.ScriptHome())
				if err != nil {
					return err
				}
				_, recipeSkips = book.MenuFor(k, checks)
			}
			// A dispatch writes nothing to disk, so the workspace verifier it
			// used to run judged the working tree and never saw the answer: the
			// candidate reached it through neither argv nor the filesystem.
			// Training calibration and scoring the span on that verdict was
			// confident false evidence about the heads that answered (#982).
			// Refused here, before anything routes, so nobody pays for a run
			// whose verdict would mean nothing.
			if verifyRun {
				return errors.New("--verify cannot judge a dispatch: the answer is never written to " +
					"disk, so the verifier checks the repository as it already was.\n" +
					"  To check the answer itself: `hyctl dispatch --check <check>`, one of " +
					strings.Join(namedchecks.Specs, ", ") + ".\n" +
					"  To verify an answer, apply it: " +
					"`hyctl edit --file <path> --enum <enum> --prompt \"<instruction>\"` " +
					"validates the file it just wrote.\n" +
					"  To verify one you have applied yourself: " +
					"`hyctl oracle verify --candidate <file> -- <command>`")
			}
			prompt, err := fenceSources(strings.Join(args, " "), sourceFiles)
			if err != nil {
				return err
			}
			provenance, secretFile, err := sourceParts(sourceFiles)
			if err != nil {
				return err
			}
			// Set here rather than left to the egress gate, which --swarm and a
			// confidence run do not declare their files to.
			if secretFile != "" && !localOnly {
				localOnly = true
				fmt.Fprintf(stdout, "  %s\n", warnStyle.Render("--source-file: "+secretFile+" is a secret file, so only local models are asked"))
			}
			if sourceOnly {
				if prompt, err = sourceOnlyPrompt(prompt); err != nil {
					return err
				}
			}
			answerChecks, gen, err := parseChecks(checks, prompt)
			if err != nil {
				return err
			}
			if requirePass && ((len(checks) == 0 && !sourceOnly) || dryRun) {
				return errors.New("--require-pass needs a --check or --source-only, and an answer to check, so not --dry-run")
			}
			if schemaPath != "" {
				if err := gen.useSchema(schemaPath); err != nil {
					return err
				}
			}
			if maxFields < 1 {
				return fmt.Errorf("--max-fields must be 1 or more, got %d", maxFields)
			}
			// A schema wider than --max-fields is asked for a chunk at a time and merged (#1869).
			chunks := gen.chunks(maxFields)
			if maxEsc < 0 {
				return fmt.Errorf("--max-escalations must be 0 or more, got %d", maxEsc)
			}
			ctx := cmd.Context()

			// One invocation is one run with one logical task, whichever path
			// below handles it, so a swarm's attempts and the dispatch that
			// drove them share an identity in the logs (#181).
			//
			// Resolve rather than mint: runid ranks explicit > env > generated,
			// so calling New() here and passing the result as the explicit value
			// silently outranked HYDRA_RUN_ID and made it dead at the only entry
			// point that matters (#204).
			runID, taskID := runid.ResolveRun(""), runid.ResolveTask("")
			rep.RunID = runID

			// Mark the run live for its whole duration. Without this
			// runlog.LiveRuns() is always empty and nothing, cockpit or desktop
			// Fleet: can distinguish a running agent from a finished one.
			//
			// --dry-run executes nothing in every mode it combines with (plain,
			// --swarm, --confidence): no head is chosen, no output produced.
			// Logging one anyway leaves a permanent, contentless Fleet card
			// behind on every preview, 0ms elapsed, $0.00, no agents, nothing
			// to say why, indistinguishable from a broken reconstruction (#379).
			if !dryRun {
				hb := runlog.StartHeartbeat(ctx, runID, runlog.HeartbeatInterval)
				defer hb.Stop()

				runlog.DeclareRun(runID, taskID, prompt)
				defer runlog.FinishRun(runID, taskID)
			}

			// editor and review record outcomes under the target file's own
			// domain, so a --file run has to look up that same cell rather than
			// "default", which nothing fills (#785). An explicit --domain always
			// wins; this only supplies the one the writers would have used.
			if file != "" && !cmd.Flags().Changed("domain") && !cmd.Flags().Changed("kind") {
				if d := trust.DomainForFile(file); d != trust.DefaultDomain {
					domain = d
				}
			}

			d, err := dispatch.New(ctx)
			if err != nil {
				return err
			}
			defer d.Close()

			var headIDs []string
			if swarmHeads != "" {
				for _, id := range strings.Split(swarmHeads, ",") {
					if id = strings.TrimSpace(id); id != "" {
						headIDs = append(headIDs, id)
					}
				}
			}

			// ── SPRT confidence mode ──────────────────────────────────────
			// Triggered by --confidence, or by any real risk signal (--file's
			// blast radius, --irreversible, --production, or PII auto-detected
			// in the prompt). Risk raises the bar but never lowers a target the
			// user explicitly asked for.
			//
			// Validate the raw flag the moment it was set, before --file's
			// derived target (always in [0.5, maxConfidence]) can override an
			// invalid explicit value and mask it. `> 0` alone let NaN/negative
			// values slip through in both dry-run and real execution, since NaN
			// compares false against every bound (#501); a confidence of exactly
			// 0 is otherwise indistinguishable from the flag never being passed
			// at all, so it is only rejected when the user actually typed it.
			if cmd.Flags().Changed("confidence") &&
				(math.IsNaN(confidence) || confidence <= 0 || confidence >= 1) {
				return fmt.Errorf("--confidence must be in (0,1), got %v", confidence)
			}
			if cmd.Flags().Changed("certify") && certify != 0 && !(certify > 0 && certify < 0.5) {
				return fmt.Errorf("--certify must be 0 (off) or in (0, 0.5), got %v", certify)
			}
			if certifyN < 1 {
				return fmt.Errorf("--certify-candidates must be at least 1, got %d", certifyN)
			}
			if certify > 0 && (cmd.Flags().Changed("confidence") || doSwarm) {
				return errors.New("--certify judges one answer by its checks; it does not combine with --confidence or --swarm")
			}
			// Classified once, here, the only place a plain, swarm, or SPRT
			// dispatch first needs it, and threaded through so nothing downstream
			// re-runs DetectPII/InjectionMarker on the same prompt (#522).
			promptClass := policy.Classify(prompt)
			touchesPII := promptClass.PII
			if redact != "" && redact != "on" && redact != "names" {
				return fmt.Errorf("--redact takes on or names, not %q", redact)
			}
			if redact == "" && d.PIIRedact() && touchesPII {
				redact = "on"
			}
			// The code graph is loaded once and read twice: the rules want the
			// dependent count, a measurement, and the defect model wants its
			// own derived radius. Two loads of the same file would be a second
			// read of something this one already produced.
			var g *graph.Graph
			var blastRadius *int
			if file != "" {
				var err error
				if g, err = graph.Load(graphPath); err != nil {
					return err
				}
				// Absent rather than zero when the graph does not know the
				// file: zero dependents is a real reading and a rule comparing
				// against it must not match on ignorance.
				if g.Knows(file) {
					n := g.DependentCountForFile(file)
					blastRadius = &n
				}
			}

			// Evaluated once for this dispatch, whichever of the plain, swarm
			// and SPRT paths runs, and handed to Dispatch so no candidate
			// re-derives it. No head is pinned here, so the per-head signals
			// read absent.
			ruleDecision := d.Decide(ctx, prompt, domain, blastRadius, nil, "")
			if ruleDecision.Action.Type == signals.ActionBlock {
				return &dispatch.ErrBlocked{Rule: ruleDecision.Rule, Reason: ruleDecision.Action.Reason}
			}
			// Before the dry-run branches below, all of which return: a rule
			// that changed this dispatch has to be visible on every path, not
			// only the plain one.
			printRuleDecision(stdout, ruleDecision, dryRun)

			// Redacted PII never reaches a hosted head, so it alone does not demand an ensemble.
			var defectBar float64
			if file != "" || irreversible || production || (touchesPII && redact == "") {
				radius := 1.0
				if file != "" {
					radius = g.BlastRadiusForFile(file)
					// --file exists to RAISE the bar for risky files. With no graph
					// it silently never raises, while printing a line that reads
					// exactly like blast-radius-aware routing happened (#251). The
					// bar itself is unchanged, only the claim about it.
					if g.Empty() {
						fmt.Fprintf(stdout, "  %s\n", warnStyle.Render(
							"graph: no graph at "+graphPath+", radius 1.00 is a default, not a measurement"))
					} else if !g.Knows(file) {
						fmt.Fprintf(stdout, "  %s\n", warnStyle.Render(
							"graph: "+file+" is not in the graph, radius 1.00 is a default, not a measurement"))
					}
				}
				task := trust.Task{
					Domain:       domain,
					BlastRadius:  radius,
					Irreversible: irreversible,
					TouchesPII:   touchesPII,
					Production:   production,
				}
				derived := trust.NewDefectModel().RequiredConfidence(task)
				fmt.Fprintf(stdout, "  %s blast=%.2f irreversible=%v pii=%v prod=%v → demands confidence ≥ %.1f%%\n",
					dimStyle.Render("defect:"), task.BlastRadius, irreversible, touchesPII, production, derived*100)
				defectBar = derived
			}
			// require_confidence and pii local-only are applied here because the
			// SPRT and swarm paths below skip d.Dispatch, which would apply them (#500).
			effectiveConf, ensembleLocal := d.EnsembleTarget(ruleDecision, confidence, defectBar, promptClass)
			localOnly = localOnly || ensembleLocal
			// An enum is a routing instruction, not just a cost label: resolve
			// it to a tier when no explicit --tier was given (#165).
			tierHint := tier
			if tierHint == "" && enumKey != "" {
				tierHint = dispatch.EnumToTier(enumKey)
			}
			// One policy decision for whichever path below runs. A named tier
			// resolves to its number, so an enum_tier rule matches either spelling.
			enumTier, _ := dispatch.ResolveTier(tierHint)
			fp, err := policy.ForFile(config.ScriptHome(), policy.Spec{
				File:         file,
				Prompt:       prompt,
				PromptLength: len(prompt),
				EnumTier:     enumTier,
				TaskType:     trust.KindLabel(domain),
			})
			if err != nil {
				return err
			}
			// An explicit --certify, 0 included, wins over the policy for this kind of work.
			certifyFrom := ""
			switch {
			case cmd.Flags().Changed("certify"):
				if certify > 0 {
					certifyFrom = "--certify"
				}
			case fp.CertifyAlpha != 0:
				certify, certifyFrom = fp.CertifyAlpha, "policy.yaml certify_alpha"
				if !(certify > 0 && certify < 0.5) {
					return fmt.Errorf("%s must be in (0, 0.5), got %v", certifyFrom, certify)
				}
				if cmd.Flags().Changed("confidence") || doSwarm {
					return fmt.Errorf("%s certifies %s work; it does not combine with --confidence or --swarm "+
						"(--certify 0 turns it off)", certifyFrom, trust.KindLabel(domain))
				}
			}

			// The flag also reruns locally when a placeholder hid what was needed, which only
			// a single dispatch does. Under the pii policy an ensemble does redact.
			if redact != "" && (effectiveConf > 0 || doSwarm) {
				return errors.New("--redact runs a single dispatch; it does not combine " +
					"with --swarm or a confidence run (--confidence, --file, --irreversible, --production)")
			}
			if certify > 0 && effectiveConf > 0 {
				return errors.New(certifyFrom + " judges one answer by its checks; this request needs a confidence run " +
					"(--file, --irreversible, --production, or PII in the prompt)")
			}
			// A check judges one answer and scores its span; an ensemble has neither yet.
			if (len(checks) > 0 || sourceOnly) && (effectiveConf > 0 || doSwarm) {
				return errors.New("--check and --source-only judge a single dispatch's answer; it does not combine " +
					"with --swarm or a confidence run (--confidence, --file, --irreversible, --production, or PII in the prompt)")
			}
			// --dry-run must mean "spend nothing" in every mode. It was read only
			// by the single-dispatch path far below, which neither ensemble
			// branch reaches, so `--dry-run --confidence 0.95` fired a paid
			// ensemble and printed no plan at all (#167).
			if dryRun && (effectiveConf > 0 || doSwarm) {
				mode := swarm.SwarmMode(swarmMode)
				if mode == "" {
					mode = swarm.ModeBest
				}
				sw := swarm.New(d, d.Heads(), d)
				// Every field a real Run()/RunSPRT() call reads must appear here too,
				// or --dry-run previews something other than what execution does
				// (#167, #501, #530), this literal backs both the --swarm and the
				// --confidence dry-run preview.
				planOpts := swarm.Options{
					Mode:          mode,
					TierHint:      tier,
					Enum:          enumKey,
					HeadIDs:       headIDs,
					MaxHeads:      swarmMaxHeads,
					MaxEstCostUSD: swarmMaxCost,
					Retries:       swarmRetries,
					LocalOnly:     localOnly,
					System:        system,
					PromptCache:   fp.PromptCache,
					HandoffFile:   handoffFile,
					JudgeTierHint: swarmJudge,
					Confidence:    effectiveConf,
					Domain:        domain,
				}
				heads, estUSD, err := sw.Plan(prompt, planOpts)
				if err != nil {
					return err
				}
				printEnsemblePlan(heads, estUSD, effectiveConf, mode, swarmMaxCost)
				return nil
			}

			if effectiveConf > 0 {
				sw := swarm.New(d, d.Heads(), d)
				panel := newEnsemblePanelIf(!noStream && !jsonOut,
					fmt.Sprintf("ensemble · target %.1f%% confidence", effectiveConf*100))
				res, err := sw.RunSPRT(ctx, prompt, swarm.Options{
					TierHint:      tier,
					Enum:          enumKey,
					HeadIDs:       headIDs,
					MaxHeads:      swarmMaxHeads,
					MaxEstCostUSD: swarmMaxCost,
					Retries:       swarmRetries,
					LocalOnly:     localOnly,
					System:        system,
					PromptCache:   fp.PromptCache,
					HandoffFile:   handoffFile,
					// JudgeTierHint is not a no-op here: RunSPRT's behavioral
					// equivalence judge (judgeEquivalence) dispatches through it to
					// decide whether two candidate answers agree. It just isn't a
					// ModeBest-style answer-picker, so it is wired in and validated
					// like every other tier hint rather than rejected as
					// inapplicable (#530).
					JudgeTierHint:  swarmJudge,
					Confidence:     effectiveConf,
					Domain:         domain,
					RunID:          runID,
					TaskID:         taskID,
					Classification: &promptClass,
					OnProgress:     panel.handler(),
				})
				panel.Stop()
				if err != nil {
					if errors.Is(err, trust.ErrNoEvidence) {
						var noEv *trust.NoEvidenceError
						var heads []string
						if errors.As(err, &noEv) {
							heads = noEv.Sources
						}
						return noEvidenceError(domain, heads)
					}
					return err
				}
				printSPRTResult(res)
				rep.sprt(res)
				logTrustRun(res, prompt, domain)
				writeFanoutHandoff("hydra-ensemble", "SPRT ensemble", prompt,
					res.Trust.Candidate, file, res.Attempts)
				return nil
			}

			// ── swarm mode ────────────────────────────────────────────────
			if doSwarm {
				mode := swarm.SwarmMode(swarmMode)
				if mode == "" {
					mode = swarm.ModeBest
				}
				sw := swarm.New(d, d.Heads(), d)
				panel := newEnsemblePanelIf(!noStream && !jsonOut, "swarm · "+string(mode))
				result, err := sw.Run(ctx, prompt, swarm.Options{
					Mode:           mode,
					TierHint:       tier,
					Enum:           enumKey,
					HeadIDs:        headIDs,
					MaxHeads:       swarmMaxHeads,
					MaxEstCostUSD:  swarmMaxCost,
					Retries:        swarmRetries,
					LocalOnly:      localOnly,
					System:         system,
					PromptCache:    fp.PromptCache,
					HandoffFile:    handoffFile,
					JudgeTierHint:  swarmJudge,
					RunID:          runID,
					TaskID:         taskID,
					Classification: &promptClass,
					OnProgress:     panel.handler(),
				})
				panel.Stop()
				if err != nil {
					return err
				}
				printSwarmResult(result)
				rep.swarm(result)
				var winner string
				if result.Winner != nil {
					winner = result.Winner.Output
				}
				writeFanoutHandoff("hydra-swarm", "swarm · "+string(mode), prompt,
					winner, file, result.Attempts)
				return nil
			}

			// ── normal single dispatch ─────────────────────────────────────
			// policy.yaml's max_cost_usd reached hyctl edit and hyctl parallel
			// and never the command that spends the money. An explicit
			// --max-cost still wins, including --max-cost 0 to lift a ceiling
			// the policy set, which is why this asks Changed rather than
			// reading the zero (#838).
			ceiling, ceilingFrom := costCeiling(fp, cmd.Flags().Changed("max-cost"), maxCost)
			rcp := recipe.Default(checks)
			rcp.MaxUSD = maxUSD
			opts := dispatch.Options{
				Recipe:         &rcp,
				RecipeSkips:    recipeSkips,
				TierHint:       tierHint,
				LocalOnly:      localOnly,
				DryRun:         dryRun,
				System:         system,
				HandoffFile:    handoffFile,
				Enum:           enumKey,
				RunID:          runID,
				TaskID:         taskID,
				MaxCostUSD:     ceiling,
				MaxCostSource:  ceilingFrom,
				PromptCache:    fp.PromptCache,
				Classification: &promptClass,
				// The same key --confidence reads. A plain dispatch now routes
				// on it too, so the domain a session fills is the domain its
				// next dispatch is ranked for (#885).
				Domain:       domain,
				Decision:     &ruleDecision,
				Redact:       redact != "",
				RedactNames:  redact == "names",
				CertifyAlpha: certify,
				Provenance:   provenance,
				CertifyFrom:  certifyFrom,
			}

			// Streamed on a terminal only. A pipe gets the answer in one block,
			// once it is known. --dry-run runs no head at all.
			// Every --check judges inside dispatch, so a failed one can ask a stronger head.
			if !cmd.Flags().Changed("max-escalations") {
				maxEsc = policy.Escalations(fp)
			}
			if certify > 0 {
				maxEsc = 0 // the certify walk, not a failed check, decides who is asked next
			}
			if sourceOnly {
				claims, err := sourceOnlyChecks(ctx, d, prompt, domain, runID, localOnly)
				if err != nil {
					return err
				}
				answerChecks = append(answerChecks, claims...)
				gen.skip = "claims"
			}
			esc := checkRule(&opts, answerChecks, maxEsc)
			chunked := len(chunks) > 1 && !dryRun
			var walk *certifyWalk
			if certify > 0 {
				if chunked {
					return errors.New(certifyFrom + " judges whole answers; it does not combine with a schema asked for in chunks")
				}
				if walk, err = newCertifyWalk(certify, certifyN, answerChecks, esc, domain); err != nil {
					return err
				}
				if len(answerChecks) > 0 {
					// Each candidate answers the same prompt on its own, or agreement means nothing.
					opts.Escalate, opts.Retry, opts.NoCache = walk.Judge, nil, true
				}
			}
			if chunked {
				// No chunk is a whole answer, so the checks judge the merged object once, with no rerun.
				opts.Escalate, opts.Retry = nil, nil
			}

			var sr *streamRenderer
			// A streamed answer cannot be taken back once a check rejects it.
			// Nor can a redacted one, whose placeholders are restored only at the end.
			streamable := opts.Retry == nil && !sourceOnly && redact == ""
			if !dryRun && !noStream && streamable && !chunked && !alone {
				w, h := terminalSize()
				sr = newStreamRenderer(stdout, runID, w, h, d.CapturesPayloads())
				opts.OnStream = sr.Handle
			}

			var result *dispatch.Result
			if chunked {
				var problems []string
				result, problems, err = chunkedDispatch(ctx, d.Dispatch, prompt, opts, chunks)
				if err == nil {
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf("--schema: %d fields in %d chunks, each on %s", len(gen.schema), len(chunks), result.Head.ID)))
				}
				for _, p := range problems {
					fmt.Fprintf(stdout, "  %s\n", warnStyle.Render("--schema: "+p))
				}
			} else {
				result, err = d.Dispatch(ctx, prompt, opts)
			}
			// A parked task is not a failure, but it is not success either:
			// nothing ran. Print what is being asked and how to answer, then
			// exit non-zero so a script cannot mistake it for completed work.
			// The question is not repeated in the returned error.
			var parked *dispatch.ParkedError
			if errors.As(err, &parked) {
				fmt.Fprintln(stdout)
				fmt.Fprintf(stdout, "  %s %s\n", warnStyle.Render("⏸ waiting on you"), dimStyle.Render(parked.Head))
				fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 56)))
				fmt.Fprintf(stdout, "\n  %s\n\n", parked.Question)
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("answer:  hyctl ask answer "+parked.TaskID+" \"...\""))
				fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render("refuse:  hyctl ask decline "+parked.TaskID))
				return fmt.Errorf("task %s is waiting on an answer", parked.TaskID)
			}
			if err != nil {
				return err
			}

			if dryRun {
				why := func(h provider.Head) string { return routingEvidence(result, h) }
				if result.Cache != nil {
					fmt.Fprintf(stdout, "  %s %s\n", cortexStyle.Render("would come from cache:"),
						dimStyle.Render(cacheLabel(result.Cache)))
				}
				if req := routingRequirement(result); req != "" {
					fmt.Fprintln(stdout, req)
				}
				fmt.Fprintf(stdout, "  %s  %s  (score %d, %s)%s\n",
					cortexStyle.Render("Primary  →"),
					result.Head.Name, result.Head.CapScore, result.Head.Source, why(result.Head))
				if len(result.Fallbacks) > 0 {
					fmt.Fprintln(stdout, dimStyle.Render("  Fallback chain:"))
					for i, f := range result.Fallbacks {
						line := fmt.Sprintf("    %d. %-28s score %d  %s%s", i+1, f.Name, f.CapScore, f.Source, why(f))
						fmt.Fprintln(stdout, dimStyle.Render(line))
					}
				}
				return nil
			}

			rep.single(result)
			// The answer is already on screen, delta by delta, so reprinting
			// Output would show it twice. Only the numbers are still missing,
			// since they do not exist until the call returns.
			// Every way the answer reaches the screen ends here, so a check runs on all of them.
			runGen := func(v *verified) {
				genKind := ""
				switch {
				case cmd.Flags().Changed("kind"):
					genKind = domain
				case schemaPath != "":
					genKind = "extraction" // a schema says what kind of work this is
				}
				genRun{want: gen, d: d, kind: genKind, runID: runID, maxUSD: maxUSD, localOnly: localOnly}.run(ctx, result, prompt, v)
			}
			// settle prints why the answer is not passed, and with --require-pass exits on it.
			settle := func(v *verified) error {
				rep.checked(v, esc)
				v.report()
				if requirePass && v.status() != 0 {
					return v.status()
				}
				return nil
			}
			certified := func() {
				if certify > 0 {
					ok := walk.finish(result, runID, taskID).Certified()
					rep.Certified = &ok
				}
			}
			finish := func() error {
				printOutputWarning(result.OutputProvenance)
				var v verified
				runChecks(ctx, answerChecks, esc, result, prompt, enumKey, domain, runID, &v)
				certified()
				runGen(&v)
				return settle(&v)
			}
			// Judged before anything is printed, so an answer the documents do not back is never shown.
			if sourceOnly {
				printOutputWarning(result.OutputProvenance)
				var v verified
				runChecks(ctx, answerChecks, esc, result, prompt, enumKey, domain, runID, &v)
				certified()
				if reply, err := refuseUncovered(answerChecks, esc); err != nil {
					rep.checked(&v, esc)
					rep.Answer = reply
					return err
				}
				fmt.Fprintln(stdout)
				fmt.Fprintln(answerOut, result.Output)
				fmt.Fprintln(stdout)
				runGen(&v)
				return settle(&v)
			}
			if sr != nil && sr.Streamed() {
				sr.Finish(result.InputTokens, result.OutputTokens, result.Duration, result.TTFT)
				printDriftNotice(result, domain)
				return finish()
			}
			if sr != nil {
				sr.Stop()
			}

			// A cached answer has no tokens and no duration to report, and
			// printing the usual line would claim a head just ran.
			if result.Cache != nil {
				printCacheHit(result)
				return finish()
			}

			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "  %s %s  %s  %dms\n",
				cortexStyle.Render("▶"),
				dimStyle.Render(result.Head.Name),
				dimStyle.Render(fmt.Sprintf("(%d→%d tokens)", result.InputTokens, result.OutputTokens)),
				result.Duration.Milliseconds(),
			)
			printDriftNotice(result, domain)
			fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 56)))
			fmt.Fprintln(stdout)
			fmt.Fprintln(answerOut, result.Output)
			fmt.Fprintln(stdout)
			printRedaction(result)
			return finish()
		},
	}

	// Read off routing.yaml rather than restated, so the help cannot advertise
	// a name that does not resolve. It listed "local" while `--tier local`
	// errored, and both lists were maintained by hand (#782).
	cmd.Flags().StringVarP(&tier, "tier", "t", "", "target tier: 1-10, or a name ("+strings.Join(dispatch.TierNames(), "/")+")")
	cmd.Flags().BoolVarP(&localOnly, "local", "l", false, "force local heads only")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show selected head without executing")
	cmd.Flags().StringVarP(&system, "system", "s", "", "system prompt")
	cmd.Flags().StringVar(&handoffFile, "handoff", "", "path to handoff JSON (prepends structured context to prompt)")
	cmd.Flags().StringVar(&handoffFile, "a2a", "", "")
	_ = cmd.Flags().MarkDeprecated("a2a", "use --handoff")
	cmd.Flags().StringVar(&enumKey, "enum", "", "routing enum key, e.g. SIMPLE, selects the tier when --tier is unset")
	cmd.Flags().Float64Var(&maxCost, "max-cost", 0, "refuse a candidate head if its estimated cost exceeds this USD (denial-of-wallet guard)")
	cmd.Flags().Float64Var(&maxUSD, "max-usd", 0, "spend cap for the request in USD: once the answer and its generated checks have spent it, the remaining checks are not checked (0 = none)")
	cmd.Flags().StringVar(&redact, "redact", "", "send a hosted model placeholders for detected emails, keys and numbers, and restore them in the answer locally; --redact=names also has a local model measured by hyctl policy ner mark names and addresses")
	cmd.Flags().Lookup("redact").NoOptDefVal = "on"
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print one JSON object on stdout: answer, model, cost_usd and verdict (passed, failed or not_checked)")
	cmd.Flags().BoolVar(&noStream, "no-stream", false, "print the answer in one block instead of as it arrives, and draw no fan-out panel (piped output never streams)")
	// swarm flags
	cmd.Flags().BoolVar(&doSwarm, "swarm", false, "fan prompt out to multiple heads simultaneously")
	cmd.Flags().StringVar(&swarmMode, "swarm-mode", "best", "response strategy: best|race|all")
	cmd.Flags().StringVar(&swarmHeads, "swarm-heads", "", "comma-separated head IDs to target (overrides --tier)")
	cmd.Flags().IntVar(&swarmMaxHeads, "swarm-max-heads", 0, "max heads to fire (default 5)")
	cmd.Flags().Float64Var(&swarmMaxCost, "swarm-max-cost", 0, "refuse swarm if preflight cost estimate exceeds this USD")
	cmd.Flags().IntVar(&swarmRetries, "swarm-retries", swarm.DefaultRetries, "times to ask a head again after a 429, 502, 503 or 504, with backoff (0 = no retry)")
	cmd.Flags().StringVar(&swarmJudge, "swarm-judge-tier", "", "tier for judge head in best mode (default: tier 1 / cortex)")
	// trust / SPRT flags
	cmd.Flags().Float64Var(&confidence, "confidence", 0, "route via SPRT ensemble: ask heads until the estimate that the answer is right clears this target, e.g. 0.95 (an estimate, not a guarantee)")
	// The real value, not a claim about it in the description: the flag defaulted
	// to "" while --help promised "default", so the refusal quoted an empty
	// domain and printed two commands ending in a bare `--domain ` (#732).
	cmd.Flags().StringVar(&domain, "domain", trust.DefaultDomain, "calibration domain: ranks heads on what they got right at this kind of work, and keys --confidence. Prefer --kind")
	cmd.Flags().StringVar(&kind, "kind", "", "kind of work, <kind>[.<area>], routes and keys --confidence on that record: "+strings.Join(trust.Kinds, ", "))
	cmd.Flags().StringVar(&file, "file", "", "target file, derives a confidence target from its blast radius, so this alone selects the SPRT ensemble")
	cmd.Flags().BoolVar(&verifyRun, "verify", false, "refused: a dispatch writes nothing to disk, so a verifier cannot judge its answer. Use --check, or hyctl edit, which validates the file it wrote, or hyctl oracle verify --candidate")
	cmd.Flags().StringArrayVar(&checks, "check", nil, "check the answer itself, repeatable: ground (every number and identifier appears in the prompt's fenced context), "+
		"links (fetch each URL in the answer, at most 20, and look for any quote in the link's sentence on the page; only the URL leaves the machine, "+
		"each fetch is asked of the MCP ledger first and recorded, and a denied fetch or no network is not checked), "+
		"citations (each DOI is looked up at doi.org and each arXiv id at the arXiv API: one that does not exist fails, and so does a quoted title "+
		"in its sentence that differs from the record; ledger-gated like links, only the id leaves, lookups cached a day), "+
		"match:labels=<file> or match:pattern=<re> (a closed label set or pattern), sum:total=items[].amount or sum:total=subtotal,tax (the parts add up to the total), cmd:<command> (exit 0 passes; the command is split on spaces and gets the answer as {answer} or a file as {file}). "+
		"A failed check reruns on a head measured stronger at this kind of work, with the rejected answer and the error. "+
		"gen runs checks written for the request's --kind by a head of another family where one exists, gen:<check> one of them, e.g. gen:roundtrip, gen:tests=<file> Go tests for the file the answer replaces; these only report")
	cmd.Flags().BoolVar(&requirePass, "require-pass", false, "with --check, exit 1 when the answer failed a check and 2 when a check could not run, so a script can gate on it")
	cmd.Flags().StringArrayVar(&sourceFiles, "source-file", nil, "text file to add to the prompt as a fenced source, repeatable: what --check ground and --source-only read the answer against")
	cmd.Flags().BoolVar(&sourceOnly, "source-only", false, "answer only from the documents given with --source-file or fenced in the prompt, refused without one: every sentence is checked against them "+
		"(gen:claims-ground and gen:claims-judge, for any --kind), a failed reply reruns once on a stronger head, and if none passes "+
		"hyctl prints \""+notCoveredReply+"\" with the failed sentences instead of the reply and exits 1 (2 when it could not check)")
	cmd.Flags().StringVar(&schemaPath, "schema", "", "JSON Schema file whose top-level properties, types and required list are the fields check's field list, with no model call to write it; implies --check gen:fields")
	cmd.Flags().IntVar(&maxFields, "max-fields", 30, "with --schema, ask for at most this many fields per call; a wider schema is split into chunks on one head and merged")
	cmd.Flags().Float64Var(&certify, "certify", 0, "accept only if the checks bound the chance of accepting a wrong answer, per task, "+
		"at this alpha, e.g. 0.05; otherwise print not verified and why. Asks the next model while one is not certified. "+
		"Default from policy.yaml certify_alpha for the kind of work; 0 turns it off")
	cmd.Flags().IntVar(&certifyN, "certify-candidates", 3, "with --certify, how many models may answer in turn; alpha is split over them, 1/2, 1/4, ... fixed before the first call")
	cmd.Flags().IntVar(&maxEsc, "max-escalations", 1, "with --check, how many stronger heads a failed check may ask; default from policy.yaml max_retries and escalate_on_fail, 0 turns it off")
	cmd.Flags().StringVar(&graphPath, "graph", "graph.json", "path to the dependency graph used with --file")
	cmd.Flags().BoolVar(&irreversible, "irreversible", false, "change cannot be cheaply undone, raises the required confidence")
	cmd.Flags().BoolVar(&production, "production", false, "target is production, raises the required confidence")
	return cmd
}

// cmdOracle runs a verification oracle and reports its calibrated evidence.
// cmdEval inspects the corpus of oracle-verified examples.
func cmdEval() *cobra.Command {
	var jsonOut bool
	var failedOnly bool
	var limit int

	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Oracle-verified examples, the labelled corpus, exempt from retention",
		Long: `hyctl eval inspects examples recorded by ` + "`hyctl oracle verify`" + `.

An oracle verdict on a real candidate is ground truth. Unlike traces, these are
kept verbatim and never expire: they are the only corpus the router can be
improved against.`,
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List recorded examples, newest first",
		RunE: func(_ *cobra.Command, _ []string) error {
			all, err := evalset.Load(evalset.DefaultPath())
			if err != nil {
				return err
			}
			corpusSize := len(all)
			if failedOnly {
				f := []evalset.Example{}
				for _, e := range all {
					if !e.Passed {
						f = append(f, e)
					}
				}
				all = f
			}
			// Newest first: the recent ones are what a person is looking for.
			for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
				all[i], all[j] = all[j], all[i]
			}
			if limit > 0 && len(all) > limit {
				all = all[:limit]
			}
			if jsonOut {
				for i := range all {
					if all[i].PII { // the task can be the user's own words; never print it for a PII row
						all[i].Task = ""
					}
				}
				raw, _ := json.MarshalIndent(all, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			if len(all) == 0 {
				// Only an empty corpus gets the hint: --failed over all passes
				// has nothing to show, which is not "no examples yet" (#1171).
				if corpusSize == 0 {
					fmt.Fprintln(stdout, "No verified examples yet. "+
						"Run `hyctl oracle verify --candidate <file> ...` to record one.")
				}
				return nil
			}
			for _, e := range all {
				status := cortexStyle.Render("PASS")
				if !e.Passed {
					status = "FAIL"
				}
				pii := ""
				if e.PII {
					pii = " " + dimStyle.Render("[pii]")
				}
				fmt.Fprintf(stdout, "  %s  %-14s %-22s %s%s\n", status, e.Domain, e.Source,
					dimStyle.Render(e.CandidateHash[:8]), pii)
			}
			return nil
		},
	}
	list.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")
	list.Flags().BoolVar(&failedOnly, "failed", false, "only examples the oracle rejected")
	list.Flags().IntVar(&limit, "limit", 20, "maximum examples to show (0 = all)")

	var by string
	stats := &cobra.Command{
		Use:   "stats",
		Short: "Corpus size and pass rate by domain, or by model, harness and edit format",
		Long: "With --by harness, one row per model, harness, edit format and kind of work, with n,\n" +
			"the pass rate and its 95% Wilson lower bound. A row under " + strconv.Itoa(evalset.ThinBelow) +
			" answers is listed but marked thin.",
		RunE: func(_ *cobra.Command, _ []string) error {
			if by != "domain" && by != "harness" {
				return fmt.Errorf("--by %q: want domain or harness", by)
			}
			all, err := evalset.Load(evalset.DefaultPath())
			if err != nil {
				return err
			}
			if by == "harness" {
				return printHarnessStats(evalset.HarnessStats(all), jsonOut)
			}
			st := evalset.Stats(all)
			if jsonOut {
				raw, _ := json.MarshalIndent(st, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			if len(st) == 0 {
				fmt.Fprintln(stdout, "No verified examples yet.")
				return nil
			}
			fmt.Fprintf(stdout, "%-20s %8s %8s %8s %10s %6s\n", "DOMAIN", "TOTAL", "PASSED", "FAILED", "PASS RATE", "PII")
			for _, s := range st {
				fmt.Fprintf(stdout, "%-20s %8d %8d %8d %9.1f%% %6d\n",
					s.Domain, s.Total, s.Passed, s.Failed, s.PassRate*100, s.WithPII)
			}
			fmt.Fprintf(stdout, "\n%s\n", dimStyle.Render(fmt.Sprintf("%d example%s at %s, never pruned", len(all), plural(len(all)), evalset.DefaultPath())))
			return nil
		},
	}
	stats.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")
	stats.Flags().StringVar(&by, "by", "domain", "group by domain, or by harness: model, harness, edit format and kind of work")

	readiness := &cobra.Command{
		Use:   "readiness",
		Short: "Whether the corpus can yet support fitting a routing choice, by enum",
		RunE: func(_ *cobra.Command, _ []string) error {
			all, err := evalset.Load(evalset.DefaultPath())
			if err != nil {
				return err
			}
			rd := evalset.Readiness(all)
			if jsonOut {
				raw, _ := json.MarshalIndent(rd, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			if len(rd) == 0 {
				fmt.Fprintf(stdout, "No verified examples yet. Attribute one with %s\n",
					dimStyle.Render("hyctl oracle verify --candidate <file> --enum SIMPLE -- <cmd>"))
				return nil
			}
			fmt.Fprintf(stdout, "%-14s %8s %10s %12s %7s  %s\n",
				"ENUM", "TOTAL", "PASS RATE", "HEADS>="+strconv.Itoa(evalset.MinObservationsPerHead), "READY", "SHORTFALL")
			for _, s := range rd {
				ready, comparable, short := "no", strconv.Itoa(s.Comparable), ""
				switch {
				case s.Enum == "(none)":
					comparable, short = "-", "no enum recorded, nothing can route on these"
				case s.Ready:
					ready = cortexStyle.Render("yes")
				default:
					short = fmt.Sprintf("need %d more head%s at %d examples",
						evalset.MinComparableHeads-s.Comparable,
						plural(evalset.MinComparableHeads-s.Comparable), evalset.MinObservationsPerHead)
					// Otherwise "need 2 more heads" reads as a shortage of
					// examples to someone who already has plenty of them.
					if n := s.PerHead["(none)"]; n > 0 {
						short += fmt.Sprintf(" (%d name no head)", n)
					}
				}
				fmt.Fprintf(stdout, "%-14s %8d %9.1f%% %12s %7s  %s\n",
					s.Enum, s.Total, s.PassRate*100, comparable, ready, dimStyle.Render(short))
			}
			fmt.Fprintf(stdout, "\n%s\n", dimStyle.Render(fmt.Sprintf(
				"a fitted routing choice needs %d examples on each of %d heads: below that it loses to the strongest head",
				evalset.MinObservationsPerHead, evalset.MinComparableHeads)))
			fmt.Fprintf(stdout, "%s\n", dimStyle.Render(
				"hyctl eval training asks the other question, whether a prompt classifier could be fitted"))
			return nil
		},
	}
	readiness.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")

	training := &cobra.Command{
		Use:   "training",
		Short: "Whether the corpus holds vectors a prompt classifier could be fitted on",
		RunE: func(_ *cobra.Command, _ []string) error {
			all, err := evalset.Load(evalset.DefaultPath())
			if err != nil {
				return err
			}
			tr := evalset.Trainable(all)
			if jsonOut {
				raw, _ := json.MarshalIndent(tr, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			if len(tr) == 0 {
				fmt.Fprintf(stdout, "No example carries an embedding. %s\n", dimStyle.Render(
					"one is recorded per validated edit, when an embedding model is on the machine"))
				fmt.Fprintf(stdout, "%s\n", dimStyle.Render("hyctl probe lists what was discovered"))
				return nil
			}
			fmt.Fprintf(stdout, "%-34s %6s %8s %7s  %s\n", "EMBEDDING MODEL", "DIM", "VECTORS", "ENUMS", "")
			for _, s := range tr {
				note := ""
				switch {
				case s.MixedDims:
					note = "two vector lengths under one model name, these are not comparable"
				case !s.Separable:
					note = "one enum only, nothing to choose between"
				}
				fmt.Fprintf(stdout, "%-34s %6d %8d %7d  %s\n",
					s.Model, s.Dim, s.Total, len(s.PerEnum), dimStyle.Render(note))
			}
			if len(tr) > 1 {
				fmt.Fprintf(stdout, "\n%s\n", dimStyle.Render(
					"two models are two corpora: a vector from one is not comparable to a vector from the other"))
			}
			return nil
		},
	}
	training.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")

	var holdOuts int
	classifyCmd := &cobra.Command{
		Use:   "classify",
		Short: "Whether similarity to past work predicts whether an enum passes",
		RunE: func(_ *cobra.Command, _ []string) error {
			all, err := evalset.Load(evalset.DefaultPath())
			if err != nil {
				return err
			}
			corpus, err := classify.Load(all)
			if err != nil {
				return classifyRefusal(err)
			}
			res, err := classify.Evaluate(corpus, classify.DefaultK, holdOuts)
			if err != nil {
				return classifyRefusal(err)
			}
			if jsonOut {
				raw, _ := json.MarshalIndent(res, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			printClassifyResult(res)
			return nil
		},
	}
	classifyCmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")
	classifyCmd.Flags().IntVar(&holdOuts, "hold-out", classify.DefaultHoldOuts,
		"how many examples to hold out; leave-one-out over the whole corpus is quadratic")

	cmd.AddCommand(list, stats, readiness, training, classifyCmd)
	return cmd
}

// cmdTrace manages the run-log store.
func cmdTrace() *cobra.Command {
	var olderThan time.Duration
	var jsonOut bool
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "trace",
		Short: "Run traces: view a run's spans, seal old logs, evaluate and export",
	}

	seal := &cobra.Command{
		Use:   "seal",
		Short: "Fold old run logs into compressed monthly segments",
		Long: `hyctl trace seal folds run logs older than --older-than into one
compressed segment per month.

This is lossless relocation, not retention: every event and every edit's
before and after content is still readable through the same ` + "`hyctl`" + ` and
desktop views afterwards, and a score can still be added. What it recovers is
disk. One file per run is charged a whole filesystem block, so 60 short runs
holding ~30 KB of events can occupy 240 KB.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			if dryRun {
				ids, err := runlog.SealCandidates(olderThan)
				if err != nil {
					return err
				}
				if jsonOut {
					raw, _ := json.MarshalIndent(map[string]any{"would_seal": len(ids), "runs": ids}, "", "  ")
					fmt.Fprintln(stdout, string(raw))
					return nil
				}
				fmt.Fprintf(stdout, "Would seal %d run%s older than %s.\n", len(ids), plural(len(ids)), olderThan)
				return nil
			}
			res, err := runlog.Seal(olderThan)
			if err != nil {
				return err
			}
			if jsonOut {
				raw, _ := json.MarshalIndent(res, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			if res.Runs == 0 {
				fmt.Fprintf(stdout, "Nothing to seal, no run logs older than %s.\n", olderThan)
				return nil
			}
			fmt.Fprintf(stdout, "  sealed %d run%s (%d events) across %d month%s\n",
				res.Runs, plural(res.Runs), res.Events, res.Months, plural(res.Months))
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"%s on disk -> %s (%.1fx)", humanBytes(res.BytesBefore), humanBytes(res.BytesAfter),
				ratioOf(res.BytesBefore, res.BytesAfter))))
			return nil
		},
	}
	seal.Flags().DurationVar(&olderThan, "older-than", 7*24*time.Hour, "seal runs older than this")
	seal.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")
	seal.Flags().BoolVar(&dryRun, "dry-run", false, "list what would be sealed without writing")

	var (
		policySpec string
		level      float64
		clipAt     float64
		days       int
	)
	evaluate := &cobra.Command{
		Use:   "evaluate",
		Short: "What a different routing policy would have cost, and how often it passed, from the log alone",
		Long: `hyctl trace evaluate estimates the cost of a routing policy you did not run,
from the dispatches you did.

Every dispatch row records the probability the router assigned to its first
pick. The action is that first pick, and the outcome is whatever the fallback
chain then produced, so a head that failed over is not mistaken for a choice.
Weighting each row by the ratio of what a candidate policy would have
done to what the router actually did recovers that policy's average cost
without running it.

It only works where the router had some chance of doing what the candidate
policy would do. Where it had none the question is not hard but unanswerable,
and this refuses rather than returning a confident wrong number: when for over
1% of the rows the router could only do something else, or when the weights do
not add up to about the number of rows. Setting explore_rate in config.toml
above 0 is what creates the overlap; --days leaves out the rows from before.

A tier, a model name or "local" can match several heads. The estimate then uses
each of them equally often, and says so.

The pass rate uses the same weights over the rows whose span has a verdict
(trace score, oracle verify --span, a review). Rows with no verdict are left
out, not counted as fails, and the rate is refused when too few have one.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rows, err := cost.LoadRows(cost.DefaultLogPath())
			if err != nil {
				return err
			}
			if days > 0 {
				rows = rowsWithinDays(rows, days)
			}
			if len(rows) == 0 {
				return fmt.Errorf("no dispatches in the cost log, nothing to evaluate")
			}

			decisions := make([]ope.Decision, 0, len(rows))
			tiers := make([]int, 0, len(rows))
			withDomain, withoutFirst := 0, 0
			for _, r := range rows {
				d := decisionOf(r)
				decisions = append(decisions, d)
				tiers = append(tiers, d.Tier)
				if r.Domain != "" {
					withDomain++
				}
				if r.FirstHead == "" {
					withoutFirst++
				}
			}
			tierSet := ope.TiersIn(tiers)
			// Only the constraint policy needs the live machine, so a broken
			// or absent config still evaluates every policy that does not.
			env := ope.Env{}
			if d, derr := dispatch.New(cmd.Context()); derr == nil {
				defer d.Close()
				env.Chosen = func(domain string) (string, bool) {
					h, ok := d.Constrained(domain)
					return h.ID, ok
				}
			}
			policy, err := ope.ParsePolicy(policySpec, env)
			if err != nil {
				return err
			}

			// A row the policy cannot be asked about is left out of every number
			// below, so the two averages are over the same dispatches.
			target, known, matched := ope.Score(policy, decisions)
			samples := make([]ope.CounterfactualSample, 0, len(rows))
			scored := make([]cost.Row, 0, len(rows))
			for i, r := range rows {
				if !known[i] {
					continue
				}
				scored = append(scored, r)
				samples = append(samples, ope.CounterfactualSample{
					Value:      r.EstCostUSD,
					LoggedProb: r.ActProb,
					TargetProb: target[i],
				})
			}
			est, evalErr := ope.Evaluate(samples, ope.Options{Level: level, ClipAt: clipAt})

			// The same rows and weights again, over the rows a check has judged. A
			// row with no verdict is left out, never counted as a fail.
			passed, verdictErr := evalset.VerdictBySpan(evalset.VerdictsPath())
			var passSamples []ope.CounterfactualSample
			for i, r := range scored {
				if p, ok := passed[r.SpanID]; ok {
					s := samples[i]
					s.Value = 0
					if p {
						s.Value = 1
					}
					passSamples = append(passSamples, s)
				}
			}
			var passEst ope.Estimate
			passErr := errNoVerdicts
			if verdictErr != nil {
				passErr = fmt.Errorf("verdict log: %w", verdictErr)
			} else if len(passSamples) > 0 {
				passEst, passErr = ope.Evaluate(passSamples,
					ope.Options{Level: level, ClipAt: clipAt, MinRows: passRateMinRows, PassRate: true})
			}

			// The constraint policy reads a field older rows do not carry.
			// Reported separately because "the policy would have routed
			// elsewhere" and "these rows cannot say" look identical in the
			// total and have different remedies.
			_, constrained := policy.(ope.Constraint)

			// The logged policy's own average, for comparison. Self-normalised
			// over the same rows so the two numbers are computed the same way.
			var loggedSamples []ope.Sample
			for _, r := range scored {
				loggedSamples = append(loggedSamples, ope.Sample{Value: r.EstCostUSD, Prob: r.KeepProb})
			}
			logged, _, loggedErr := ope.SelfNormalized(loggedSamples)

			if jsonOut {
				out := map[string]any{
					"policy":     policy.Name(),
					"rows":       len(rows),
					"tiers_seen": ope.SortedTiers(tierSet),
					"estimate":   est,
					// How many heads the policy matched, and the rows it cannot be asked about.
					"heads_matched": matched,
					"rows_left_out": len(rows) - len(scored),
				}
				if evalErr != nil {
					out["refused"] = evalErr.Error()
				}
				if loggedErr == nil {
					out["logged_policy_mean"] = logged
				}
				if constrained {
					out["rows_with_domain"] = withDomain
				}
				out["rows_without_first_pick"] = withoutFirst
				out["pass_rate"] = passEst
				if passErr != nil {
					out["pass_rate_refused"] = passErr.Error()
				}
				out["rows_with_verdict"] = len(passSamples)
				raw, _ := json.MarshalIndent(out, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}

			fmt.Fprintf(stdout, "  Policy   %s\n", policy.Name())
			fmt.Fprintf(stdout, "  Log      %d dispatches across tiers %v\n", len(rows), ope.SortedTiers(tierSet))
			if constrained {
				fmt.Fprintf(stdout, "  Domain   %d of %d rows record one; %d rows cannot be evaluated and are left out\n",
					withDomain, len(rows), len(rows)-len(scored))
			}
			if matched > 1 {
				fmt.Fprintf(stdout, "  Heads    %d match this policy; the estimate uses each equally often\n", matched)
			}
			if withoutFirst > 0 {
				fmt.Fprintf(stdout, "  First    %d of %d rows predate first-pick logging; their action may be a fallback\n",
					withoutFirst, len(rows))
			}
			if loggedErr == nil {
				fmt.Fprintf(stdout, "  Actual   $%.5f per dispatch under the policy that ran\n", logged)
			}
			fmt.Fprintln(stdout)
			if evalErr != nil {
				fmt.Fprintf(stdout, "  %s\n", warnStyle.Render("No answer: "+evalErr.Error()))
				// The two refusals have different remedies, and telling someone
				// with a pre-propensity log to set explore_rate would send them
				// after a setting that cannot fix rows already written.
				if constrained && withDomain == 0 {
					// A third remedy, and the one that applies to every log
					// written before the domain was recorded. Sending someone
					// after explore_rate here would not help at all.
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(
						"None of these rows records the domain the router ranked on, so what this policy "+
							"would have chosen for them is unknown. Rows written from now on carry it."))
				} else if errors.Is(evalErr, ope.ErrNoPropensity) {
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(
						"These dispatches were logged before Hydra recorded routing propensity. "+
							"Rows written from now on carry it; nothing recovers it for old ones."))
				} else {
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(
						"The router is argmax by default, so heads it did not pick have probability 0 "+
							"and no amount of logging answers this. Set explore_rate in config.toml above 0."))
				}
				return nil
			}
			fmt.Fprintf(stdout, "  Estimate $%.5f per dispatch  [$%.5f, $%.5f] at %.0f%%\n",
				est.Mean, est.Lo, est.Hi, est.Level*100)
			if loggedErr == nil && logged > 0 {
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf("%.1f%% of what actually ran", est.Mean/logged*100)))
			}
			if passErr != nil {
				fmt.Fprintf(stdout, "  Passed   %s\n", warnStyle.Render("no answer: "+passErr.Error()))
			} else {
				fmt.Fprintf(stdout, "  Passed   %.1f%% of answers  [%.1f%%, %.1f%%] at %.0f%%\n",
					passEst.Mean*100, passEst.Lo*100, passEst.Hi*100, passEst.Level*100)
			}
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"%d of %d rows have a verdict; the pass rate is over dispatches that produced an answer",
				len(passSamples), len(rows))))
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"%d of %d rows support this policy · effective sample size %.1f · average weight %.2f · %d weights clipped",
				est.Supporting, est.N, est.ESS, est.MeanWeight, est.Clipped)))
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(est.Method))
			if passErr == nil {
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("pass rate: "+passEst.Method))
			}
			if est.Skipped > 0 {
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
					"%d rows skipped for an unusable propensity", est.Skipped)))
			}
			return nil
		},
	}
	evaluate.Flags().StringVar(&policySpec, "policy", "",
		"policy to evaluate: "+strings.Join(ope.PolicyNames(), ", "))
	evaluate.Flags().Float64Var(&level, "confidence", ope.DefaultLevel, "confidence level for the interval")
	evaluate.Flags().Float64Var(&clipAt, "clip", 0, "cap importance weights here, a narrower interval for a biased estimate (0 = no cap)")
	evaluate.Flags().IntVar(&days, "days", 0, "only dispatches from the last N days (0 = all)")
	evaluate.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")

	var (
		endpoint string
		outFile  string
		expDays  int
		limit    int
	)
	export := &cobra.Command{
		Use:   "export",
		Short: "Render the run log as OpenTelemetry spans",
		Long: `hyctl trace export renders runs as OTLP spans.

Spans come from the run log, so a collector shows the same nesting
hyctl trace view does: a task, the attempts under it, and the fallback chain
between them. Spend from the cost log is joined onto the span that spent it.

Nothing leaves the machine unless --otlp names an endpoint. With no endpoint
the payload is written to stdout or --out, so you can read exactly what would
be sent before sending it.

Authentication is HYDRA_OTLP_HEADERS, "k=v,k=v", the same shape
OTEL_EXPORTER_OTLP_HEADERS uses. A local collector on :4318 usually needs
none; every hosted one does. For Langfuse:

  HYDRA_OTLP_HEADERS="Authorization=Basic $(printf '%s:%s' "$PUBLIC_KEY" "$SECRET_KEY" | base64)" \
    hyctl trace export --otlp https://cloud.langfuse.com/api/public/otel/v1/traces

The export is a bridge, not a migration: Hydra's own schema stays
authoritative. gen_ai.* attributes are populated where they genuinely
correspond, and tier, enum, cost and routing propensity, which OTel has no
place for, are carried under hydra.* rather than dropped.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			rows, err := cost.LoadRows(cost.DefaultLogPath())
			if err != nil {
				return err
			}
			if expDays > 0 {
				rows = rowsWithinDays(rows, expDays)
			}
			if limit > 0 && len(rows) > limit {
				rows = rows[len(rows)-limit:] // newest
			}
			if len(rows) == 0 {
				return fmt.Errorf("no dispatches in the cost log, nothing to export")
			}
			payload, err := otlp.Build(tracesForRows(rows), rows, "hydra", build.Version)
			if err != nil {
				return err
			}
			body, err := otlp.Marshal(payload)
			if err != nil {
				return err
			}

			if endpoint == "" {
				if outFile != "" {
					if err := os.WriteFile(outFile, body, 0o600); err != nil {
						return err
					}
					fmt.Fprintf(stdout, "  %d span%s written to %s\n", len(rows), plural(len(rows)), outFile)
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("Nothing was sent. Pass --otlp <endpoint> to export."))
					return nil
				}
				fmt.Fprintln(stdout, string(body))
				return nil
			}
			return postOTLP(endpoint, body, len(rows))
		},
	}
	export.Flags().StringVar(&endpoint, "otlp", "",
		"OTLP/HTTP traces endpoint (e.g. http://localhost:4318/v1/traces). Without it nothing is sent. "+
			"Set "+otlpHeadersEnv+`="k=v,k=v" to authenticate, which a hosted collector needs`)
	export.Flags().StringVar(&outFile, "out", "", "write the payload to a file instead of stdout")
	export.Flags().IntVar(&expDays, "days", 0, "only dispatches from the last N days (0 = all)")
	export.Flags().IntVar(&limit, "limit", 0, "export at most N of the newest dispatches (0 = all)")

	payloads := &cobra.Command{
		Use:   "payloads",
		Short: "Payload store: what is captured, how much it costs, and what it holds",
		Long: `hyctl trace payloads reports the opt-in store of prompt and response text.

Capture is off unless it was chosen at ` + "`hyctl init`" + ` or set with
capture_payloads in config.toml. Stored text is sampled, every blob records the
probability it was admitted, and anything matching a secret detector is
replaced before it is written.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			// A machine that has never run `hyctl init` has no config, and the
			// answer is knowable anyway: no config means capture was never
			// opted into. Reporting a missing file instead would be an error
			// about Hydra's plumbing in place of the answer asked for.
			cfg, err := reportConfig()
			if err != nil {
				return err
			}
			store, err := payload.Open(payload.Dir())
			if err != nil {
				return err
			}
			st := store.Stat()
			if jsonOut {
				raw, _ := json.MarshalIndent(map[string]any{
					"capture_enabled": cfg.CapturePayloads,
					"keep_rate":       payload.KeepRate(cfg),
					"budget_bytes":    payload.Budget(cfg),
					"stats":           st,
				}, "", "  ")
				fmt.Fprintln(stdout, string(raw))
				return nil
			}
			if !cfg.CapturePayloads {
				fmt.Fprintln(stdout, "Payload capture is off. Hydra keeps the statistics either way;")
				fmt.Fprintln(stdout, "turn capture on with capture_payloads = true in config.toml.")
				if st.Blobs == 0 {
					return nil
				}
				fmt.Fprintln(stdout)
			}
			if st.Blobs == 0 {
				fmt.Fprintln(stdout, "No payloads stored.")
				return nil
			}
			fmt.Fprintf(stdout, "  %d payload%s over %d chunk%s in %d pack%s\n",
				st.Manifests, plural(st.Manifests),
				st.Blobs-st.Manifests, plural(st.Blobs-st.Manifests),
				st.Packs, plural(st.Packs))
			// Compression and disk are separate numbers on purpose. A small
			// store is dominated by the filesystem block it is charged, so one
			// combined ratio reads as compression having made things bigger.
			fmt.Fprintf(stdout, "  %s of prompt text held in %s (%.1fx) · %s on disk\n",
				humanBytes(st.LogicalBytes), humanBytes(st.PackBytes),
				ratioOf(st.LogicalBytes, st.PackBytes), humanBytes(st.DiskBytes))
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"%s unique after chunking, so %s of it repeated across runs",
				humanBytes(st.RawBytes), humanBytes(st.LogicalBytes-st.RawBytes))))
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"budget %s, oldest packs dropped past it · admitted at %.0f%%",
				humanBytes(payload.Budget(cfg)), payload.KeepRate(cfg)*100)))
			if st.PinnedBytes > 0 {
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
					"%s pinned, never dropped even past the budget", humanBytes(st.PinnedBytes))))
			}
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"%d dictionary-compressed · %d contained redacted secrets", st.WithDict, st.WithPII)))
			return nil
		},
	}
	payloads.Flags().BoolVar(&jsonOut, "json", false, "machine-readable output")

	cmd.AddCommand(seal, evaluate, export, payloads, cmdTraceEmbeddings(), cmdTraceSearch(), cmdTraceView(),
		cmdTraceScore(), cmdTraceCache(), cmdTraceRequest())
	return cmd
}

// tracesForRows loads the run log for every run the rows name, in first-seen
// order so one export is byte-identical twice.
//
// A run whose log is gone is skipped, not an error: its rows still export as
// roots, which is what every row written before span ids existed does.
func tracesForRows(rows []cost.Row) []*waterfall.Trace {
	var traces []*waterfall.Trace
	seen := map[string]bool{}
	for _, r := range rows {
		if r.RunID == "" || seen[r.RunID] {
			continue
		}
		seen[r.RunID] = true
		events, err := runlog.Load(r.RunID)
		if err != nil || len(events) == 0 {
			continue
		}
		traces = append(traces, waterfall.Build(events))
	}
	return traces
}

// otlpHeadersEnv carries auth for the export, "k=v,k=v", the same shape
// OTEL_EXPORTER_OTLP_HEADERS uses, so a collector's existing config transfers.
const otlpHeadersEnv = "HYDRA_OTLP_HEADERS"

// otlpHeaders parses that variable.
//
// A malformed pair is an error rather than a skip. The value is hand-typed and
// undocumented until now, so a typo is the expected failure, and dropping it
// silently sends an unauthenticated request whose 401 reads as the collector's
// fault rather than the caller's.
func otlpHeaders(spec string) (map[string]string, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(spec, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue // a trailing or doubled comma says nothing either way
		}
		k, v, ok := strings.Cut(pair, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("%s: %q is not k=v; the whole variable is "+
				"\"k=v,k=v\", the same shape OTEL_EXPORTER_OTLP_HEADERS uses", otlpHeadersEnv, pair)
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

// postOTLP sends the payload to an OTLP/HTTP endpoint.
//
// Sending is the one thing here that leaves the machine, so it is explicit
// about where it went and refuses to report success on a non-2xx.
func postOTLP(endpoint string, body []byte, spans int) error {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	headers, err := otlpHeaders(os.Getenv(otlpHeadersEnv))
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("otlp export to %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("otlp export to %s: %s: %s", endpoint, resp.Status, strings.TrimSpace(string(snippet)))
	}
	fmt.Fprintf(stdout, "  %d span%s exported to %s\n", spans, plural(spans), endpoint)
	return nil
}

// At 30 rows a 95% interval on a rate near 0.8 is already about ±0.14; fewer
// leaves it wider than the gaps between policies worth choosing on.
const passRateMinRows = 30

var errNoVerdicts = errors.New("no dispatch row has a verdict yet; hyctl trace score, oracle verify --span and review add them")

// decisionOf is the action a row's act_prob belongs to: the first pick when
// logged, else the answering head, which older rows name in its place.
func decisionOf(r cost.Row) ope.Decision {
	d := ope.Decision{
		Enum: r.Enum, Tier: r.Tier, Model: r.Model,
		Executor: r.Executor, Pool: r.Pool,
		Head: r.Head, Domain: r.Domain,
	}
	if r.FirstHead == "" {
		return d
	}
	d.Head, d.Model, d.Tier, d.Pool = r.FirstHead, r.FirstModel, r.FirstTier, r.FirstPool
	// The executor is the answering head's, so it describes the first pick only
	// when that head answered.
	if r.FallbackStep > 0 {
		d.Executor = ""
	}
	return d
}

// rowsWithinDays keeps rows whose timestamp is inside the window. A row whose
// timestamp will not parse is kept rather than dropped: silently shrinking the
// corpus a estimate is computed from is worse than including one stale row.
func rowsWithinDays(rows []cost.Row, days int) []cost.Row {
	cutoff := time.Now().AddDate(0, 0, -days)
	out := make([]cost.Row, 0, len(rows))
	for _, r := range rows {
		ts, err := time.Parse(time.RFC3339, r.TS)
		if err != nil || !ts.Before(cutoff) {
			out = append(out, r)
		}
	}
	return out
}

// ratioOf guards the division so an empty seal cannot print Inf or NaN.
func ratioOf(before, after int64) float64 {
	if after <= 0 {
		return 0
	}
	return float64(before) / float64(after)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit && exp < 3; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}

func cmdOracle() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "oracle",
		Short: "Check an answer with a command, a label list or its source text, and count the result as evidence",
	}
	var source, domain, candidateFile, record, scoreRun, scoreSpan, enumKey string
	var tierNum int
	var taskText string
	verify := &cobra.Command{
		Use:   "verify <command...>",
		Short: "Run any command that passes or fails an answer, such as tests or a schema check, and count the verdict as evidence",
		Example: `  hyctl oracle verify --domain go -- go test ./...
  hyctl oracle verify --candidate answer.json -- jq -e '.total | type == "number"' answer.json`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Validated before running the verifier at all: a garbage --record
			// used to be silently ignored, no error, no calibration write, no
			// indication anything was wrong, discovered only after the command
			// had already done its real work. Same check `trust record
			// --outcome` already has (#464).
			var recordOutcome trust.Outcome
			if record != "" {
				recordOutcome = trust.ParseOutcome(record)
				if recordOutcome == trust.OutcomeUnknown {
					return fmt.Errorf("--record must be correct|incorrect (got %q)", record)
				}
			}

			candidate := ""
			if candidateFile != "" {
				raw, err := os.ReadFile(candidateFile)
				if err != nil {
					return err
				}
				candidate = string(raw)
			}
			src := source
			if src == "" {
				src = "verifier:" + args[0]
			}
			o := &oracle.CommandOracle{Args: args, Source: src, Env: workspace.ValidatorEnvNames(config.ScriptHome())}
			v, err := o.Verify(cmd.Context(), candidate, trust.Task{Domain: domain})
			if err != nil {
				return err
			}

			cal, err := trust.New(trust.DefaultPath())
			if err != nil {
				return err
			}
			if record != "" {
				_ = cal.Update(src, domain, v.Passed, recordOutcome)
			}
			llr := oracle.LLR(cal, src, domain, v)

			// Resolved once, for the example and the span score alike, since the
			// span already recorded the routing decision. Refused rather than
			// half-filled: this corpus is never pruned.
			var spanEv runlog.Event
			if scoreSpan != "" {
				ev, sErr := loadSpan(scoreRun, scoreSpan)
				if sErr != nil {
					return sErr
				}
				spanEv = ev
			}
			enum, tier := enumKey, tierNum
			if enum == "" {
				enum, _ = spanEv.Meta["enum"].(string)
			}
			if tier == 0 {
				tier = spanEv.Tier
			}

			// An oracle verdict on a real candidate is ground truth, and the
			// rarest thing Hydra produces. It is kept outside the trace store
			// so no retention pass can ever reach it (#625).
			if candidate != "" {
				fileExample(evalset.Example{
					// Hydra does not see the task on this path, so it is the
					// caller's to name; unnamed stays unknown rather than being
					// stood in for by the domain, which collided (#973).
					Task:   taskText,
					Domain: domain, Source: src, Candidate: candidate,
					Passed: v.Passed, Detail: v.Detail,
					Enum: enum, Tier: tier, Head: spanEv.Head, Harness: spanHarness(spanEv),
				})
			}
			if candidate != "" || scoreSpan != "" {
				fileVerdict(spanEv, evalset.Verdict{
					TaskHash: evalset.TaskHashFor(taskText), CandidateHash: candidateHash(candidate),
					Domain: domain, Check: src, Passed: v.Passed, Detail: v.Detail,
				})
			}

			// Attribute the verdict to the span that produced the candidate.
			// The oracle has always computed this; until #758 it had nowhere
			// to put it, so a trace never said whether its answer held up.
			if scoreSpan != "" {
				val := 0.0
				if v.Passed {
					val = 1
				}
				if sErr := runlog.AppendScore(spanEv.RunID, spanEv.SpanID, runlog.Score{
					Name: "oracle", Value: val, Comment: v.Detail, Source: src,
				}); sErr != nil {
					// Reported, never fatal: the verification itself is the
					// work, and losing its attribution must not fail it.
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("span score: "+sErr.Error()))
				} else {
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("scored span "+scoreSpan))
					// The exact id, never the caller's prefix: the run log was
					// written under one span and a prefix resolves to it only
					// by luck.
					replayTrustRun(spanEv.SpanID, v.Passed)
				}
			}

			status := cortexStyle.Render("PASS")
			if !v.Passed {
				status = "FAIL"
			}
			fmt.Fprintf(stdout, "\n  %s  %s\n", status, dimStyle.Render(src))
			if v.Detail != "" {
				fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(v.Detail))
			}
			fmt.Fprintf(stdout, "  calibrated evidence  %+.3f nats\n\n", llr)
			if !v.Passed {
				os.Exit(1)
			}
			return nil
		},
	}
	verify.Flags().StringVar(&source, "source", "", "calibration source id (default: verifier:<cmd>)")
	verify.Flags().StringVar(&domain, "domain", "", "task domain")
	verify.Flags().StringVar(&taskText, "task", "", "the task this answer was for, so two tasks sharing an answer stay two examples")
	verify.Flags().StringVar(&candidateFile, "candidate", "", "file holding the answer to verify (for {file}/{answer})")
	verify.Flags().StringVar(&record, "record", "", "train calibration with the true outcome: correct|incorrect")
	verify.Flags().StringVar(&scoreRun, "run", "", "run holding the span to score (default: newest)")
	verify.Flags().StringVar(&scoreSpan, "span", "", "span this verdict judges, so hyctl trace view can show it")
	verify.Flags().StringVar(&enumKey, "enum", "", "routing enum this verdict judges (default: read from --span)")
	verify.Flags().IntVar(&tierNum, "tier", 0, "tier this verdict judges (default: read from --span)")
	cmd.AddCommand(verify, cmdOracleGround())
	return cmd
}

// cmdMCP is the local MCP accountability ledger + policy gate.
func cmdMCP() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Record and gate what agents touch, and serve hydra's checks to them over MCP",
	}

	// check: evaluate the policy for an access and record the decision.
	var chkAgent, chkResource, chkAction, policyPath, chkParams, chkContent, chkClassification string
	check := &cobra.Command{
		Use:   "check <tool>",
		Short: "Evaluate the policy for a tool/resource access and record it",
		Long: "Evaluate the policy for a tool/resource access and record it.\n\n" +
			"Exit codes: 0 allow, 3 deny, 4 ask. Ask is permission withheld pending a\n" +
			"human, not a refusal, so it gets its own code rather than reading as either.",
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			pol, err := ledger.LoadPolicy(policyPath)
			if err != nil {
				return err
			}
			action, err := ledger.ParseAction(chkAction)
			if err != nil {
				return fmt.Errorf("--action: %w", err)
			}
			var params map[string]any
			if chkParams != "" {
				if params, err = ledger.DecodeParams(chkParams); err != nil {
					return fmt.Errorf("--params: %w", err)
				}
			}
			// Explicit --classification and --content-derived PII both take
			// priority; only fall back to the MCP registry's view of this
			// tool's server when the caller supplied neither. Auto-derived
			// the same way policy.ContainsPII already derives "pii" from
			// --content, this is that same mechanism, for MCP server risk.
			classification := chkClassification
			if classification == "" && chkContent == "" {
				if c, ok := mcpregistry.ClassificationForTool(args[0]); ok {
					classification = c
				} else if priorEvents, loadErr := ledger.Load(ledger.DefaultPath()); loadErr == nil {
					// Lower priority than a registry-derived classification,
					// a confirmed quarantine/flag is a stronger claim than
					// "this server hasn't done this before on this machine".
					if c, ok := mcpregistry.BehaviorClassification(priorEvents, args[0], action); ok {
						classification = c
					}
				}
			}
			decision, checkErr := ledger.Check(ledger.DefaultPath(), pol, ledger.CheckRequest{
				Agent: chkAgent, Tool: args[0], Resource: chkResource, Action: action,
				Params: params, Classification: classification, Content: chkContent,
			})
			// Report the decision before any error: a Deny that failed to write
			// to the ledger is still a Deny, and callers gate on exit 3.
			if decision != "" {
				// tool+"/"+resource used to read as one run-together path when
				// resource was itself absolute (e.g. "shell//bin/rm -rf /"),
				// "->" can't collide with path syntax the way "/" does (#464).
				fmt.Fprintf(stdout, "  %s  %s %s -> %s (%s)\n", strings.ToUpper(string(decision)),
					chkAgent, args[0], chkResource, action)
			}
			if checkErr != nil {
				fmt.Fprintf(stderr, "  ledger error: %v\n", checkErr)
			}
			// Gate on "not Allow", as ledger.Check's own doc requires: Ask
			// withholds permission too, and exiting 0 made it indistinguishable
			// from approval to the script this exit code exists for (#1160).
			if decision != ledger.Allow {
				if decision == ledger.Ask {
					os.Exit(4) // waiting on a human, see `hyctl ask`
				}
				os.Exit(3)
			}
			return checkErr
		},
	}
	check.Flags().StringVar(&chkAgent, "agent", "", "agent making the access")
	check.Flags().StringVar(&chkResource, "resource", "", "resource being accessed")
	check.Flags().StringVar(&chkAction, "action", "read", "read|write|exec|network")
	check.Flags().StringVar(&policyPath, "policy", ledger.DefaultPolicyPath(), "path to the access policy JSON")
	check.Flags().StringVar(&chkParams, "params", "", "JSON object of invocation parameters; hashed and bound to the recorded decision")
	check.Flags().StringVar(&chkContent, "content", "", "raw content being accessed; scanned for PII to auto-derive --classification if unset")
	check.Flags().StringVar(&chkClassification, "classification", "", "explicit data-sensitivity tag (e.g. pii); overrides --content detection")

	// record: append an event directly (for external tools reporting access).
	var recAgent, recTool, recResource, recAction, recDecision, recParams, recClassification string
	record := &cobra.Command{
		Use:   "record",
		Short: "Append an access event to the ledger",
		RunE: func(_ *cobra.Command, _ []string) error {
			action, err := ledger.ParseAction(recAction)
			if err != nil {
				return fmt.Errorf("--action: %w", err)
			}
			decision, err := ledger.ParseDecision(recDecision)
			if err != nil {
				return fmt.Errorf("--decision: %w", err)
			}
			if recTool == "" {
				return fmt.Errorf("--tool is required")
			}
			if recAgent == "" {
				return fmt.Errorf("--agent is required")
			}
			// Bind whenever --params was supplied, including "{}", so this
			// agrees with `check`, whose binding keys off a non-nil map.
			var hash string
			if recParams != "" {
				params, err := ledger.DecodeParams(recParams)
				if err != nil {
					return fmt.Errorf("--params: %w", err)
				}
				if params != nil {
					if hash, err = ledger.HashParams(params); err != nil {
						return err
					}
				}
			}
			return ledger.Record(ledger.DefaultPath(), ledger.Event{
				Agent: recAgent, Tool: recTool, Resource: recResource,
				Action: action, Decision: decision,
				ParametersHash: hash, Classification: ledger.NormalizeClassification(recClassification),
			})
		},
	}
	record.Flags().StringVar(&recAgent, "agent", "", "agent")
	record.Flags().StringVar(&recTool, "tool", "", "tool")
	record.Flags().StringVar(&recResource, "resource", "", "resource")
	record.Flags().StringVar(&recAction, "action", "read", "read|write|exec|network")
	record.Flags().StringVar(&recDecision, "decision", "allow", "allow|deny|ask")
	record.Flags().StringVar(&recParams, "params", "", "JSON object of invocation parameters; hashed and bound to the recorded event")
	record.Flags().StringVar(&recClassification, "classification", "", "data-sensitivity tag (e.g. pii)")

	// verify: re-check execution-time params against the recorded approval.
	var verResource, verParams string
	var verAnyResource bool
	verify := &cobra.Command{
		Use:   "verify <tool>",
		Short: "Verify execution-time parameters against the hash bound at approval",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			// An empty tool would match an approval recorded for a different
			// tool entirely, so require it explicitly.
			tool := strings.TrimSpace(args[0])
			if tool == "" {
				return fmt.Errorf("tool argument is required")
			}
			if strings.TrimSpace(verResource) == "" && !verAnyResource {
				return fmt.Errorf("--resource is required (the hash covers parameters only, " +
					"so the approval's resource must be matched explicitly); pass --any-resource to override")
			}
			params, err := ledger.DecodeParams(verParams)
			if err != nil {
				return fmt.Errorf("--params: %w", err)
			}
			events, skipped, err := ledger.LoadCounted(ledger.DefaultPath())
			if err != nil {
				return err
			}
			if skipped > 0 {
				fmt.Fprintf(stderr, "  warning: %d unparseable ledger line(s) skipped, "+
					"verification may be against an older approval\n", skipped)
			}
			approval, ok := ledger.LatestBound(events, tool, verResource)
			if !ok {
				return fmt.Errorf("no allowed, parameter-bound ledger event for %s -> %s, nothing to verify against", tool, verResource)
			}

			// A parameters_hash read straight off disk proves nothing if the
			// ledger itself was edited after recording, comparing against it
			// verbatim previously reported MATCH even on a hand-tampered hash.
			// `verify-chain` already recomputes and links every chained event;
			// compose it here so a broken chain refuses the approval instead of
			// silently trusting it (#500). Approvals that predate hash-chaining
			// (Hash == "") were never protected either way, so leave them as-is.
			var chain ledger.ChainResult
			if approval.Hash != "" {
				if chain, err = ledger.VerifyChain(ledger.DefaultPath()); err != nil {
					return err
				}
				if !chain.Intact {
					fmt.Fprintf(stdout, "  %s  ledger hash chain is broken (event index %d), the recorded "+
						"approval cannot be trusted; refusing to verify against it. Run `hyctl mcp verify-chain` for details.\n",
						strings.ToUpper(string(ledger.Deny)), chain.BrokenAt)
					os.Exit(3)
				}
			}

			match, err := ledger.VerifyParams(params, approval.ParametersHash)
			if err != nil {
				return err
			}
			// Name the matched approval explicitly: the hash covers the
			// parameters only, so the operator must be able to see which
			// tool/resource the approval was actually recorded for.
			target := fmt.Sprintf("%s -> %s at %s", approval.Tool, approval.Resource, approval.TS)
			if !match {
				fmt.Fprintf(stdout, "  %s  parameters do NOT match the approval for %s\n",
					strings.ToUpper(string(ledger.Deny)), target)
				os.Exit(3) // non-zero so callers can gate on it
			}
			fmt.Fprintf(stdout, "  MATCH  parameters match the approval for %s\n", target)
			// The walk proves no event was edited; the anchor is what proves none
			// was deleted from the end. Without one this MATCH is weaker than one
			// verified against a provably complete log, and said so nowhere (#1169).
			switch {
			case chain.AnchorMissing:
				fmt.Fprintln(stdout, "         caveat: the ledger chain anchor is missing, so deletion from "+
					"the end cannot be ruled out. Run `hyctl mcp verify-chain`.")
			case chain.AnchorStale:
				fmt.Fprintln(stdout, "         caveat: the ledger chain anchor is stale, it names an earlier "+
					"event than the last one. Run `hyctl mcp verify-chain`.")
			}
			return nil
		},
	}
	verify.Flags().StringVar(&verResource, "resource", "", "resource the approval was recorded for (required)")
	verify.Flags().BoolVar(&verAnyResource, "any-resource", false, "match an approval for any resource of this tool (weaker: the hash does not cover the resource)")
	verify.Flags().StringVar(&verParams, "params", "", "JSON object of the parameters about to execute (required)")
	_ = verify.MarkFlagRequired("params")

	// log: list events, optionally filtered.
	var logAgent string
	var logWithheld bool
	logCmd := &cobra.Command{
		Use:   "log",
		Short: "List ledger events (newest last)",
		RunE: func(_ *cobra.Command, _ []string) error {
			events, err := ledger.Load(ledger.DefaultPath())
			if err != nil {
				return err
			}
			events = ledger.Filter(events, logAgent, logWithheld)
			if len(events) == 0 {
				fmt.Fprintln(stdout, "  (no matching ledger events)")
				return nil
			}
			for _, e := range events {
				// Same "->" separator as `mcp check` (#464), a "/" read as
				// one run-together path when the resource was itself absolute.
				line := fmt.Sprintf("  %s  %-6s  %-12s %s -> %s %s", e.TS, strings.ToUpper(string(e.Decision)),
					util.SafeTerminal(e.Agent), util.SafeTerminal(e.Tool), util.SafeTerminal(e.Resource),
					dimStyle.Render(string(e.Action)))
				// Without this a pii-classified network egress rendered
				// byte-identically to an ordinary allow (#1169).
				if e.Classification != "" {
					line += dimStyle.Render(fmt.Sprintf("  [%s]", util.SafeTerminal(e.Classification)))
				}
				if e.Flagged {
					line += dimStyle.Render(fmt.Sprintf("  [flagged: %s]", util.SafeTerminal(e.FlagReason)))
				}
				fmt.Fprintln(stdout, line)
			}
			return nil
		},
	}
	logCmd.Flags().StringVar(&logAgent, "agent", "", "filter to one agent")
	logCmd.Flags().BoolVar(&logWithheld, "denied", false, "only show withheld accesses (deny and ask)")

	// report: aggregate summary.
	var repJSON bool
	report := &cobra.Command{
		Use:   "report",
		Short: "Accountability summary: allowed/denied, by agent and tool",
		RunE: func(_ *cobra.Command, _ []string) error {
			events, err := ledger.Load(ledger.DefaultPath())
			if err != nil {
				return err
			}
			s := ledger.Summarize(events)
			if repJSON {
				return json.NewEncoder(os.Stdout).Encode(s)
			}
			fmt.Fprintf(stdout, "\n  ledger events   %d  (%d allowed · %d denied · %d ask · %d flagged)\n",
				s.Total, s.Allowed, s.Denied, s.Asked, s.Flagged)
			if len(s.ByAgent) > 0 {
				fmt.Fprintln(stdout, "  by agent:")
				for _, kc := range ledger.SortedCounts(s.ByAgent) {
					fmt.Fprintf(stdout, "    %-20s %d\n", kc.Key, kc.Count)
				}
			}
			if len(s.ByTool) > 0 {
				fmt.Fprintln(stdout, "  by tool:")
				for _, kc := range ledger.SortedCounts(s.ByTool) {
					fmt.Fprintf(stdout, "    %-20s %d\n", kc.Key, kc.Count)
				}
			}
			fmt.Fprintln(stdout)
			return nil
		},
	}
	report.Flags().BoolVar(&repJSON, "json", false, "machine-readable JSON output")

	// verify-chain: confirm the ledger's hash chain hasn't been tampered with.
	var chainJSON bool
	verifyChain := &cobra.Command{
		Use:   "verify-chain",
		Short: "Confirm the ledger's hash chain is intact (tamper-evidence)",
		RunE: func(_ *cobra.Command, _ []string) error {
			res, err := ledger.VerifyChain(ledger.DefaultPath())
			if err != nil {
				return err
			}
			if chainJSON {
				return json.NewEncoder(os.Stdout).Encode(res)
			}
			// Each failure mode is a different claim and gets its own words.
			// "Broken at index N" is meaningless for a truncation, where every
			// surviving event verifies and the missing ones left no gap.
			switch {
			case res.Truncated:
				fmt.Fprintf(stdout, "  %s  ledger TRUNCATED, the chain anchor names an event that is no longer "+
					"in the log, so records were deleted from the end\n", strings.ToUpper(string(ledger.Deny)))
				os.Exit(3)
			case !res.Intact:
				fmt.Fprintf(stdout, "  %s  chain broken at event index %d, the ledger was modified after recording\n",
					strings.ToUpper(string(ledger.Deny)), res.BrokenAt)
				os.Exit(3)
			case res.AnchorMissing:
				fmt.Fprintf(stdout, "  %s  %d chained event(s) all verify, but the chain anchor (%s) is missing, "+
					"deletion from the end cannot be ruled out\n",
					warnStyle.Render("WARN"), res.Chained, filepath.Base(ledger.DefaultPath())+".chainhash")
			case res.AnchorStale:
				fmt.Fprintf(stdout, "  %s  chain intact, %d chained event(s); the anchor lags the log "+
					"(a dropped anchor write, not a deletion)\n", okStyle.Render("OK"), res.Chained)
			default:
				fmt.Fprintf(stdout, "  %s  chain intact, %d chained event(s), %d unchained (pre-dates this feature)\n",
					okStyle.Render("OK"), res.Chained, res.Unchained)
			}
			return nil
		},
	}
	verifyChain.Flags().BoolVar(&chainJSON, "json", false, "machine-readable JSON output")

	cmd.AddCommand(check, record, verify, logCmd, report, verifyChain, cmdMCPRegistry(), cmdMCPServe())
	return cmd
}

// cmdMCPRegistry is the Phase 1 CLI wedge: identity-only sync of the
// official MCP registry, a scan of what's installed on this machine, and an
// audit that resolves one against the other. No trust scoring yet.
func cmdMCPRegistry() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry",
		Short: "Sync the official MCP registry and audit what's installed on this machine",
	}

	sync := &cobra.Command{
		Use:   "sync",
		Short: "Pull server metadata from the official MCP registry into a local cache",
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(stdout, "  syncing the official MCP registry, about 95,000 servers over 950 pages, this takes around 25 minutes...")
			n, err := mcpregistry.Sync(cmd.Context(), func(page, soFar int) {
				fmt.Fprintf(stdout, "\r  page %-4d  %d servers so far...", page, soFar)
			})
			fmt.Fprintln(stdout)
			if err != nil && n > 0 {
				fmt.Fprintf(stdout, "  saved %d servers before the sync stopped; run sync again for the rest\n", n)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  synced %d servers from the official MCP registry\n", n)
			return nil
		},
	}

	var scanJSON bool
	scanCmd := &cobra.Command{
		Use:   "scan",
		Short: "List MCP servers installed across this machine's clients",
		RunE: func(_ *cobra.Command, _ []string) error {
			cwd, _ := os.Getwd()
			installed := mcpregistry.Scan(cwd)
			if scanJSON {
				return json.NewEncoder(os.Stdout).Encode(installed)
			}
			if len(installed) == 0 {
				fmt.Fprintln(stdout, "  no MCP servers found on this machine")
				return nil
			}
			for _, s := range installed {
				fmt.Fprintf(stdout, "  %-16s %-8s %s\n", s.Client, s.Scope, s.Name)
			}
			return nil
		},
	}
	scanCmd.Flags().BoolVar(&scanJSON, "json", false, "machine-readable JSON output")

	var auditJSON bool
	audit := &cobra.Command{
		Use:   "audit",
		Short: "Resolve installed MCP servers against the synced registry and score them",
		Long: "Tool descriptions are checked only for a server with a saved tools/list result at\n" +
			"$HYDRA_HOME/mcp_tools/<server>.json, shaped {\"tools\": [...]}. Audit never starts a\n" +
			"server to ask for one. A changed tool sends a trusted server back to provisional.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cwd, _ := os.Getwd()
			rpt, err := mcpregistry.Audit(cmd.Context(), cwd)
			if err != nil {
				return err
			}
			if auditJSON {
				return json.NewEncoder(os.Stdout).Encode(rpt)
			}
			if rpt.RegistrySync.IsZero() {
				fmt.Fprintln(stdout, "  registry never synced, run `hyctl mcp registry sync` first for verification")
			}
			if len(rpt.Entries) == 0 {
				fmt.Fprintln(stdout, "  no MCP servers found on this machine")
				return nil
			}
			for _, e := range rpt.Entries {
				status := strings.ToUpper(string(e.Status))
				if e.Status == mcpregistry.StatusVerified {
					status = okStyle.Render(status)
				} else {
					status = warnStyle.Render(status)
				}
				fmt.Fprintf(stdout, "  %-9s %-16s %-8s %s\n", status, e.Client, e.Scope, e.Name)
				if e.Score != nil {
					fmt.Fprintf(stdout, "             score %-20s state %-12s confidence %s\n",
						mcpregistry.FormatScore(*e.Score), e.LifecycleState, mcpregistry.FormatConfidence(e.Score.Confidence))
					// Unchecked categories print too, or a neutral baseline reads as evidence (#1170).
					for _, cat := range e.Score.Categories() {
						for _, sig := range cat.Signals {
							if sig.Detail != "" {
								printAuditDetail(cat.Name, dimStyle.Render(sig.Detail))
							}
						}
						if !cat.Evaluated() {
							printAuditDetail(cat.Name, warnStyle.Render("not checked, scored at the neutral baseline"))
						}
					}
				} else if e.NearestMatch != "" && mcpregistry.IsNearMiss(e.Package, e.NearestDist) {
					note := fmt.Sprintf("nearest known identifier: %q (%d edits away), verify this isn't a typosquat",
						e.NearestMatch, e.NearestDist)
					fmt.Fprintf(stdout, "             %s\n", dimStyle.Render(note))
				}
				printToolReport(e)
			}
			return nil
		},
	}
	audit.Flags().BoolVar(&auditJSON, "json", false, "machine-readable JSON output")

	var exportOut string
	export := &cobra.Command{
		Use:   "export",
		Short: "Render every audited server into a static index.html/index.json (no hosting or publishing)",
		Long: "Writes index.json and index.html to --out, covering only the servers this machine has\n" +
			"audited via `hyctl mcp registry audit`, not the full synced registry. This produces static\n" +
			"files only; it does not publish, host, or deploy anything anywhere.",
		RunE: func(_ *cobra.Command, _ []string) error {
			n, err := mcpregistry.ExportDirectory(exportOut)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  wrote %d server(s) to %s/index.html and %s/index.json\n", n, exportOut, exportOut)
			return nil
		},
	}
	export.Flags().StringVar(&exportOut, "out", "mcp-directory", "output directory for index.html/index.json")

	var backtestJSON bool
	backtest := &cobra.Command{
		Use:   "backtest",
		Short: "Validate the scoring pipeline against known real MCP-security incidents",
		Long: "Checks whether the live pipeline still catches the documented real incidents that\n" +
			"justified building it, the gate this repo's design doc names before a public directory\n" +
			"(Phase 3) can go live. Re-run before any launch decision; this is a point-in-time proof,\n" +
			"not a permanent guarantee.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			known := mcpregistry.Backtest(cmd.Context())
			typo := mcpregistry.BacktestTyposquat()
			if backtestJSON {
				return json.NewEncoder(os.Stdout).Encode(map[string]any{"known_incidents": known, "typosquat_pairs": typo})
			}
			allPassed := true
			fmt.Fprintln(stdout, "  known-vulnerability match (live OSV.dev check):")
			for _, r := range known {
				status := okStyle.Render("CAUGHT")
				if !r.Caught {
					status = warnStyle.Render("MISSED")
					allPassed = false
				}
				fmt.Fprintf(stdout, "    %-8s %s\n", status, r.Incident.Name)
				fmt.Fprintf(stdout, "             %s\n", dimStyle.Render(r.Incident.Description))
				if r.Detail != "" {
					fmt.Fprintf(stdout, "             %s\n", dimStyle.Render(r.Detail))
				}
			}
			fmt.Fprintln(stdout, "  typosquat detector (constructed pairs, not a live-registry probe):")
			for _, r := range typo {
				status := okStyle.Render("CAUGHT")
				if !r.Detected {
					status = warnStyle.Render("MISSED")
					allPassed = false
				}
				fmt.Fprintf(stdout, "    %-8s %s vs %s (%d edits)\n", status, r.Pair.Registered, r.Pair.Typosquat, r.Distance)
			}
			if !allPassed {
				fmt.Fprintln(stdout, "\n  backtest FAILED, do not treat the pipeline as launch-ready")
				os.Exit(1)
			}
			fmt.Fprintln(stdout, "\n  backtest passed")
			return nil
		},
	}
	backtest.Flags().BoolVar(&backtestJSON, "json", false, "machine-readable JSON output")

	var listJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List every MCP server this machine has audited, by trust score",
		RunE: func(_ *cobra.Command, _ []string) error {
			entries, err := mcpregistry.Directory()
			if err != nil {
				return err
			}
			if listJSON {
				return json.NewEncoder(os.Stdout).Encode(entries)
			}
			if len(entries) == 0 {
				// Nothing resolves before a sync, so audit alone would still list nothing.
				next := "`hyctl mcp registry audit`"
				if !mcpregistry.Synced() {
					next = "`hyctl mcp registry sync`, then " + next
				}
				fmt.Fprintf(stdout, "  no audited servers yet, run %s first\n", next)
				return nil
			}
			header := fmt.Sprintf("%-40s %-12s %6s  %-12s %s", "SERVER", "STATE", "SCORE", "CONFIDENCE", "CHECKED")
			fmt.Fprintf(stdout, "\n  %s\n", header)
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", len(header)))
			for _, e := range entries {
				state := string(e.LifecycleState)
				switch e.LifecycleState {
				case mcpregistry.StateTrusted:
					state = okStyle.Render(state)
				case mcpregistry.StateFlagged, mcpregistry.StateQuarantined, mcpregistry.StateDelisted:
					state = warnStyle.Render(state)
				}
				checked, total := e.Score.CheckedCategories()
				fmt.Fprintf(stdout, "  %-40.40s %-12s %6s  %-12s %d of %d\n", e.Name, state,
					mcpregistry.FormatScore(e.Score),
					mcpregistry.FormatConfidence(e.Score.Confidence),
					checked, total)
			}
			fmt.Fprintln(stdout)
			return nil
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "machine-readable JSON output")

	clear := &cobra.Command{
		Use:   "clear <server>",
		Short: "Clear a quarantined server back to provisional (false-positive recovery)",
		Long: "Quarantine has no automatic way out by design, an audit run must not un-condemn a\n" +
			"server on its own. This is the manual path the automaton documents, for a server\n" +
			"that was quarantined in error. The cooldown clock resets, so a cleared server\n" +
			"re-earns trust rather than being handed it back.",
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			state, err := mcpregistry.Clear(args[0], time.Now().UTC())
			if errors.Is(err, mcpregistry.ErrNotQuarantined) {
				return fmt.Errorf("%s is %s, not quarantined, nothing to clear", args[0], state)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  %s  %s -> %s\n", okStyle.Render("CLEARED"), args[0], state)
			return nil
		},
	}

	cmd.AddCommand(sync, scanCmd, audit, export, backtest, list, clear)
	return cmd
}

// cmdSecurity is the security posture dashboard: ledger accountability,
// per-head risk, and a short list of honest checks, never a manufactured
// score, only what's actually configured and observed.
func cmdSecurity() *cobra.Command {
	var jsonOut, csvOut, execOut, attestOut, whyOut, advisories bool
	cmd := &cobra.Command{
		Use:   "security",
		Short: "What the agents on this machine did, and whether you need to act",
		RunE: func(cmd *cobra.Command, _ []string) error {
			heads := probe.Run(cmd.Context()).Heads
			// Scanned here rather than inside Build: it is network work, and
			// this is the command whose job is to go and look (#923).
			servers := probe.ScanLocalServers(cmd.Context(), heads)
			// Opt-in, because this is the only part of the report that leaves
			// the machine, and it names the versions running here (#925).
			if advisories {
				servers = probe.LookupAdvisories(cmd.Context(), servers)
			}
			rep, err := security.BuildWith(heads, servers)
			if err != nil {
				return err
			}
			// Probed here, not in Build: the probe starts a process.
			rep.Checks = append(rep.Checks, security.OfflineCheck(sandbox.NetworkIsolation()))
			switch {
			case jsonOut:
				return json.NewEncoder(os.Stdout).Encode(rep)
			case attestOut:
				return json.NewEncoder(os.Stdout).Encode(rep.Attestation)
			case execOut:
				fmt.Fprint(stdout, security.ExecutiveSummary(rep.Attestation))
				return nil
			case csvOut:
				return securityCSV(stdout, rep)
			default:
				printSecurityReport(rep, whyOut)
				return nil
			}
		},
	}
	cmd.Flags().BoolVar(&whyOut, "why", false, "full detail: coverage, controls, policy, exposure, threats, and the risk register")
	cmd.Flags().BoolVar(&advisories, "advisories", false, "ask OSV about the local model server versions found (the only check that leaves this machine)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	cmd.Flags().BoolVar(&csvOut, "csv", false, "one row per OWASP LLM Top-10 category (id,edition,name,status,gap_age_days,detail)")
	cmd.Flags().BoolVar(&execOut, "exec", false, "executive summary: the verdict, open risk by severity, and framework exposure")
	cmd.Flags().BoolVar(&attestOut, "attest", false, "checkable attestation: posture, evidence state, rules in force, and a digest")
	cmd.AddCommand(cmdSecurityTrifecta(), cmdSecurityRecord(), cmdSecurityAccept())
	return cmd
}

func cmdSecurityRecord() *cobra.Command {
	return &cobra.Command{
		Use:   "record",
		Short: "Save today's coverage and a fingerprint of each model not seen before",
		Long: "hyctl security only reads. This saves what it compares against: one coverage point for\n" +
			"the trend and gap ages, and a fingerprint for each agent binary or local model that has\n" +
			"none. A binary that changed is not touched, see hyctl security accept. Fit for a daily job.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			added, rep, err := security.Record(probe.Run(cmd.Context()).Heads)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  %s  coverage %.0f%%, %d new fingerprint(s)\n",
				okStyle.Render("RECORDED"), rep.Coverage.PercentCovered, added)
			for _, b := range rep.SupplyChain.Binaries {
				if b.Changed {
					fmt.Fprintf(stdout, "  %s  %s changed and is not accepted\n", warnStyle.Render("CHANGED"), util.SafeTerminal(b.HeadID))
				}
			}
			return nil
		},
	}
}

func cmdSecurityAccept() *cobra.Command {
	return &cobra.Command{
		Use:   "accept <model>...",
		Short: "Accept a changed agent binary or local model as the one to compare against",
		Long: "A changed binary is reported until you accept it. An upgrade and a swap look the same to\n" +
			"hydra, so make sure it was an upgrade first.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			heads := probe.Run(cmd.Context()).Heads
			for _, id := range args {
				b, err := security.AcceptHead(heads, id)
				if err != nil {
					return err
				}
				was := "no fingerprint before"
				if b.Changed {
					was = "was " + shortHash(b.Previous)
				} else if !b.New {
					was = "unchanged"
				}
				fmt.Fprintf(stdout, "  %s  %s %s (%s)\n", okStyle.Render("ACCEPTED"),
					util.SafeTerminal(id), shortHash(b.SHA256), was)
			}
			return nil
		},
	}
}

func shortHash(s string) string { return util.SafeTerminal(s[:min(len(s), 19)]) }

func cmdSecurityTrifecta() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "trifecta",
		Short: "Private data, untrusted content, and egress: which dispatches had all three",
		Long: "The lethal trifecta. Any one capability is fine; all three at once is what turns a " +
			"poisoned input into exfiltration with no software vulnerability involved. Counted per " +
			"dispatch, from the provenance the egress gate records.",
		RunE: func(_ *cobra.Command, _ []string) error {
			events, err := ledger.Load(ledger.DefaultPath())
			if err != nil {
				return err
			}
			t := security.AssessTrifecta(events)
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(t)
			}
			printTrifecta(t)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

func printTrifecta(t security.Trifecta) {
	fmt.Fprintln(stdout)
	if !t.HasData {
		fmt.Fprintln(stdout, "  "+dimStyle.Render(
			"No dispatch has recorded provenance yet. Run something through `hyctl dispatch` first;"))
		fmt.Fprintln(stdout, "  "+dimStyle.Render(
			"events written before the egress gate shipped carry none, and are not counted."))
		fmt.Fprintln(stdout)
		return
	}

	// The headline is exposure, not presence. A trifecta the gate refused is
	// the control working, and reporting it as a finding trains people to
	// ignore the number.
	switch {
	case t.Exposed() > 0:
		fmt.Fprintf(stdout, "  %s  %s\n", cortexStyle.Render("LETHAL TRIFECTA"),
			warnStyle.Render(fmt.Sprintf("%d dispatch(es) had all three legs and were not stopped", t.Exposed())))
	case t.AllThree > 0:
		fmt.Fprintf(stdout, "  %s  %s\n", cortexStyle.Render("LETHAL TRIFECTA"),
			okStyle.Render(fmt.Sprintf("%d dispatch(es) had all three legs, all refused", t.AllThree)))
	default:
		fmt.Fprintf(stdout, "  %s  %s\n", cortexStyle.Render("LETHAL TRIFECTA"),
			okStyle.Render("no dispatch carried all three legs"))
	}
	fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("  over %d dispatch(es) with recorded provenance", t.Evaluated)))
	fmt.Fprintln(stdout)

	leg := func(label, detail string, l security.TrifectaLeg) {
		fmt.Fprintf(stdout, "  %-20s %s\n", cortexStyle.Render(label),
			dimStyle.Render(fmt.Sprintf("%d dispatch(es), %s", l.Dispatches, detail)))
		for _, it := range l.Top {
			fmt.Fprintf(stdout, "      %-44s %s\n", truncateMiddle(it.Name, 44),
				dimStyle.Render(fmt.Sprintf("%d", it.Count)))
		}
	}
	leg("private data", "read local files or environment", t.PrivateData)
	leg("untrusted content", "ingested content Hydra did not author", t.Untrusted)
	leg("external comms", "reached a head that leaves the machine", t.External)

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+t.Caveat))
	fmt.Fprintln(stdout)
}

// securityCSV emits the coverage table as one row per finding, the same
// shape GitHub's and AWS Security Hub's security-overview CSV exports use,
// so it can be dropped straight into a tracker or spreadsheet.
// An edition column rather than a bare id: only LLM01 and LLM02 keep their
// number across editions, so a tracker keyed on "LLM06" alone silently follows
// whatever entry takes that slot next (#748).
func securityCSV(w io.Writer, r *security.Report) error {
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"id", "edition", "name", "status", "gap_age_days", "detail"}); err != nil {
		return err
	}
	for _, c := range r.Coverage.Categories {
		if c.Status == security.NotApplicable {
			continue
		}
		if err := cw.Write([]string{
			c.ID, r.Coverage.Edition, c.Name, string(c.Status), strconv.Itoa(c.GapAgeDays), c.Detail,
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// printSecurityReport answers one question by default, what did the agents
// on this machine do, and can the record be trusted, and everything else
// only under --why. Nine analyses printed unconditionally is an engineer's
// dashboard, not an answer.
func printSecurityReport(r *security.Report, why bool) {
	fmt.Fprintln(stdout)
	printVerdict(r)
	printIncidents(r)
	printEvidenceState(r)
	printBoundary(r)

	if !why {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, dimStyle.Render("  hyctl security --why    coverage, controls, policy, exposure, risk register"))
		fmt.Fprintln(stdout, dimStyle.Render("  hyctl security --json   machine-readable"))
		fmt.Fprintln(stdout)
		return
	}

	printRegister(r)

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("=", 48)))
	fmt.Fprintln(stdout, dimStyle.Render("  detail"))
	printCoverageHeadline(r)
	printAgenticCoverage(r)

	if !r.HasData {
		fmt.Fprintln(stdout, dimStyle.Render("  no ledger events yet, nothing has dispatched through hyctl on this machine"))
	} else {
		fmt.Fprintf(stdout, "  %s  %d  (%d allowed · %d denied · %d ask · %d flagged)\n",
			cortexStyle.Render("ledger events"), r.Ledger.Total, r.Ledger.Allowed,
			r.Ledger.Denied, r.Ledger.Asked, r.Ledger.Flagged)
	}

	if len(r.ByHead) > 0 {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
		fmt.Fprintf(stdout, "  %-24s %8s %8s\n", "HEAD", "DENIED", "FLAGGED")
		fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
		for _, h := range r.ByHead {
			fmt.Fprintf(stdout, "  %-24.24s %8d %8d\n", util.SafeTerminal(h.Head), h.Denied, h.Flagged)
		}
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	fmt.Fprintln(stdout, "  checks:")
	for _, c := range r.Checks {
		status := c.Status
		if strings.Contains(strings.ToLower(status), "broken") {
			status = warnStyle.Render(status)
		} else if status == "intact" || strings.HasSuffix(status, "refusal(s)") {
			status = okStyle.Render(status)
		}
		fmt.Fprintf(stdout, "    %-26s %s\n", c.Name, status)
		fmt.Fprintln(stdout, dimStyle.Render("      "+util.SafeTerminal(c.Detail)))
	}

	printControls(r)
	printPolicyAudit(r)
	printExposures(r)
	printThreats(r)

	if len(r.Actions) > 0 {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
		fmt.Fprintln(stdout, warnStyle.Render("  action queue (next hardening backlog, most urgent first):"))
		for _, a := range r.Actions {
			age := ""
			if a.AgeDays > 0 {
				age = dimStyle.Render(fmt.Sprintf(" · %dd", a.AgeDays))
			}
			fmt.Fprintf(stdout, "    %s %s%s, %s\n", actionPriorityTag(a.Priority),
				util.SafeTerminal(a.Title), age, util.SafeTerminal(a.Detail))
		}
	}
	fmt.Fprintln(stdout)
}

// printVerdict is the single line a CISO reads, plus the condition that
// produced it. Never a blended score, a state with its trigger named.
func printVerdict(r *security.Report) {
	p := r.Posture
	label := okStyle.Render("OK")
	switch p.Verdict {
	case security.VerdictActNow:
		label = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196")).Render("ACT NOW")
	case security.VerdictAttention:
		label = warnStyle.Render("ATTENTION")
	}
	fmt.Fprintf(stdout, "  %s  %s\n", cortexStyle.Render("VERDICT"), label)
	// The trigger quotes an incident narrative, which carries an attacker's
	// own tool name, the one line on this screen most worth forging.
	fmt.Fprintln(stdout, dimStyle.Render("    "+util.SafeTerminal(p.Trigger)))
	// Stages of the incident the verdict quotes, so the shape of the attack
	// rides with the sentence instead of being repeated under it.
	if in, ok := citedIncident(r); ok {
		fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("    %s · %s → %s · %d event(s) · likelihood %d × impact %d",
			stagesText(in.Stages), shortTS(in.Start), shortTS(in.End), len(in.Events), in.Likelihood, in.Impact)))
	}
	if len(p.Because) > 1 {
		fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("    +%d more condition(s) below", len(p.Because)-1)))
	}
	if p.Verdict == security.VerdictOK {
		fmt.Fprintln(stdout, dimStyle.Render("    checked: "+strings.Join(p.Checked, ", ")))
	}
}

// printEvidenceState is the second half of the developer's question: not just
// what happened, but whether the record of it can be believed.
func printEvidenceState(r *security.Report) {
	fmt.Fprintln(stdout)
	// "0 events, intact" over a log that has never been written reads as a
	// clean bill of health. Nothing recorded is not the same as nothing wrong.
	if !r.HasData {
		fmt.Fprintln(stdout, dimStyle.Render(
			"  no ledger events yet, nothing has dispatched through hyctl on this machine,"))
		fmt.Fprintln(stdout, dimStyle.Render(
			"  so there is no record to judge and this is not a clean result"))
		return
	}
	ev := r.Attestation.Evidence
	chain := okStyle.Render("intact")
	switch {
	case ev.Truncated:
		chain = warnStyle.Render("TRUNCATED, records were deleted from the end")
	case !ev.ChainIntact:
		chain = warnStyle.Render("BROKEN, the log was modified after recording")
	case ev.Events > 0 && ev.ChainedEvents == 0:
		chain = warnStyle.Render("unverifiable, no hash chain on any record")
	case ev.AnchorMissing:
		chain = warnStyle.Render("unanchored, truncation would not be detected")
	}
	// "N blocked" alone answered "what did Hydra stop today" with half the
	// number, and the half it dropped is the half waiting on the reader.
	fmt.Fprintf(stdout, "  %s  %d blocked · %d awaiting approval · %d flagged\n",
		cortexStyle.Render("activity"), r.Ledger.Denied, r.Ledger.Asked, r.Ledger.Flagged)
	fmt.Fprintf(stdout, "  %s  %d event(s), %d hash-chained, %s\n",
		cortexStyle.Render("evidence"), ev.Events, ev.ChainedEvents, chain)
}

// printBoundary states what every number above it is a statement about. A
// verdict of OK over a machine whose heads are mostly separate programs is
// true and reads as more than it is, so the scope goes on the same screen
// rather than three flags away (#725).
func printBoundary(r *security.Report) {
	b := r.Boundary
	// Stated on every run, including this one: a reader who takes a figure
	// away has already read it, so a caveat that only appears sometimes is a
	// caveat they will meet after they needed it (#803).
	if len(b.Governed) == 0 && len(b.Opaque) == 0 {
		fmt.Fprintf(stdout, "  %s     no heads discovered, so what Hydra does not control here is unknown\n",
			cortexStyle.Render("scope"))
		fmt.Fprintln(stdout, dimStyle.Render(
			"            a CLI-agent head runs in a process Hydra does not control; run `hyctl probe`"))
		return
	}
	if b.Total() {
		fmt.Fprintf(stdout, "  %s     every head takes a request Hydra composes, so the gate sees all of it\n",
			cortexStyle.Render("scope"))
		fmt.Fprintln(stdout, dimStyle.Render(
			"            nothing here runs in a process Hydra does not control"))
		return
	}
	fmt.Fprintf(stdout, "  %s     %d of %d heads are separate programs (%s)\n",
		cortexStyle.Render("scope"), len(b.Opaque), len(b.Opaque)+len(b.Governed),
		security.HeadList(b.Opaque))
	fmt.Fprintln(stdout, dimStyle.Render(
		"            Hydra governs what it sends them, not what they read or send on their own;"))
	fmt.Fprintln(stdout, dimStyle.Render(
		"            only a local-only run keeps the whole task on this machine"))
}

// printIncidents shows correlated sequences rather than scattered rows.
// citedIncident is the incident the verdict already quotes, if any.
func citedIncident(r *security.Report) (security.Incident, bool) {
	for _, in := range r.Incidents {
		if in.Narrative != "" && strings.Contains(r.Posture.Trigger, in.Narrative) {
			return in, true
		}
	}
	return security.Incident{}, false
}

func stagesText(stages []security.Stage) string {
	out := make([]string, 0, len(stages))
	for _, s := range stages {
		out = append(out, string(s))
	}
	return strings.Join(out, " → ")
}

// printIncidents lists the incidents the verdict does NOT already quote,
// printing the cited one again puts the same sentence on screen twice.
func printIncidents(r *security.Report) {
	cited, hasCited := citedIncident(r)
	rest := make([]security.Incident, 0, len(r.Incidents))
	for _, in := range r.Incidents {
		if hasCited && in.ID == cited.ID {
			continue
		}
		rest = append(rest, in)
	}
	if len(rest) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "  %s\n", cortexStyle.Render("other incidents"))
	for _, in := range security.TopIncidents(rest, 3) {
		fmt.Fprintf(stdout, "    %s %s\n", severityTag(in.Severity), util.SafeTerminal(in.Narrative))
		fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("      %s → %s · %d event(s) · likelihood %d × impact %d",
			shortTS(in.Start), shortTS(in.End), len(in.Events), in.Likelihood, in.Impact)))
	}
	if n := len(rest); n > 3 {
		fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("    … %d more", n-3)))
	}
}

// printRegister is the governed view: what is open, how overdue, what it is
// worth, and which frameworks it bears on.
func printRegister(r *security.Report) {
	reg := r.Register
	if len(reg.Risks) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "  %s   %s\n", cortexStyle.Render("risk register"),
		dimStyle.Render(fmt.Sprintf("Σ modelled defect cost $%.0f (per-occurrence, not annualised) · %d past SLA", reg.SumDefectCostUSD, reg.Breached)))
	fmt.Fprintf(stdout, "    %-10s %-42s %-9s %8s %12s\n", "ID", "RISK", "SEVERITY", "DUE", "COST/DEFECT")
	for _, k := range topRisks(reg.Risks, 6) {
		due := dimStyle.Render(fmt.Sprintf("%dd", k.DueInDays))
		if k.Breached {
			due = warnStyle.Render(fmt.Sprintf("%dd", k.DueInDays))
		}
		fmt.Fprintf(stdout, "    %-10s %-42.42s %-9s %8s %12s\n",
			k.ID, util.SafeTerminal(k.Title), severityTag(k.Severity), due, fmt.Sprintf("$%.0f", k.DefectCostUSD))
		if len(k.Frameworks) > 0 {
			fmt.Fprintln(stdout, dimStyle.Render("               "+frameworksText(k.Frameworks)))
		}
	}
	if n := len(reg.Risks); n > 6 {
		fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("    … %d more", n-6)))
	}
}

func topRisks(rs []security.Risk, n int) []security.Risk {
	if len(rs) <= n {
		return rs
	}
	return rs[:n]
}

func frameworksText(fs []security.FrameworkRef) string {
	parts := make([]string, 0, len(fs))
	for _, f := range fs {
		parts = append(parts, f.Framework+" "+f.Control)
	}
	return strings.Join(parts, " · ")
}

func severityTag(s security.Severity) string {
	switch s {
	case security.SeverityCritical:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196")).Render("CRITICAL")
	case security.SeverityHigh:
		return warnStyle.Render("HIGH    ")
	case security.SeverityMedium:
		return dimStyle.Render("MEDIUM  ")
	default:
		return dimStyle.Render("LOW     ")
	}
}

// shortTS trims an RFC3339 stamp to the time of day for a dense table.
func shortTS(ts string) string {
	if len(ts) >= 19 {
		return ts[11:19]
	}
	return ts
}

// printControls answers "does each declared control actually run", the
// question a config file cannot answer about itself. A control that is
// configured but cannot fire reads as protection everywhere it is listed
// while doing nothing, which is worse than a control that is simply absent.
func printControls(r *security.Report) {
	if len(r.Controls) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	fmt.Fprintf(stdout, "  %s\n", cortexStyle.Render("control effectiveness"))
	for _, c := range r.Controls {
		var tag string
		switch c.Status() {
		case "inert":
			tag = warnStyle.Render("INERT  ")
		case "limited":
			tag = warnStyle.Render("LIMITED")
		case "absent":
			tag = dimStyle.Render("absent ")
		default:
			tag = okStyle.Render("active ")
		}
		// Mark rows established by reading the source rather than by
		// observation, so the reader knows which claims are evidence.
		src := ""
		if !c.Verified {
			src = dimStyle.Render(" [source-derived]")
		}
		fmt.Fprintf(stdout, "    %s %s%s\n", tag, c.Name, src)
		fmt.Fprintln(stdout, dimStyle.Render("      "+util.SafeTerminal(c.Detail)))
	}
}

// printPolicyAudit is the real policy readout: which rules fire, which never
// have, which never can, and whether the default lets everything through.
func printPolicyAudit(r *security.Report) {
	a := r.PolicyAudit
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	fmt.Fprintf(stdout, "  %s\n", cortexStyle.Render("policy audit"))

	posture := okStyle.Render("fail-closed (default deny)")
	if a.FailOpen {
		posture = warnStyle.Render("fail-open (default allow)")
	}
	fmt.Fprintf(stdout, "    %-26s %s\n", "posture", posture)

	if len(a.Rules) == 0 {
		fmt.Fprintln(stdout, dimStyle.Render("    no rules defined, nothing is scoped"))
		return
	}
	fmt.Fprintf(stdout, "    %-4s %-38s %-7s %6s  %s\n", "#", "RULE", "DECIDES", "HITS", "")
	for _, rule := range a.Rules {
		note := ""
		switch {
		case rule.ShadowedBy != nil:
			note = warnStyle.Render(fmt.Sprintf("UNREACHABLE, rule %d always matches first", *rule.ShadowedBy))
		case rule.Dead:
			note = dimStyle.Render("never matched")
		}
		fmt.Fprintf(stdout, "    %-4d %-38.38s %-7s %6d  %s\n",
			rule.Index, util.SafeTerminal(rule.Summary), rule.Decision, rule.Hits, note)
	}
	fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf("    %d access(es) fell through to the %s default", a.DefaultHits, a.Default)))
}

// printOutputWarning flags a response that carries credential-shaped content.
// It prints after the output rather than before, so the warning is the last
// thing on screen when the orchestration protocol's next step is to apply that
// output to disk.
// printRedaction says how many values a hosted model saw as placeholders, and
// names any placeholder it wrote that Hydra never issued.
func printRedaction(r *dispatch.Result) {
	if r.RedactionMiss != "" && r.Head.LocalOnly {
		fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render("redacted: "+r.RedactionMiss+", so "+r.Head.Name+" reran it locally"))
		return
	}
	if r.Redacted == 0 {
		return
	}
	fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
		"redacted: %s saw %d value(s) as placeholders; the answer above has them restored", r.Head.Name, r.Redacted)))
	if r.RedactionMiss != "" {
		fmt.Fprintf(stdout, "  %s %s, and no local model could rerun it\n",
			warnStyle.Render("⚠"), util.SafeTerminal(r.RedactionMiss))
	}
	fmt.Fprintln(stdout)
}

func printOutputWarning(p egress.Part) {
	if p.Sens < egress.Secret {
		return
	}
	fmt.Fprintf(stdout, "  %s the response carries %s. Review before applying it.\n\n",
		warnStyle.Render("⚠"), util.SafeTerminal(strings.Join(p.Reasons, ", ")))
}

// printExposures answers the question a PII count never could: did any of it
// leave the machine?
func printExposures(r *security.Report) {
	if len(r.Exposures) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	fmt.Fprintf(stdout, "  %s\n", cortexStyle.Render("sensitive data exposure"))
	for _, e := range r.Exposures {
		where := okStyle.Render("local")
		switch {
		case e.Refused:
			where = okStyle.Render("refused")
		case e.Held:
			where = dimStyle.Render("ASKED")
		case e.Remote && e.Known:
			where = warnStyle.Render("REMOTE")
		case e.Remote:
			// Treated as remote (fail-closed) but not observed as such,
			// distinguished so an offline head can't read as a real leak.
			where = dimStyle.Render("UNKNOWN")
		}
		types := strings.Join(e.PIITypes, ", ")
		if types == "" {
			types = "unclassified type"
		}
		fmt.Fprintf(stdout, "    %-7s %-18.18s %-24.24s %s\n", where,
			util.SafeTerminal(e.Head), util.SafeTerminal(e.Resource), dimStyle.Render(types))
	}
}

// printThreats is the forensic breakdown behind the blocked/flagged counts:
// what was actually attempted, against what, and how dangerous the operation
// was.
func printThreats(r *security.Report) {
	th := r.Threats
	if len(th.ByMarker) == 0 && len(th.ProbedResources) == 0 && len(th.ByAction) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	fmt.Fprintf(stdout, "  %s\n", cortexStyle.Render("threat breakdown"))
	printCountList("injection markers tried", th.ByMarker)
	printCountList("resources probed (repeat denials)", th.ProbedResources)
	printCountList("by action", th.ByAction)
}

func printCountList(title string, counts []security.Count) {
	if len(counts) == 0 {
		return
	}
	fmt.Fprintf(stdout, "    %s\n", dimStyle.Render(title+":"))
	for _, c := range counts {
		fmt.Fprintf(stdout, "      %-40.40s %d\n", util.SafeTerminal(c.Label), c.Count)
	}
}

// actionPriorityTag renders an Action's priority as a short colored tag.
// Colors mirror budgetModeStyle's own critical/warning/dim convention rather
// than inventing a new palette.
func actionPriorityTag(p security.ActionPriority) string {
	switch p {
	case security.PriorityNow:
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196")).Render("[NOW]")
	case security.PrioritySoon:
		return warnStyle.Render("[SOON]")
	default:
		return dimStyle.Render("[WATCH]")
	}
}

// printAgenticCoverage is the second table: the OWASP Top 10 for Agentic
// Applications. Rendered beside the LLM list rather than instead of it,
// because they answer different questions: what a model says, and what a
// system does. Hydra is squarely the second.
func printAgenticCoverage(r *security.Report) {
	a := r.Agentic
	if len(a.Categories) == 0 {
		return
	}
	summary := fmt.Sprintf("%.0f%%", a.PercentCovered)
	fmt.Fprintf(stdout, "  %s  %s  (%d/%d, %d partial)\n",
		cortexStyle.Render("OWASP Agentic Top-10 coverage"), okStyle.Render(summary),
		a.Covered, a.Applicable, a.Partial)
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	for _, c := range a.Categories {
		if c.Status == security.NotApplicable {
			continue
		}
		label := string(c.Status)
		switch c.Status {
		case security.Enforced, security.Configured:
			label = okStyle.Render(label)
		case security.Partial, security.NotEvaluated:
			label = dimStyle.Render(label)
		case security.Gap:
			label = warnStyle.Render(label)
		}
		fmt.Fprintf(stdout, "    %-6s %-32s %s\n", c.ID, truncLabel(c.Name, 32), label)
	}
	fmt.Fprintln(stdout)
}

// printCoverageHeadline is the KPI tile: coverage against the OWASP LLM Top
// 10, never presented as "you are X% secure", always labeled against the
// named taxonomy it measures. A broken ledger chain hard-overrides it,
// since none of the other evidence can be trusted once the ledger itself
// might have been tampered with.
func printCoverageHeadline(r *security.Report) {
	if !r.IntegrityIntact {
		fmt.Fprintf(stdout, "  %s  %s\n", cortexStyle.Render("OWASP LLM Top-10 coverage"),
			warnStyle.Render("INTEGRITY COMPROMISED, ledger tampering detected, score withheld"))
		fmt.Fprintln(stdout)
		return
	}
	// A fail-open policy withholds the score for the same reason tampering
	// does: with every access defaulting to allow, the gate in the dispatch
	// path records and blocks nothing, so a coverage number describes
	// mechanisms that are not actually in force.
	if pa := r.PolicyAudit; pa.FailOpen {
		fmt.Fprintf(stdout, "  %s  %s\n", cortexStyle.Render("OWASP LLM Top-10 coverage"),
			warnStyle.Render("NO DEFAULT-DENY POLICY, anything no rule names is allowed, score withheld"))
		fmt.Fprintln(stdout, dimStyle.Render(fmt.Sprintf(
			"    %d rule(s) in force, default %q; %d of %d recorded accesses matched no rule",
			len(pa.Rules), pa.Default, pa.DefaultHits, pa.Evaluated)))
		fmt.Fprintln(stdout)
		return
	}
	cov := r.Coverage
	pct := fmt.Sprintf("%.0f%%", cov.PercentCovered)
	fmt.Fprintf(stdout, "  %s  %s  (%d/%d applicable categories)\n",
		cortexStyle.Render("OWASP LLM Top-10 coverage"), okStyle.Render(pct), cov.Covered, cov.Applicable)
	if r.Trend.Available {
		arrow := "→"
		style := dimStyle
		if r.Trend.DeltaPct > 0 {
			arrow, style = "↑", okStyle
		} else if r.Trend.DeltaPct < 0 {
			arrow, style = "↓", warnStyle
		}
		fmt.Fprintln(stdout, style.Render(fmt.Sprintf("    %s %+.0f%% since %s (was %.0f%%)",
			arrow, r.Trend.DeltaPct, relativeTime(r.Trend.FirstTS), r.Trend.FirstPct)))
	}
	fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 48)))
	for _, c := range cov.Categories {
		if c.Status == security.NotApplicable {
			continue
		}
		label := string(c.Status)
		switch c.Status {
		case security.Enforced:
			label = okStyle.Render(label)
		case security.Partial:
			label = dimStyle.Render(label + " (detective only)")
		case security.Gap:
			label = warnStyle.Render(label)
			if c.GapAgeDays > 0 {
				label += dimStyle.Render(fmt.Sprintf(" (%dd)", c.GapAgeDays))
			}
		}
		fmt.Fprintf(stdout, "    %-6s %-32s %s\n", c.ID, c.Name, label)
	}
	fmt.Fprintln(stdout)
}

// relativeTime renders an RFC3339 timestamp as a human-relative duration
// ("3 hours ago"). Falls back to the raw string if it doesn't parse, a
// display glitch, never a crash, over a timestamp some future format change
// didn't anticipate.
func relativeTime(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		n := int(d / time.Minute)
		return fmt.Sprintf("%d minute%s ago", n, plural(n))
	case d < 24*time.Hour:
		n := int(d / time.Hour)
		return fmt.Sprintf("%d hour%s ago", n, plural(n))
	default:
		n := int(d / (24 * time.Hour))
		return fmt.Sprintf("%d day%s ago", n, plural(n))
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// cmdModels manages the runtime-extensible model capability registry.
func cmdModels() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "models",
		Short: "Model capability scores: list what is known, and record new ones without recompiling",
	}
	overlay := capabilities.DefaultOverlayPath()

	var jsonOut bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List known models and whether this machine can actually run each",
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := capabilities.Load(overlay)
			if err != nil {
				return err
			}
			// Joined to discovery: this is a catalogue of scores, and rendering
			// it without saying which entries are live listed API providers with
			// no key set as if they were available (#742).
			rows := liveModelRows(db.Entries(), probe.Run(cmd.Context()).Heads)
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(rows)
			}
			fmt.Fprintf(stdout, "\n  %-26s %-14s %6s  %-8s %s\n", "ID", "PROVIDER", "SCORE", "SOURCE", "ROUTABLE")
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", 72))
			var live int
			for _, r := range rows {
				src := dimStyle.Render(r.Source)
				if r.Source == "user" {
					src = cortexStyle.Render("user")
				}
				routable := warnStyle.Render("✗")
				if r.Live {
					live++
					routable = okStyle.Render("✓")
				}
				fmt.Fprintf(stdout, "  %-26.26s %-14.14s %6d  %-8s %s  %s\n",
					r.ID, r.Provider, r.CapScore, src, routable, dimStyle.Render(r.Flags()))
			}
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", 72))
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
				"%d of %d can be routed to right now; the rest are capability scores for "+
					"models nothing here discovers. `hyctl probe` says why.", live, len(rows))))
			fmt.Fprintln(stdout)
			return nil
		},
	}
	list.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")

	var addName, addProvider string
	var addScore int
	add := &cobra.Command{
		Use:   "add <id>",
		Short: "Record a capability score for a model (a provider must still discover it)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if addScore < 0 || addScore > 100 {
				return fmt.Errorf("--cap-score must be 0-100, got %d", addScore)
			}
			e := capabilities.Entry{ID: args[0], Name: addName, Provider: addProvider, CapScore: addScore}
			if e.Name == "" {
				e.Name = args[0]
			}

			// Check against the built-in catalog alone (no overlay), this is
			// "does this id shadow a curated entry", which is a different
			// question from AddModel's "did the overlay already have it".
			builtin, err := capabilities.Load("")
			if err != nil {
				return err
			}
			prior, overridesBuiltin := builtin.Entry(args[0])

			replaced, err := capabilities.AddModel(overlay, e)
			if err != nil {
				return err
			}
			switch {
			case overridesBuiltin:
				fmt.Fprintf(stdout, "  overriding built-in model %s (was: %s, score %d) → %s, score %d in %s\n",
					e.ID, prior.Provider, prior.CapScore, e.Provider, e.CapScore, overlay)
			case replaced:
				fmt.Fprintf(stdout, "  updated %s (%s, score %d) → %s\n", e.ID, e.Provider, e.CapScore, overlay)
			default:
				// Provider is optional, and interpolating an empty one rendered
				// "recorded kimi-k4 (, score 70)".
				where := fmt.Sprintf("score %d", e.CapScore)
				if e.Provider != "" {
					where = fmt.Sprintf("%s, score %d", e.Provider, e.CapScore)
				}
				fmt.Fprintf(stdout, "  recorded %s (%s) → %s\n", e.ID, where, overlay)
			}
			// "added" on its own read as "this model is now routable", which an
			// overlay entry never makes it (#742).
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(addedModelNote(e)))
			return nil
		},
	}
	add.Flags().StringVar(&addName, "name", "", "display name (default: the id)")
	add.Flags().StringVar(&addProvider, "provider", "", "provider, e.g. moonshot / openai / local")
	add.Flags().IntVar(&addScore, "cap-score", 70, "capability score 0-100")

	remove := &cobra.Command{
		Use:   "remove <id>",
		Short: "Remove a model from your registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			removed, err := capabilities.RemoveModel(overlay, args[0])
			if err != nil {
				return err
			}
			if !removed {
				return fmt.Errorf("%q is not in your registry (built-ins can't be removed, only overridden)", args[0])
			}
			fmt.Fprintf(stdout, "  removed %s\n", args[0])
			return nil
		},
	}

	var syncFilter string
	var syncDry bool
	sync := &cobra.Command{
		Use:   "sync",
		Short: "Import models from the live OpenRouter catalog (provisional capScores)",
		RunE: func(_ *cobra.Command, _ []string) error {
			db := pricing.Load()
			models := db.Models()
			// An empty live catalogue is not "nothing new to import", it means
			// no model pricing was available at all, which can only happen when
			// there is no cache and the fetch did not land. Reporting
			// "imported 0 models" for that reads as a completed sync against an
			// already-complete catalogue, so the user never learns the fetch
			// failed. Tier pricing is still loaded, which is why Load() itself
			// cannot report this.
			if len(models) == 0 {
				return fmt.Errorf("no model catalogue available, the OpenRouter " +
					"fetch has not landed. Run `hyctl pricing refresh` first, or " +
					"check network access")
			}
			added, skipped := 0, 0
			// Must include the overlay, not just the embedded catalog, otherwise
			// a model the user already synced and hand-tuned via `models add`
			// looks "unknown" here and gets silently overwritten back to a fresh
			// heuristic capScore on every re-run (#505).
			known, err := capabilities.Load(overlay)
			if err != nil {
				return err
			}
			for _, id := range models {
				if syncFilter != "" && !strings.Contains(strings.ToLower(id), strings.ToLower(syncFilter)) {
					continue
				}
				// Don't clobber a model already known (built-in or user).
				if known.Source(id) != "" {
					skipped++
					continue
				}
				provider := id
				if i := strings.IndexByte(id, '/'); i > 0 {
					provider = id[:i]
				}
				e := capabilities.Entry{ID: id, Name: id, Provider: provider, CapScore: capabilities.HeuristicCapScore(id)}
				if syncDry {
					fmt.Fprintf(stdout, "  + %-40.40s %-12.12s score %d\n", e.ID, e.Provider, e.CapScore)
					added++
					continue
				}
				if _, err := capabilities.AddModel(overlay, e); err != nil {
					return err
				}
				added++
			}
			word := "imported"
			if syncDry {
				word = "would import"
			}
			fmt.Fprintf(stdout, "\n  %s %d models (%d already known, skipped). capScores are provisional, refine with `hyctl models add`.\n\n", word, added, skipped)
			return nil
		},
	}
	sync.Flags().StringVar(&syncFilter, "filter", "", "only import models whose id contains this substring")
	sync.Flags().BoolVar(&syncDry, "dry-run", false, "show what would be imported without writing")

	cmd.AddCommand(list, add, remove, sync, cmdModelsPull())
	return cmd
}

// cmdContext inspects context-window quality (signal density, useful tokens).
func cmdContext() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "context",
		Short: "Measure context-window quality, signal density, not just length",
	}
	var jsonOut bool
	var minDensity float64
	entropyCmd := &cobra.Command{
		Use:   "entropy [file]",
		Short: "Deprecated: signal density of a file (or stdin), with a compact recommendation",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			warnDeprecated(cmd, "it calls ordinary source files mostly redundant")
			var raw []byte
			var err error
			if len(args) == 1 && args[0] != "-" {
				raw, err = os.ReadFile(args[0])
			} else {
				raw, err = io.ReadAll(os.Stdin)
			}
			if err != nil {
				return err
			}
			rec := entropy.Governor{MinDensity: minDensity}.Assess(string(raw))
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(map[string]any{
					"tokens": rec.Snap.Tokens, "density": rec.Snap.Density,
					"useful_tokens": rec.Snap.UsefulTokens, "compact": rec.Compact, "reason": rec.Reason,
				})
			}
			fmt.Fprintf(stdout, "\n  tokens (est)     %d\n", rec.Snap.Tokens)
			fmt.Fprintf(stdout, "  signal density   %.1f%%\n", rec.Snap.Density*100)
			fmt.Fprintf(stdout, "  useful tokens    %.0f\n", rec.Snap.UsefulTokens)
			if rec.Compact {
				fmt.Fprintf(stdout, "  %s %s\n\n", cortexStyle.Render("⚠ compact:"), rec.Reason)
			} else {
				fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render("✓ "+rec.Reason))
			}
			return nil
		},
	}
	entropyCmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	entropyCmd.Flags().Float64Var(&minDensity, "min-density", 0, "signal-density floor for the compact recommendation (default 0.35)")
	cmd.AddCommand(entropyCmd, cmdContextPacks(), cmdContextRestore(), cmdContextShowPack())
	return cmd
}

// cmdGraph inspects the code dependency graph Hydra uses for blast-radius routing.
func cmdGraph() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "graph",
		Short: "Inspect the dependency graph used for blast-radius routing",
	}
	var graphPath string
	var jsonOut bool
	blast := &cobra.Command{
		Use:   "blast <file>",
		Short: "Show a file's blast radius (how much transitively depends on it)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			g, err := graph.Load(graphPath)
			if err != nil {
				return err
			}
			file := args[0]
			impact := g.Impact(file)
			radius := impact.Radius
			task := trust.Task{BlastRadius: radius}
			dm := trust.NewDefectModel()

			deps := impact.Dependents
			pFactor := impact.Percolation
			// A radius of 1.0 means either "nothing depends on this" or "I have
			// no idea", opposite conclusions that used to render identically.
			// internal/handoff reported 6 dependents and 97.4% required confidence
			// with the graph, and "subcritical, edits stay local" at 90.0%
			// without it (#251).
			loaded, known := !g.Empty(), impact.Known
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(map[string]any{
					"file": file, "blast_radius": radius, "transitive_dependents": deps,
					"defect_cost_usd": dm.CostUSD(task), "required_confidence": dm.RequiredConfidence(task),
					"kappa": g.Kappa(), "percolates": g.Percolates(), "percolation_factor": pFactor,
					"graph_loaded": loaded, "file_in_graph": known,
				})
			}
			fmt.Fprintf(stdout, "\n  %s\n", cortexStyle.Render(file))
			if !loaded {
				fmt.Fprintf(stdout, "    %s\n", warnStyle.Render("no graph at "+graphPath+", nothing was analysed"))
			} else if !known {
				fmt.Fprintf(stdout, "    %s\n", warnStyle.Render("not in the graph, check the path, or reindex"))
			}
			measured := loaded && known
			suffix := func() string {
				if measured {
					return ""
				}
				return "  " + dimStyle.Render("(default, not measured)")
			}()
			fmt.Fprintf(stdout, "    transitive dependents  %d%s\n", deps, suffix)
			fmt.Fprintf(stdout, "    blast radius           %.2f×%s\n", radius, suffix)
			// κ is a property of the whole graph, so it stays meaningful for an
			// unknown file, but with no graph at all it is 0.0, and rendering
			// that as "edits stay local" is a safety claim from no data.
			if loaded {
				if g.Percolates() {
					core := "periphery"
					if pFactor > 1.0 {
						core = fmt.Sprintf("core (+%.0f%%)", (pFactor-1)*100)
					}
					fmt.Fprintf(stdout, "    graph κ                %.2f  %s\n",
						g.Kappa(), dimStyle.Render("supercritical, cascades possible; this file is "+core))
				} else {
					fmt.Fprintf(stdout, "    graph κ                %.2f  %s\n",
						g.Kappa(), dimStyle.Render("subcritical, edits stay local"))
				}
			}
			fmt.Fprintf(stdout, "    defect cost            $%.2f%s\n", dm.CostUSD(task), suffix)
			fmt.Fprintf(stdout, "    demands confidence     %.1f%%%s\n\n", dm.RequiredConfidence(task)*100, suffix)
			if !measured {
				fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render(
					"A radius of 1.00× here means \"unknown\", not \"safe\", generate a graph to get a real bar."))
			}
			return nil
		},
	}
	blast.Flags().StringVar(&graphPath, "graph", "graph.json", "path to the dependency graph (graph.json)")
	blast.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")

	var parGraph string
	var parJSON bool
	var serial float64
	parallelCmd := &cobra.Command{
		Use:   "parallel <file> [file...]",
		Short: "Deprecated: estimated number of parallel agents for editing these files",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			warnDeprecated(cmd, "its estimate does not fit measured runs")
			g, err := graph.Load(parGraph)
			if err != nil {
				return err
			}
			k := g.Coupling(args)
			n, speedup := optimal.Agents(serial, k)
			loaded := !g.Empty()
			var unknown []string
			if loaded {
				for _, f := range args {
					if !g.Knows(f) {
						unknown = append(unknown, f)
					}
				}
			}
			if parJSON {
				return json.NewEncoder(os.Stdout).Encode(map[string]any{
					"files": args, "serial_fraction": serial, "coordination_k": k,
					"optimal_agents": n, "speedup": speedup,
					"graph_loaded": loaded, "unknown_files": unknown,
				})
			}
			fmt.Fprintf(stdout, "\n  %s\n", cortexStyle.Render(fmt.Sprintf("%d file(s)", len(args))))
			// Coupling silently treats an unmatched file as having no impact set,
			// which biases k toward kMin (looks "safe to parallelize"), say so
			// rather than let a default read as a measurement (#448).
			if !loaded {
				fmt.Fprintf(stdout, "    %s\n", warnStyle.Render(
					"no graph at "+parGraph+", coordination cost k is a default, not a measurement"))
			} else if len(unknown) > 0 {
				fmt.Fprintf(stdout, "    %s\n", warnStyle.Render(
					"not in the graph: "+strings.Join(unknown, ", ")+", their contribution to k is a default, not a measurement"))
			}
			suffix := ""
			if !loaded || len(unknown) > 0 {
				suffix = "  " + dimStyle.Render("(partially default)")
			}
			fmt.Fprintf(stdout, "    coordination cost k    %.3f%s\n", k, suffix)
			fmt.Fprintf(stdout, "    optimal agents n*      %d\n", n)
			fmt.Fprintf(stdout, "    speedup S(n*)          %.2f×\n", speedup)
			if speedup < 1 {
				fmt.Fprintf(stdout, "    %s\n", dimStyle.Render("→ heavily coupled, parallelism doesn't pay; edit serially"))
			}
			fmt.Fprintln(stdout)
			return nil
		},
	}
	parallelCmd.Flags().StringVar(&parGraph, "graph", "graph.json", "path to the dependency graph (graph.json)")
	parallelCmd.Flags().BoolVar(&parJSON, "json", false, "machine-readable JSON output")
	parallelCmd.Flags().Float64Var(&serial, "serial", optimal.DefaultSerialFraction, "serial (non-parallelizable) work fraction s")

	var genOut, genExclude string
	generate := &cobra.Command{
		Use:   "generate [path]",
		Short: "Generate graph.json from a Go module's package-import graph (go list -json)",
		Long: "Generate graph.json from a Go module's package-import graph via `go list -json`.\n" +
			"Go package granularity only, not a general tree-sitter indexer. For other\n" +
			"languages, use Graphify or any indexer that produces the same {nodes,edges} schema.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			var exclude []string
			for _, e := range strings.Split(genExclude, ",") {
				if e = strings.TrimSpace(e); e != "" {
					exclude = append(exclude, e)
				}
			}
			doc, err := graph.GenerateGo(dir, exclude)
			if err != nil {
				return err
			}
			raw, err := json.MarshalIndent(doc, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(genOut, raw, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  %s %d nodes, %d edges → %s\n",
				cortexStyle.Render("graph:"), len(doc.Nodes), len(doc.Edges), genOut)
			return nil
		},
	}
	generate.Flags().StringVar(&genOut, "out", "graph.json", "output path")
	generate.Flags().StringVar(&genExclude, "exclude", "", "comma-separated module-relative path prefixes to skip (e.g. bench,cmd/specstest)")

	cmd.AddCommand(blast, parallelCmd, generate)
	return cmd
}

// recordableSource picks the head the suggested `trust record` should name: one
// the run just refused, since a concrete id beats a placeholder and the refusal
// already holds the list. Falls back to describing the shape, never a prefix.
func recordableSource(heads []string) string {
	for _, h := range heads {
		if h == "" {
			continue
		}
		if _, bad := trust.UnreadableSourceKey(h); !bad {
			return h
		}
	}
	return "<head-id, as `hyctl probe` prints it>"
}

// noEvidenceError turns the SPRT refusal into something the reader can act on.
//
// The refusal tests whether any head this run would sample carries evidence in
// this domain. The message used to answer a different question, listing every
// domain in which any source has evidence, so asking for `gotest` was refused
// with "nothing here can judge gotest" directly above a list containing gotest
// (#732). Sources scored in this domain are named first, because a domain that
// has evidence but not from these heads is a different problem with a different
// fix.
func noEvidenceError(domain string, heads []string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "no head this run would sample has been scored in domain %q, so --confidence "+
		"would sample every head, move the estimate nowhere and hand back 50%%.\n", domain)
	b.WriteString("A source only carries evidence once its verdicts have been scored against outcomes.\n\n")

	if cal, err := trust.New(trust.DefaultPath()); err == nil {
		var here []string
		seen := map[string]bool{}
		var others []string
		for _, st := range cal.Report() {
			if st.D <= 0 {
				continue
			}
			if st.Domain == trust.Domain(domain) {
				here = append(here, st.Source)
				continue
			}
			if !seen[st.Domain] {
				seen[st.Domain] = true
				others = append(others, st.Domain)
			}
		}
		if len(here) > 0 {
			sort.Strings(here)
			fmt.Fprintf(&b, "  Scored in %q:  %s\n", domain, strings.Join(here, ", "))
			b.WriteString("  ...but none of them is among the heads this run selects.\n")
		}
		if len(others) > 0 {
			sort.Strings(others)
			fmt.Fprintf(&b, "  Other domains with evidence: %s\n", strings.Join(others, ", "))
		}
	}
	// This printed "model:<id>", the first prefix UnreadableSourceKey exists to
	// flag, so following the only instruction on screen filled a cell nothing
	// reads and earned the same refusal again (#835).
	b.WriteString("  Record an outcome:     hyctl trust record --source " + recordableSource(heads) +
		" --domain " + domain + " --said-correct --outcome correct\n")
	b.WriteString("  Or verify with a test: hyctl oracle verify --candidate <file> --domain " + domain + " -- go test ./...\n")
	b.WriteString("\nWithout --confidence the same prompt routes normally and costs one head.")
	return errors.New(b.String())
}

// ledgerNote explains a Λ column that does not add up. Λ AFTER is the leading
// answer's total recomputed over every vote, not a running sum of the LLR
// beside it: a repeat vote from a family already heard is discounted, and the
// leader can change mid-run, after which the earlier rows were weighed against
// a different answer. Printed only when the two actually differ, so an ordinary
// run says nothing (#997).
func ledgerNote(ledger []trust.Evidence) string {
	if len(ledger) == 0 {
		return ""
	}
	var sum float64
	changed := false
	for i, e := range ledger {
		sum += e.LLR
		if i > 0 && e.Candidate != ledger[i-1].Candidate {
			changed = true
		}
	}
	if math.Abs(sum-ledger[len(ledger)-1].LambdaAfter) < 1e-6 {
		return ""
	}
	if changed {
		return "Λ is the leading answer's total over every vote, not the column summed: " +
			"the leader changed mid-run, so the rows before it were weighed against a different answer."
	}
	return "Λ is the leading answer's total over every vote, not the column summed: " +
		"a repeat vote from a family already heard counts for less than a fresh one."
}

// printSPRTResult renders an SPRT confidence run: the LLR ledger, the decision,
// and the winning answer.

func printSPRTResult(r *swarm.SPRTResult) {
	sep := dimStyle.Render("  " + strings.Repeat("─", 60))
	t := r.Trust

	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "  %s [%s]\n\n", cortexStyle.Render("▶ SPRT"), dimStyle.Render(r.Domain))

	fmt.Fprintf(stdout, "  %-28s  %-9s  %8s  %10s\n", "SOURCE", "VERDICT", "LLR", "Λ AFTER")
	fmt.Fprintln(stdout, sep)
	for _, e := range t.Ledger {
		verdict := "agree"
		if !e.Agreed {
			verdict = "disagree"
		}
		fmt.Fprintf(stdout, "  %-28.28s  %-9s  %+8.3f  %+10.3f\n", e.Source, verdict, e.LLR, e.LambdaAfter)
	}
	fmt.Fprintln(stdout, sep)
	if note := ledgerNote(t.Ledger); note != "" {
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(note))
	}

	// The target and the stop reason, not just the number reached: without them
	// a run that met its target and a run that gave up at the 50% prior render
	// identically, and the second is the one worth knowing about (#732).
	fmt.Fprintf(stdout, "\n  %s %s  ·  target %.1f%% → achieved %.1f%%  ·  %d samples  ·  $%.4f\n",
		dimStyle.Render("Decision →"),
		cortexStyle.Render(t.Decision.String()),
		r.Target*100, t.Confidence*100, t.Samples, t.SpentUSD,
	)
	if warn := sprtWarning(r); warn != "" {
		fmt.Fprintf(stdout, "  %s\n", warnStyle.Render(warn))
	}
	// The key `hyctl trust explain` takes. It was written to trust.jsonl and
	// printed nowhere, so the best diagnostic in the tool was reachable only by
	// grepping a log file.
	fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(
		"why: hyctl trust explain "+trust.TaskHash(r.Prompt)))
	fmt.Fprintln(stdout)
	if t.Candidate != "" {
		fmt.Fprintln(answerOut, t.Candidate)
		fmt.Fprintln(stdout)
	}
}

// stalledConfidence reports when the ensemble has not moved off the 50% prior,
// which is a spend report rather than a confidence one. Both conditions are
// required: a run can legitimately land near 50% after real evidence cancelled
// out, and that is not the same as never having any.
func stalledConfidence(meanFinal, autoClearedPct float64) string {
	const prior, tol = 0.5, 0.02
	if autoClearedPct > 0 || meanFinal < prior-tol || meanFinal > prior+tol {
		return ""
	}
	return "achieved confidence has not left the 50% prior and no run has ever " +
		"reached its target.\n  These runs paid for heads without learning anything. " +
		"Calibrate a domain first:\n  hyctl trust calibration   ·   hyctl oracle verify --domain <d> -- <test command>"
}

// sprtWarning names the failure that looks like a result: every source
// contributed zero evidence, so the posterior never left the prior and the
// heads were paid for nothing.
func sprtWarning(r *swarm.SPRTResult) string {
	t := r.Trust
	if t == nil || len(t.Ledger) == 0 {
		return ""
	}
	for _, e := range t.Ledger {
		if e.LLR != 0 {
			return ""
		}
	}
	return fmt.Sprintf(
		"no source carried evidence in %q: %d heads were sampled and the estimate never left the prior.\n"+
			"  Calibrate with `hyctl oracle verify --domain %s -- <test command>`.",
		r.Domain, len(t.Ledger), r.Domain)
}

// writeFanoutHandoff records a swarm or SPRT run in last_handoff.json.
//
// Neither path reaches Dispatcher.Dispatch's success branch, the only caller of
// the handoff writer, so a --confidence, --swarm or --file run left the causal
// chain with a hole exactly where the highest-stakes work happened: the next
// agent's --handoff read a handoff from before the run, and ConflictsWith had
// nothing to overlap for the flag most likely to name a contended file (#766).
//
// Every head that produced an answer ticks the clock, which is why attempts are
// passed rather than a winner. Best-effort, like the single-dispatch writer:
// losing the handoff must not fail work that already succeeded.
func writeFanoutHandoff(from, model, prompt, output, file string, attempts []swarm.Attempt) {
	agents := make([]string, 0, len(attempts))
	for _, a := range attempts {
		if a.Status == swarm.StatusOK {
			agents = append(agents, a.Head.ID)
		}
	}
	if len(agents) == 0 {
		return // nothing answered, so no agent did anything to record
	}

	var files []string
	if f := strings.TrimSpace(file); f != "" {
		files = []string{f}
	}
	_, _ = dispatch.SaveHandoff(dispatch.HandoffRecord{
		From: from, Model: model, Task: prompt,
		Files: files, Output: output, Agents: agents,
	})
}

// logTrustRun appends the SPRT run to ~/.hydra/trust.jsonl (best-effort).
func logTrustRun(r *swarm.SPRTResult, prompt, domain string) {
	domain = trust.Domain(domain)
	models := make([]string, 0, len(r.Attempts))
	seen := map[string]bool{}
	for _, a := range r.Attempts {
		if !seen[a.Head.ID] {
			seen[a.Head.ID] = true
			models = append(models, a.Head.ID)
		}
	}
	_, costSource, _ := cost.SourceLabels(anyEstimated(r.Attempts), allCostReported(r.Attempts))
	_ = trust.LogRun(trust.DefaultLogPath(), trust.RunLog{
		TaskHash:   trust.TaskHash(prompt),
		Domain:     domain,
		TargetConf: r.Target,
		FinalConf:  r.Trust.Confidence,
		RawConf:    r.Trust.RawConfidence,
		Samples:    r.Trust.Samples,
		Models:     models,
		CostUSD:    r.Trust.SpentUSD,
		CostSource: costSource,
		Decision:   r.Trust.Decision.String(),
		Ledger:     r.Trust.Ledger,
		Hypotheses: r.Trust.Hypotheses,
		SpanID:     r.SpanID,
	})
}

// replayTrustRun trains every head that voted, once a verdict from outside the
// run lands on its span. Nothing is trained from the ensemble's own answer,
// which would be circular; an oracle ran a real command. This is the only path
// that can produce a true negative, so without it specificity never leaves its
// prior and `--confidence` refuses for want of evidence (#771, #1142, #1144).
func replayTrustRun(spanID string, passed bool) {
	if spanID == "" {
		return
	}
	done, err := trust.IsApplied(trust.AppliedPath(), spanID)
	if err != nil || done {
		return
	}
	runs, err := trust.LoadRuns(trust.DefaultLogPath())
	if err != nil {
		return
	}
	run, ok := trust.FindRunBySpan(runs, spanID)
	if !ok {
		return
	}
	cal, err := trust.New(trust.DefaultPath())
	if err != nil {
		return
	}
	outcome := trust.OutcomeFor(passed)
	n, err := trust.ApplyRunOutcome(cal, run.Domain, run.Ledger, outcome)
	if err != nil || n == 0 {
		return
	}
	if err := trust.MarkApplied(trust.AppliedPath(), spanID, outcome); err != nil {
		return
	}
	fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf(
		"trained %d source(s) from the ensemble under this span (%s)", n, run.TaskHash)))
}

// allCostReported is true only when every attempt's cost came from its head, so
// one estimate in the sum keeps the total labelled an estimate.
func allCostReported(attempts []swarm.Attempt) bool {
	for _, a := range attempts {
		if a.ReportedCostUSD <= 0 {
			return false
		}
	}
	return len(attempts) > 0
}

func anyEstimated(attempts []swarm.Attempt) bool {
	for _, a := range attempts {
		if a.TokensEstimated {
			return true
		}
	}
	return false
}

// printSwarmResult renders the swarm result to stdout.
// printEnsemblePlan is what --dry-run shows for the swarm and SPRT paths: the
// heads that would be engaged and the cost of one round, so the flag answers
// "what would this spend" rather than spending it.
//
// The head count is an upper bound in SPRT mode: the ensemble stops as soon as
// the log-odds cross the target, so it usually queries fewer. Saying so beats
// printing a number that reads as a promise.
func printEnsemblePlan(heads []provider.Head, estUSD, confidence float64, mode swarm.SwarmMode, maxCostUSD float64) {
	sep := dimStyle.Render("  " + strings.Repeat("─", 60))

	label := fmt.Sprintf("swarm · %s", mode)
	if confidence > 0 {
		label = fmt.Sprintf("SPRT · target %.1f%%", confidence*100)
	}

	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "  %s [%s]\n\n", cortexStyle.Render("▶ DRY RUN"), dimStyle.Render(label))
	fmt.Fprintf(stdout, "  %-28s  %7s  %8s\n", "HEAD", "TIER", "SOURCE")
	fmt.Fprintln(stdout, sep)
	for _, h := range heads {
		fmt.Fprintf(stdout, "  %-28s  %7d  %8s\n", h.Name, rank.UITier(h), h.Source)
	}
	fmt.Fprintln(stdout, sep)

	if confidence > 0 {
		fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf("at most %d heads queried; SPRT stops early once the target is met", len(heads))))
	}
	fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(fmt.Sprintf("estimated cost for one round: $%.4f", estUSD)))
	if maxCostUSD > 0 && estUSD > maxCostUSD {
		fmt.Fprintf(stdout, "  %s\n", warnStyle.Render(fmt.Sprintf("this exceeds --swarm-max-cost $%.4f and would be refused", maxCostUSD)))
	}
	fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render("nothing was executed"))
}

func printSwarmResult(r *swarm.SwarmResult) {
	sep := dimStyle.Render("  " + strings.Repeat("─", 60))

	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "  %s [%s · %d heads]\n\n",
		cortexStyle.Render("▶ SWARM"),
		dimStyle.Render(string(r.Mode)),
		len(r.Attempts),
	)

	// Attempt table header.
	fmt.Fprintf(stdout, "  %-28s  %-10s  %7s  %7s  %8s\n", "HEAD", "STATUS", "TIME", "SCORE", "COST")
	fmt.Fprintln(stdout, sep)

	for i, a := range r.Attempts {
		statusStr := statusIcon(a.Status) + " " + string(a.Status)
		timeStr := "-"
		if a.Duration > 0 {
			timeStr = fmt.Sprintf("%dms", a.Duration.Milliseconds())
		}
		scoreStr := "-"
		if r.Verdict != nil && a.Status == swarm.StatusOK && i < len(r.Verdict.Scores) {
			scoreStr = fmt.Sprintf("%d/100", r.Verdict.Scores[i])
		}
		costStr := fmt.Sprintf("$%.4f", a.EstCostUSD)
		if a.EstCostUSD == 0 {
			costStr = "-"
		}
		winnerMark := "  "
		if a.Rank == 1 {
			winnerMark = cortexStyle.Render("→ ")
		}
		fmt.Fprintf(stdout, "%s%-28s  %-10s  %7s  %7s  %8s\n",
			winnerMark, a.Head.Name, statusStr, timeStr, scoreStr, costStr,
		)
		if a.Err != nil && a.Status != swarm.StatusCanceled {
			fmt.Fprintf(stdout, "    %s\n", dimStyle.Render("↳ "+executor.Reason(a.Err)))
		}
	}

	fmt.Fprintln(stdout, sep)

	// Verdict line.
	if r.Verdict != nil && r.Winner != nil {
		judgeLabel := "LLM judge"
		if r.Verdict.Meta.UsedFallback {
			judgeLabel = "cap-score fallback"
		}
		fmt.Fprintf(stdout, "\n  %s %s  [%s, %dms]\n",
			dimStyle.Render("Winner →"),
			cortexStyle.Render(r.Winner.Head.Name),
			judgeLabel,
			r.Verdict.Meta.Duration.Milliseconds(),
		)
		if r.Verdict.Reason != "" {
			fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(`"`+r.Verdict.Reason+`"`))
		}
		// A fallback with no reason shown is indistinguishable from a healthy
		// LLM judge run, surface why the primary judge was skipped (#501).
		if r.Verdict.Meta.UsedFallback && r.Verdict.Meta.FallbackReason != "" {
			fmt.Fprintf(stdout, "  %s\n", warnStyle.Render("judge fallback: "+r.Verdict.Meta.FallbackReason))
		}
	} else if r.Winner != nil {
		fmt.Fprintf(stdout, "\n  %s %s\n",
			dimStyle.Render("Winner →"),
			cortexStyle.Render(r.Winner.Head.Name),
		)
	}

	fmt.Fprintf(stdout, "\n  %s  total $%.4f  ·  wall %dms  ·  %d/%d succeeded\n\n",
		sep,
		r.TotalCostUSD,
		r.WallDuration.Milliseconds(),
		r.SucceededCount(),
		len(r.Attempts),
	)

	// Winner output.
	if r.Winner != nil && r.Winner.Output != "" {
		fmt.Fprintln(answerOut, r.Winner.Output)
		fmt.Fprintln(stdout)
	}
}

func statusIcon(s swarm.HeadStatus) string {
	switch s {
	case swarm.StatusOK:
		return "✓"
	case swarm.StatusCanceled:
		return "·"
	default:
		return "✗"
	}
}

// ── edit ──────────────────────────────────────────────────────────────────────

// exitStatus is an error that only sets the exit code. Returning it rather than
// calling os.Exit lets a command's defers run first (#1171).
type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }

// knownEnum refuses a routing key the router does not understand, before any
// head runs. RoutingError first, so a broken routing.yaml is not blamed on the key (#720).
func knownEnum(enum string) error {
	if err := dispatch.RoutingError(); err != nil {
		return err
	}
	if enum != "" && !dispatch.IsKnownEnum(enum) {
		return fmt.Errorf("unknown --enum %q: not a recognized routing enum key", enum)
	}
	return nil
}

func cmdEdit() *cobra.Command {
	var (
		file       string
		enum       string
		prompt     string
		noValidate bool
		localOnly  bool
	)

	cmd := &cobra.Command{
		Use:   "edit",
		Short: "Atomic, validated, rollback-safe file edit via a Hydra Head",
		Example: `  hyctl edit --file "$PWD/internal/foo.go" --enum MODERATE --prompt "add a nil check"
  hyctl edit --file "$PWD/main.go" --enum SIMPLE --prompt "rename x to count" --local`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			// A typo used to fall through to an unrestricted route, the most
			// expensive head on the machine (#1163).
			if err := knownEnum(enum); err != nil {
				return err
			}

			// Resolve rather than mint, so HYDRA_RUN_ID groups an edit with the
			// invocation that spawned it (#204, #211).
			runID, taskID := runid.ResolveRun(""), runid.ResolveTask("")
			hb := runlog.StartHeartbeat(ctx, runID, runlog.HeartbeatInterval)
			defer hb.Stop()
			// The file is what an edit run is about, by base name: a full path
			// spends the whole subject budget and the prompt never appears.
			// The path itself is on every edit event this run writes.
			runlog.DeclareRun(runID, taskID, "edit "+filepath.Base(file)+": "+prompt)
			defer runlog.FinishRun(runID, taskID)

			result, err := editor.Edit(ctx, editor.Request{
				File:      file,
				Enum:      enum,
				Prompt:    prompt,
				Validate:  !noValidate,
				RunID:     runID,
				TaskID:    taskID,
				LocalOnly: localOnly,
			})
			if err != nil {
				return err
			}
			raw, _ := json.MarshalIndent(result, "", "  ")
			fmt.Fprintln(stdout, string(raw))
			if result.Status != "ok" {
				return exitStatus(2)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&file, "file", "", "absolute path to file (required)")
	cmd.Flags().StringVar(&enum, "enum", "", "routing enum key, e.g. SIMPLE (required)")
	cmd.Flags().StringVar(&prompt, "prompt", "", "edit instruction (required)")
	cmd.Flags().BoolVar(&noValidate, "no-validate", false, "skip extension validator")
	cmd.Flags().BoolVar(&localOnly, "local", false, "local Heads only, no API calls")
	_ = cmd.MarkFlagRequired("file")
	_ = cmd.MarkFlagRequired("enum")
	_ = cmd.MarkFlagRequired("prompt")
	return cmd
}

// ── review ────────────────────────────────────────────────────────────────────

func cmdReview() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review",
		Short: "Review, approve, reject, or QA-check Hydra-edited files",
	}

	// summary
	sum := &cobra.Command{
		Use:   "summary [file...]",
		Short: "JSON diff stats for edited files (reads last logs if no files given)",
		RunE: func(_ *cobra.Command, args []string) error {
			result, err := review.Summary(args)
			if err != nil {
				return err
			}
			raw, _ := json.MarshalIndent(result, "", "  ")
			fmt.Fprintln(stdout, string(raw))
			return nil
		},
	}

	// diff
	diff := &cobra.Command{
		Use:   "diff <file>",
		Short: "Print unified diff for a file",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			out, err := review.Diff(args[0])
			if err != nil {
				return err
			}
			fmt.Fprint(stdout, out)
			return nil
		},
	}

	// approve
	approve := &cobra.Command{
		Use:   "approve <file>",
		Short: "Accept changes (removes backup for non-git workspaces)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			result, err := review.Approve(args[0])
			if err != nil {
				return err
			}
			raw, _ := json.MarshalIndent(result, "", "  ")
			fmt.Fprintln(stdout, string(raw))
			return nil
		},
	}

	// reject
	reject := &cobra.Command{
		Use:   "reject <file>",
		Short: "Rollback file to pre-edit state",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			result, err := review.Reject(args[0])
			if err != nil {
				return err
			}
			raw, _ := json.MarshalIndent(result, "", "  ")
			fmt.Fprintln(stdout, string(raw))
			return nil
		},
	}

	// qa
	var qaTier int
	qa := &cobra.Command{
		Use:   "qa <file>",
		Short: "Send file diff to a Hydra Head for LLM code review",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			result, err := review.QA(ctx, args[0], qaTier)
			if err != nil {
				return err
			}
			raw, _ := json.MarshalIndent(result, "", "  ")
			fmt.Fprintln(stdout, string(raw))
			return nil
		},
	}
	qa.Flags().IntVar(&qaTier, "tier", 4, "reviewer tier (default 4 = HARD)")

	cmd.AddCommand(sum, diff, approve, reject, qa)
	return cmd
}

// ── parallel ──────────────────────────────────────────────────────────────────

func cmdParallel() *cobra.Command {
	var tasksFile string

	cmd := &cobra.Command{
		Use:   "parallel",
		Short: "Fan N tasks out to N Hydra Heads simultaneously",
		RunE: func(cmd *cobra.Command, _ []string) error {
			raw, err := os.ReadFile(tasksFile)
			if err != nil {
				return fmt.Errorf("reading tasks file: %w", err)
			}
			var tasks []parallel.Task
			if err := json.Unmarshal(raw, &tasks); err != nil {
				return fmt.Errorf("invalid JSON in %s: %w", tasksFile, err)
			}
			for _, t := range tasks {
				if err := knownEnum(t.Enum); err != nil {
					return fmt.Errorf("task %q: %w", t.Label, err)
				}
			}

			ctx := cmd.Context()
			// A fan-out is one run of N tasks, so the run says how many and
			// from where rather than borrowing the first task's routing key.
			runID, taskID := runid.New(), runid.New()
			runlog.DeclareRun(runID, taskID, fmt.Sprintf("parallel: %d task%s from %s",
				len(tasks), plural(len(tasks)), filepath.Base(tasksFile)))
			defer runlog.FinishRun(runID, taskID)

			results, err := parallel.Run(ctx, tasks, parallel.Options{RunID: runID})
			if err != nil {
				return err
			}

			out, _ := json.MarshalIndent(results, "", "  ")
			fmt.Fprintln(stdout, string(out))

			// Exit non-zero if any task failed.
			for _, r := range results {
				var s struct{ Status string }
				if json.Unmarshal(r.Raw(), &s) == nil && s.Status == "fail" {
					return exitStatus(1)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&tasksFile, "tasks", "", "path to tasks JSON file (required)")
	_ = cmd.MarkFlagRequired("tasks")
	return cmd
}

// ── cost ──────────────────────────────────────────────────────────────────────

func cmdCost() *cobra.Command {
	var jsonOut bool

	printJSON := func(v any) {
		raw, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintln(stdout, string(raw))
	}

	cmd := &cobra.Command{
		Use:   "cost",
		Short: "Show spend summaries from cost.jsonl",
		RunE: func(_ *cobra.Command, _ []string) error {
			r, err := cost.Summary()
			if err != nil {
				return err
			}
			if jsonOut {
				printJSON(r)
				return nil
			}
			cost.RenderSummary(r)
			return nil
		},
	}
	cmd.PersistentFlags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")

	cmd.AddCommand(
		&cobra.Command{
			Use: "today", Short: "Today's per-tier breakdown",
			RunE: func(_ *cobra.Command, _ []string) error {
				rows, err := cost.Today()
				if err != nil {
					return err
				}
				if jsonOut {
					printJSON(rows)
					return nil
				}
				cost.RenderTable("Today's spend by tier", rows)
				return nil
			},
		},
		&cobra.Command{
			Use: "all", Short: "All-time per-tier breakdown",
			RunE: func(_ *cobra.Command, _ []string) error {
				rows, err := cost.All()
				if err != nil {
					return err
				}
				if jsonOut {
					printJSON(rows)
					return nil
				}
				cost.RenderTable("All-time spend by tier", rows)
				return nil
			},
		},
		&cobra.Command{
			Use: "by-pool", Short: "All-time per-pool totals",
			RunE: func(_ *cobra.Command, _ []string) error {
				rows, err := cost.ByPool()
				if err != nil {
					return err
				}
				if jsonOut {
					printJSON(rows)
					return nil
				}
				cost.RenderTable("All-time spend by pool", rows)
				return nil
			},
		},
		&cobra.Command{
			Use:   "by-task <task_id>",
			Short: "Spending for a specific task",
			Args:  cobra.ExactArgs(1),
			RunE: func(_ *cobra.Command, args []string) error {
				totals, err := cost.ByTask(args[0])
				if err != nil {
					return err
				}
				if jsonOut {
					printJSON(totals)
					return nil
				}
				fmt.Fprintf(stdout, "\n  Task %s\n", args[0])
				fmt.Fprintf(stdout, "    calls   %d\n    tok     %d+%d\n    cost    $%.6f\n    wall    %ds\n\n",
					totals.Calls, totals.PromptTokens, totals.ResponseTokens,
					totals.EstCostUSD, totals.WallSeconds)
				return nil
			},
		},
		&cobra.Command{
			Use:   "by-run <run_id>",
			Short: "Spending for a playbook run",
			Args:  cobra.ExactArgs(1),
			RunE: func(_ *cobra.Command, args []string) error {
				r, err := cost.ByRun(args[0])
				if err != nil {
					return err
				}
				if jsonOut {
					printJSON(r)
					return nil
				}
				fmt.Fprintf(stdout, "\n  Run %s\n", args[0])
				fmt.Fprintf(stdout, "    calls   %d\n    cost    $%.6f\n    wall    %ds\n",
					r.Totals.Calls, r.Totals.EstCostUSD, r.Totals.WallSeconds)
				cost.RenderTable("Per-tier", r.ByTier)
				return nil
			},
		},
	)

	tail := &cobra.Command{
		Use:   "tail [N]",
		Short: "Last N calls (default 10)",
		// A bare negative N (`cost tail -5`) is indistinguishable from an
		// unrecognized flag to cobra's parser, which rejects it before this
		// RunE ever sees it, hence the escape hatch below (#464).
		Long: "Last N calls (default 10). A negative N needs the flag " +
			"terminator: `hyctl cost tail -- -5`, or cobra reads it as a flag.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			n := 10
			if len(args) > 0 {
				parsed, err := strconv.Atoi(args[0])
				if err != nil {
					return fmt.Errorf("cost tail: %q is not a number of rows", args[0])
				}
				n = parsed
			}
			rows, err := cost.Tail(n)
			if err != nil {
				return err
			}
			if jsonOut {
				printJSON(rows)
				return nil
			}
			cost.RenderTail(rows)
			return nil
		},
	}

	var since string
	jsonCmd := &cobra.Command{
		Use:   "json",
		Short: "Raw JSONL rows (optionally filtered by --since)",
		RunE: func(_ *cobra.Command, _ []string) error {
			rows, err := cost.JSON(since)
			if err != nil {
				return err
			}
			printJSON(rows)
			return nil
		},
	}
	jsonCmd.Flags().StringVar(&since, "since", "", "ISO timestamp prefix filter (e.g. 2026-06-01)")

	cmd.AddCommand(tail, jsonCmd)
	return cmd
}

// ── stats ─────────────────────────────────────────────────────────────────────

// latencyRow is the shape --latency --json emits. Percentiles come from a
// sketch, so they are estimates with a stated relative-error bound rather than
// exact values, the field names say so.
type latencyRow struct {
	Model    string  `json:"model"`
	Tier     int     `json:"tier"`
	Calls    int64   `json:"calls"`
	P50Est   float64 `json:"p50_ms_est"`
	P90Est   float64 `json:"p90_ms_est"`
	P99Est   float64 `json:"p99_ms_est"`
	RelErr   float64 `json:"relative_error_bound"`
	Explored int64   `json:"explored"`
}

// mergeByModel folds every day's rollup into one per (model, tier). Sketches
// merge, which is the only reason a per-day store can answer an all-time p99.
func mergeByModel(rows []rollup.Row) []latencyRow {
	type key struct {
		model string
		tier  int
	}
	acc := map[key]*rollup.Row{}
	for i := range rows {
		r := rows[i]
		k := key{r.Model, r.Tier}
		cur := acc[k]
		if cur == nil {
			c := r
			if c.Latency != nil {
				c.Latency = c.Latency.Clone()
			}
			acc[k] = &c
			continue
		}
		cur.Calls += r.Calls
		cur.Explored += r.Explored
		if cur.Latency != nil && r.Latency != nil {
			_ = cur.Latency.Merge(r.Latency)
		}
	}
	out := make([]latencyRow, 0, len(acc))
	for k, v := range acc {
		lr := latencyRow{Model: k.model, Tier: k.tier, Calls: v.Calls, Explored: v.Explored}
		if v.Latency != nil {
			lr.P50Est, lr.P90Est, lr.P99Est = v.Latency.Quantile(0.5), v.Latency.Quantile(0.9), v.Latency.Quantile(0.99)
			lr.RelErr = v.Latency.Alpha
		}
		out = append(out, lr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Calls > out[j].Calls })
	return out
}

func rollupLatencyJSON(rows []rollup.Row) []latencyRow { return mergeByModel(rows) }

func renderLatency(rows []rollup.Row) {
	merged := mergeByModel(rows)
	if len(merged) == 0 {
		fmt.Fprintln(stdout, "No dispatches recorded yet.")
		return
	}
	fmt.Fprintf(stdout, "%-28s %5s %8s %10s %10s %10s %9s\n", "MODEL", "TIER", "CALLS", "P50 ms", "P90 ms", "P99 ms", "EXPLORED")
	for _, r := range merged {
		fmt.Fprintf(stdout, "%-28s %5d %8d %10.0f %10.0f %10.0f %9d\n",
			truncateMiddle(r.Model, 28), r.Tier, r.Calls, r.P50Est, r.P90Est, r.P99Est, r.Explored)
	}
	if len(merged) > 0 {
		fmt.Fprintf(stdout, "\nPercentiles are sketch estimates, accurate to +/-%.1f%% relative.\n", merged[0].RelErr*100)
	}
}

// truncateMiddle keeps both ends of a model id, which is where the
// distinguishing parts live (provider prefix and version suffix).
func truncateMiddle(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n < 5 {
		return s[:n]
	}
	half := (n - 1) / 2
	return s[:half] + "\u2026" + s[len(s)-(n-half-1):]
}

func cmdStats() *cobra.Command {
	var (
		days      int
		byModel   bool
		byTier    bool
		byDay     bool
		swarmOnly bool
		sessionID string
		jsonOut   bool
		latency   bool
	)

	printJSON := func(v any) {
		raw, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintln(stdout, string(raw))
	}

	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Spend analytics, model, tier, day, and swarm breakdowns",
		Long: `hyctl stats shows cost.jsonl summaries with rich grouping options.

Examples:
  hyctl stats                  # today summary
  hyctl stats --days 7         # last 7 days, grouped by model
  hyctl stats --model          # all-time by model
  hyctl stats --tier           # all-time by tier
  hyctl stats --day            # all-time by day
  hyctl stats --swarm          # swarm-only stats + winner rate
  hyctl stats --session <id>   # single session/task breakdown
  hyctl stats --json           # machine-readable output`,
		RunE: func(_ *cobra.Command, _ []string) error {
			// Percentiles come from rollups, not raw rows: a mean latency
			// answers nothing, and keeping every wall_ms to compute p99 is
			// what internal/sketch exists to avoid (#624).
			if latency {
				rows, err := rollup.Refresh(cost.DefaultLogPath(), rollup.DefaultPath())
				if err != nil {
					return err
				}
				if jsonOut {
					printJSON(rollupLatencyJSON(rows))
					return nil
				}
				renderLatency(rows)
				return nil
			}

			all, err := cost.LoadAll()
			if err != nil {
				return err
			}

			// Session filter takes priority.
			if sessionID != "" {
				var rows []cost.Row
				for _, r := range all {
					if r.TaskID == sessionID || r.RunID == sessionID {
						rows = append(rows, r)
					}
				}
				if len(rows) == 0 {
					return fmt.Errorf("no entries found for session %q", sessionID)
				}
				groups := cost.ByModel(rows)
				if jsonOut {
					printJSON(groups)
					return nil
				}
				cost.RenderStatsTable(fmt.Sprintf("session %s", sessionID), groups)
				return nil
			}

			rows := cost.FilterDays(all, days)

			period := "all time"
			if days > 0 {
				period = fmt.Sprintf("last %d days", days)
			} else if days == 0 && !byModel && !byTier && !byDay && !swarmOnly {
				// Default: today
				rows = cost.FilterDays(all, 1)
				period = "today"
			}

			if swarmOnly {
				s := cost.SwarmStats(rows)
				if jsonOut {
					printJSON(s)
					return nil
				}
				cost.RenderSwarmStats(s)
				return nil
			}

			if byDay {
				groups := cost.ByDay(rows)
				if jsonOut {
					printJSON(groups)
					return nil
				}
				cost.RenderStatsTable(period+" · by day", groups)
				return nil
			}

			if byTier {
				groups := cost.GroupBy(rows, func(r cost.Row) string {
					if r.Tier == 0 {
						return "unknown"
					}
					return fmt.Sprintf("tier-%d", r.Tier)
				})
				if jsonOut {
					printJSON(groups)
					return nil
				}
				cost.RenderStatsTable(period+" · by tier", groups)
				return nil
			}

			// Default grouping: by model.
			groups := cost.ByModel(rows)
			if jsonOut {
				printJSON(groups)
				return nil
			}
			cost.RenderStatsTable(period+" · by model", groups)

			// Append swarm summary if any swarm rows exist.
			s := cost.SwarmStats(rows)
			if s.Runs > 0 {
				cost.RenderSwarmStats(s)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&days, "days", 0, "show last N days (0 = today by default)")
	cmd.Flags().BoolVar(&byModel, "model", false, "group by model (default grouping)")
	cmd.Flags().BoolVar(&byTier, "tier", false, "group by tier")
	cmd.Flags().BoolVar(&byDay, "day", false, "group by calendar day")
	cmd.Flags().BoolVar(&swarmOnly, "swarm", false, "swarm-only stats: winner rate, avg wall time, mode breakdown")
	cmd.Flags().StringVar(&sessionID, "session", "", "filter to a single task_id or run_id")
	cmd.Flags().BoolVar(&latency, "latency", false, "latency percentiles per model, from mergeable sketches (see internal/rollup)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

// ── pricing ───────────────────────────────────────────────────────────────────

func cmdPricing() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pricing",
		Short: "Manage live model pricing data (OpenRouter cache)",
	}
	cmd.AddCommand(cmdPricingRefresh(), cmdPricingList())
	return cmd
}

func cmdPricingRefresh() *cobra.Command {
	return &cobra.Command{
		Use:   "refresh",
		Short: "Force-fetch latest pricing from OpenRouter and update local cache",
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(stderr, "Fetching pricing from OpenRouter…")
			n, err := pricing.Refresh()
			if err != nil {
				return fmt.Errorf("pricing refresh: %w", err)
			}
			fmt.Fprintf(stdout, "Cached pricing for %d models.\n", n)
			return nil
		},
	}
}

func cmdPricingList() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "list [filter]",
		Short: "List all models and their $/1M token rates (sorted alphabetically)",
		RunE: func(cmd *cobra.Command, args []string) error {
			db := pricing.Load()
			// Hoist filter once, db.Models() is already sorted.
			filter := strings.ToLower(strings.Join(args, " "))

			type row struct {
				Model string `json:"model"`
				pricing.ModelPrice
				Source string `json:"source"` // "openrouter" or "tier"
			}
			// Must start as [] not nil: JSON-encoded nil is `null`, and a script
			// treating this as an array (docs/pricing.md's whole audience) breaks
			// on a filter that matches nothing (#505).
			rows := []row{}
			for _, m := range db.Models() {
				if filter != "" && !strings.Contains(m, filter) {
					continue
				}
				p, _ := db.ModelPrice(m)
				rows = append(rows, row{m, p, "openrouter"})
			}
			// Tier pricing is what prices CLI-agent heads (claude-core,
			// opus-thinking, …), they never appear in OpenRouter's catalog, so
			// without this merge they can never show up here at all, and a
			// fresh/offline install (no cache, no network) shows a fully empty
			// table instead of the tier fallback that's actually pricing calls.
			for _, te := range db.TierEntries() {
				if filter != "" && !strings.Contains(strings.ToLower(te.ID), filter) {
					continue
				}
				rows = append(rows, row{te.ID, te.ModelPrice, "tier"})
			}

			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(rows)
			}

			fmt.Fprintf(stdout, "%-45s  %10s  %11s  %11s  %11s  %s\n",
				"Model", "In $/1M", "Out $/1M", "Read $/1M", "Write $/1M", "Source")
			fmt.Fprintln(stdout, strings.Repeat("─", 108))
			for _, r := range rows {
				fmt.Fprintf(stdout, "%-45s  %10.4f  %11.4f  %11s  %11s  %s\n", r.Model, r.InputPerMillion,
					r.OutputPerMillion, cacheRate(r.CacheReadPerMillion), cacheRate(r.CacheWritePerMillion), r.Source)
			}
			if len(rows) == 0 {
				fmt.Fprintln(stdout, "(no models matched)")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output as JSON")
	return cmd
}

// cacheRate prints a cache rate, or "-" when the model lists none.
func cacheRate(r *float64) string {
	if r == nil {
		return "-"
	}
	return fmt.Sprintf("%.4f", *r)
}

// ── trust ───────────────────────────────────────────────────────────────────────

func cmdTrust() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trust",
		Short: "Confidence layer: source calibration and defect-cost (Trust Control Plane)",
	}
	cmd.AddCommand(cmdTrustCalibration(), cmdTrustRecord(), cmdTrustOutcome(), cmdTrustReliability(), cmdTrustJoint(), cmdTrustCertifyTable(), cmdTrustDefect(),
		cmdTrustStats(), cmdTrustExplain(), cmdTrustBenchmark())
	return cmd
}

func cmdTrustBenchmark() *cobra.Command {
	var trials int
	var seed int64
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "benchmark",
		Short: "Measure the SPRT ensemble on a synthetic suite (the [MEASURED] Law 3 numbers)",
		RunE: func(_ *cobra.Command, _ []string) error {
			r := trust.Benchmark(trials, seed)
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(r)
			}
			fmt.Fprintf(stdout, "\n  Hydra Trust Benchmark, %d trials/case (vs fixed-%d swarm)\n", r.Trials, r.FixedN)
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", 62))
			fmt.Fprintf(stdout, "  %-18s %10s %10s %12s\n", "workload", "samples", "accuracy", "vs fixed-N")
			row := func(c trust.BenchCase) {
				fmt.Fprintf(stdout, "  %-18s %10.2f %9.1f%% %11.0f%%\n", c.Label, c.MeanSamples, c.Accuracy*100, c.SavedPct)
			}
			for _, c := range r.Cases {
				row(c)
			}
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", 62))
			row(r.Blended)
			fmt.Fprintln(stdout)
			return nil
		},
	}
	cmd.Flags().IntVar(&trials, "trials", 20000, "trials per difficulty")
	cmd.Flags().Int64Var(&seed, "seed", 42, "PRNG seed (fixed → reproducible)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

func cmdTrustStats() *cobra.Command {
	var days int
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "SPRT run rollup: samples saved vs fixed-N, auto-clear rate, achieved vs target confidence",
		RunE: func(_ *cobra.Command, _ []string) error {
			runs, err := trust.LoadRuns(trust.DefaultLogPath())
			if err != nil {
				return err
			}
			if days > 0 {
				cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
				kept := runs[:0]
				for _, r := range runs {
					if r.TS >= cutoff {
						kept = append(kept, r)
					}
				}
				runs = kept
			}
			s := trust.Aggregate(runs, 5) // compare against a fixed-5 swarm
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(s)
			}
			if s.Runs == 0 {
				fmt.Fprintln(stdout, "\n  No SPRT runs yet. Try `hyctl dispatch --confidence 0.95 \"...\"`.")
				return nil
			}
			fmt.Fprintf(stdout, "\n  Trust stats (%d runs)\n", s.Runs)
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", 52))
			fmt.Fprintf(stdout, "  mean samples        %.2f  (vs fixed-%d swarm)\n", s.MeanSamples, s.FixedSwarmN)
			fmt.Fprintf(stdout, "  samples saved       %.0f%%\n", s.SamplesSavedPct)
			fmt.Fprintf(stdout, "  auto-cleared        %.0f%%  (reached target without a human)\n", s.AutoClearedPct)
			fmt.Fprintf(stdout, "  confidence          target %.1f%% → achieved %.1f%%\n",
				s.MeanTargetConf*100, s.MeanFinalConf*100)
			fmt.Fprintf(stdout, "  total spend         $%.4f\n", s.TotalCostUSD)
			// "samples saved 47%" reads as a win directly above a number saying
			// nothing was learned. Said plainly rather than left to be inferred.
			if warn := stalledConfidence(s.MeanFinalConf, s.AutoClearedPct); warn != "" {
				fmt.Fprintf(stdout, "\n  %s\n", warnStyle.Render(warn))
			}
			fmt.Fprintln(stdout)
			return nil
		},
	}
	cmd.Flags().IntVar(&days, "days", 0, "only include runs from the last N days")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

func cmdTrustExplain() *cobra.Command {
	return &cobra.Command{
		Use:   "explain <task_hash>",
		Short: "Show the LLR ledger for a past SPRT run, why it stopped where it did",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			runs, err := trust.LoadRuns(trust.DefaultLogPath())
			if err != nil {
				return err
			}
			for i := len(runs) - 1; i >= 0; i-- { // newest match first
				r := runs[i]
				if r.TaskHash != args[0] {
					continue
				}
				fmt.Fprintf(stdout, "\n  task %s  ·  domain %s  ·  %s\n", r.TaskHash, r.Domain, r.TS)
				fmt.Fprintf(stdout, "  target %.1f%% → achieved %.1f%%  ·  %d samples  ·  %s\n\n",
					r.TargetConf*100, r.FinalConf*100, r.Samples, r.Decision)
				fmt.Fprintf(stdout, "  %-28s  %-9s  %8s  %10s\n", "SOURCE", "VERDICT", "LLR", "Λ AFTER")
				fmt.Fprintln(stdout, "  "+strings.Repeat("─", 60))
				for _, e := range r.Ledger {
					verdict := "agree"
					if !e.Agreed {
						verdict = "disagree"
					}
					fmt.Fprintf(stdout, "  %-28.28s  %-9s  %+8.3f  %+10.3f\n", e.Source, verdict, e.LLR, e.LambdaAfter)
				}
				if note := ledgerNote(r.Ledger); note != "" {
					fmt.Fprintf(stdout, "  %s\n", dimStyle.Render(note))
				}
				// Every answer stays under test for the whole run, so the losing
				// ones carry real evidence and are worth seeing (#778). Runs
				// logged before that are ledger-only and print nothing here.
				if len(r.Hypotheses) > 0 {
					fmt.Fprintf(stdout, "\n  %-40s  %6s  %10s  %s\n", "HYPOTHESIS", "VOTES", "Λ", "CONFIDENCE")
					fmt.Fprintln(stdout, "  "+strings.Repeat("─", 74))
					for _, h := range r.Hypotheses {
						fmt.Fprintf(stdout, "  %-40.40s  %6d  %+10.3f  %9.1f%%\n",
							truncLabel(strings.Join(strings.Fields(h.Answer), " "), 40), h.Votes, h.Lambda, h.Confidence*100)
					}
				}
				fmt.Fprintln(stdout)
				return nil
			}
			return fmt.Errorf("no run found with task_hash %q", args[0])
		},
	}
}

func cmdTrustCalibration() *cobra.Command {
	var domain string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "calibration",
		Short: "Per-source sensitivity / specificity / diagnostic power (D)",
		RunE: func(_ *cobra.Command, _ []string) error {
			cal, err := trust.New(trust.DefaultPath())
			if err != nil {
				return err
			}
			stats := cal.Report()
			if domain != "" {
				filtered := stats[:0]
				for _, s := range stats {
					if s.Domain == trust.Domain(domain) {
						filtered = append(filtered, s)
					}
				}
				stats = filtered
			}
			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(stats)
			}
			if len(stats) == 0 {
				fmt.Fprintln(stdout, "\n  No calibration recorded yet. Feed outcomes with `hyctl trust record`.")
				return nil
			}
			fmt.Fprintf(stdout, "\n  %-28s %-16s %6s %6s %7s %7s %8s   %11s %-10s %s\n",
				"Source", "Domain", "n", "neg", "se", "sp", "D(nats)", "since", "changed", "recovered")
			fmt.Fprintln(stdout, "  "+strings.Repeat("─", 120))
			mute, recent := 0, 0
			weekAgo := time.Now().AddDate(0, 0, -7)
			for _, s := range stats {
				mark := ""
				if !s.Discriminating {
					mute++
					mark = " ·"
				}
				changed, recovered := "", ""
				if !s.Recovered.IsZero() {
					recovered = s.Recovered.Local().Format(time.DateOnly)
				}
				if !s.Changed.IsZero() {
					changed = s.Changed.Local().Format(time.DateOnly)
					if s.Changed.After(weekAgo) {
						recent++
					}
				}
				// The mark stays beside D, the number it explains.
				fmt.Fprintf(stdout, "  %-28.28s %-16s %6.0f %6.0f %7.3f %7.3f %8.3f%-2s %11s %-10s %s\n",
					s.Source, truncLabel(s.Domain, 16), s.N, s.Neg, s.Se, s.Sp, s.D, mark,
					fmt.Sprintf("%d/%d", s.SinceCorrect, s.SinceTotal), changed, recovered)
			}
			if recent > 0 {
				fmt.Fprintf(stdout, "\n  %s\n", warnStyle.Render(fmt.Sprintf(
					"%d of %d cells changed in the last 7 days. since is the record after the change: "+
						"of the answers a source backed, how many were right.",
					recent, len(stats))))
			}
			// A source that has only ever answered one way has not discriminated,
			// so it carries no information whatever its accuracy and its LLR is 0.
			// The rates still print, because they are what the counts say; they
			// are a shape rather than a reading, which is what the mark means.
			if mute > 0 {
				fmt.Fprintf(stdout, "\n  %s\n", warnStyle.Render(fmt.Sprintf(
					"· %d of %d cells have verdicts in one direction only, so they contribute 0 nats and "+
						"the se/sp beside them describe the prior, not the source. Evidence in both "+
						"directions comes from an ensemble run whose answer was later verified; attach "+
						"one with `hyctl trust outcome <task_hash>`.",
					mute, len(stats))))
			}
			// A family whose members have converged on effectively one vote is a
			// coordination risk the se/sp table above cannot show, two "sources"
			// that always agree are one opinion, not confirming evidence.
			coPath := trust.DefaultCoAgreementPath()
			coupling := trust.AllFamilyCoupling(coPath)
			for _, fam := range trust.KnownFamilies(coPath) {
				if r := coupling[fam]; r.Warn {
					fmt.Fprintf(stdout, "\n  %s\n", warnStyle.Render(fmt.Sprintf(
						"false-consensus warning: %q's members measured J=%.2f, effectively one vote, not independent confirmation", fam, r.J)))
				}
			}
			fmt.Fprintln(stdout)
			return nil
		},
	}
	cmd.Flags().StringVar(&domain, "domain", "", "filter to one domain")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

func cmdTrustRecord() *cobra.Command {
	var source, domain, outcome string
	var saidCorrect bool
	cmd := &cobra.Command{
		Use:   "record",
		Short: "Record a source's verdict + ground-truth outcome to train calibration",
		RunE: func(_ *cobra.Command, _ []string) error {
			o := trust.ParseOutcome(outcome)
			if o == trust.OutcomeUnknown {
				return fmt.Errorf("--outcome must be correct|incorrect (got %q)", outcome)
			}
			if source == "" {
				return fmt.Errorf("--source is required")
			}
			if domain == "" {
				return fmt.Errorf("--domain is required")
			}
			cal, err := trust.New(trust.DefaultPath())
			if err != nil {
				return err
			}
			if reason, bad := trust.UnreadableSourceKey(source); bad {
				fmt.Fprintf(stdout, "  %s\n", warnStyle.Render(fmt.Sprintf(
					"source %q: %s. `hyctl probe` lists the IDs the router uses.", source, reason)))
			}
			if err := cal.Update(source, domain, saidCorrect, o); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  recorded: %s/%s said_correct=%v outcome=%s → D=%.3f nats\n",
				source, domain, saidCorrect, outcome, cal.D(source, domain))
			return nil
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "evidence source: a head ID from hyctl probe (e.g. ollama/qwen3:4b), or verifier:<name>")
	cmd.Flags().StringVar(&domain, "domain", "", "task domain")
	cmd.Flags().BoolVar(&saidCorrect, "said-correct", false, "the source's raw verdict")
	cmd.Flags().StringVar(&outcome, "outcome", "", "ground truth: correct|incorrect")
	return cmd
}

func cmdTrustOutcome() *cobra.Command {
	var outcome string
	cmd := &cobra.Command{
		Use:   "outcome <task_hash>",
		Short: "Attach ground truth to a past SPRT run, training every source that voted in it",
		Long: "Replays a logged run's LLR ledger into calibration now that the answer is known.\n" +
			"Unlike `hyctl trust record`, which can only ever say a source was right or wrong about\n" +
			"its own answer, this records the dissenters too, and a source that disagreed with a\n" +
			"candidate later verified incorrect is the only observation that can move specificity.",
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			o := trust.ParseOutcome(outcome)
			if o == trust.OutcomeUnknown {
				return fmt.Errorf("--outcome must be correct|incorrect (got %q)", outcome)
			}
			runs, err := trust.LoadRuns(trust.DefaultLogPath())
			if err != nil {
				return err
			}
			for i := len(runs) - 1; i >= 0; i-- { // newest match first
				r := runs[i]
				if r.TaskHash != args[0] {
					continue
				}
				if len(r.Ledger) == 0 {
					return fmt.Errorf("run %s has no ledger, nothing to train from", r.TaskHash)
				}
				// One ledger is one body of evidence, so replaying it a second
				// time counts every vote twice. A run with no span predates the
				// marker and keeps the old behaviour (#1144).
				if done, aErr := trust.IsApplied(trust.AppliedPath(), r.SpanID); aErr == nil && done {
					return fmt.Errorf("run %s has already been trained from (span %s); "+
						"replaying it would count every vote twice", r.TaskHash, r.SpanID)
				}
				cal, err := trust.New(trust.DefaultPath())
				if err != nil {
					return err
				}
				n, err := trust.ApplyRunOutcome(cal, r.Domain, r.Ledger, o)
				if err != nil {
					return err
				}
				if r.SpanID != "" {
					_ = trust.MarkApplied(trust.AppliedPath(), r.SpanID, o)
					truth := evalset.Truth{SpanID: r.SpanID, Outcome: evalset.OutcomeIncorrect, Source: "trust outcome"}
					if o == trust.OutcomeCorrect {
						truth.Outcome = evalset.OutcomeCorrect
					}
					if tErr := evalset.AddTruth(evalset.VerdictsPath(), truth); tErr != nil {
						fmt.Fprintf(stdout, "  %s\n", dimStyle.Render("verdict log: "+tErr.Error()))
					}
				}
				fmt.Fprintf(stdout, "\n  run %s  ·  domain %s  ·  outcome %s\n", r.TaskHash, r.Domain, outcome)
				fmt.Fprintf(stdout, "  recorded %d of %d ledger entries\n\n", n, len(r.Ledger))
				fmt.Fprintf(stdout, "  %-28s %-9s %7s %7s %8s\n", "SOURCE", "VERDICT", "se", "sp", "D(nats)")
				fmt.Fprintln(stdout, "  "+strings.Repeat("─", 64))
				for _, e := range r.Ledger {
					verdict := "agree"
					if !e.Agreed {
						verdict = "disagree"
					}
					st := calibFor(cal, e.Source, r.Domain)
					fmt.Fprintf(stdout, "  %-28.28s %-9s %7.3f %7.3f %8.3f\n", e.Source, verdict, st.Se, st.Sp, st.D)
				}
				fmt.Fprintln(stdout)
				return nil
			}
			return fmt.Errorf("no run found with task_hash %q", args[0])
		},
	}
	cmd.Flags().StringVar(&outcome, "outcome", "", "ground truth for the run's answer: correct|incorrect")
	_ = cmd.MarkFlagRequired("outcome")
	return cmd
}

// calibFor picks one cell out of a Report, so the outcome command can show what
// each voter's rates became without a second Calibrator accessor.
func calibFor(cal *trust.Calibrator, source, domain string) trust.Stat {
	for _, s := range cal.Report() {
		if s.Source == source && s.Domain == trust.Domain(domain) {
			return s
		}
	}
	return trust.Stat{Source: source, Domain: domain}
}

func cmdTrustDefect() *cobra.Command {
	var domain, file, graphPath string
	var blast float64
	var irreversible, pii, production, jsonOut bool
	cmd := &cobra.Command{
		Use:   "defect",
		Short: "Preview the modeled cost of a wrong answer + the confidence it demands",
		RunE: func(_ *cobra.Command, _ []string) error {
			dm := trust.NewDefectModel()

			// --file derives blast radius from the code dependency graph,
			// overriding --blast when a graph is available.
			blastSource := "flag"
			if file != "" {
				g, err := graph.Load(graphPath)
				if err != nil {
					return err
				}
				blast = g.BlastRadiusForFile(file)
				// A miss here still yields the 1.0 default, indistinguishable
				// from a genuinely-measured low-risk file unless the source
				// tag says so (#448).
				if g.Empty() || !g.Knows(file) {
					blastSource = "graph:miss"
				} else {
					blastSource = "graph"
				}
			}
			// NaN/+Inf would otherwise render as a nonsensical "$NaN" / "NaN%"
			// recommendation in text mode and crash json.Encode outright
			// ("json: unsupported value: NaN") in --json mode (#501).
			if math.IsNaN(blast) || math.IsInf(blast, 0) {
				return fmt.Errorf("--blast must be a finite number, got %v", blast)
			}

			task := trust.Task{
				Domain:       domain,
				BlastRadius:  blast,
				Irreversible: irreversible,
				TouchesPII:   pii,
				Production:   production,
			}
			// CostUSD/RequiredConfidence clamp BlastRadius<=0 to 1.0 internally;
			// display that same clamped value rather than the raw input, or a
			// `--blast 0` run shows "blast=0.00" next to a cost/confidence that
			// was actually computed at 1.0 (#501).
			usedBlast := trust.NormalizeBlastRadius(blast)
			cost := dm.CostUSD(task)
			conf := dm.RequiredConfidence(task)

			if jsonOut {
				return json.NewEncoder(os.Stdout).Encode(map[string]any{
					"domain": domain, "blast_radius": usedBlast, "blast_source": blastSource,
					"irreversible": irreversible, "pii": pii, "production": production,
					"defect_cost_usd": cost, "required_confidence": conf,
				})
			}
			fmt.Fprintf(stdout, "  defect cost ≈ $%.2f  (blast=%.2f [%s] irreversible=%v pii=%v prod=%v)\n",
				cost, usedBlast, blastSource, irreversible, pii, production)
			fmt.Fprintf(stdout, "  → demands confidence ≥ %.1f%%  (use with: hyctl dispatch --confidence %.3f)\n",
				conf*100, conf)
			return nil
		},
	}
	cmd.Flags().StringVar(&domain, "domain", "", "task domain")
	cmd.Flags().Float64Var(&blast, "blast", 1.0, "blast-radius multiplier (ignored when --file is set)")
	cmd.Flags().StringVar(&file, "file", "", "derive blast radius from this file's dependents in the code graph")
	cmd.Flags().StringVar(&graphPath, "graph", "graph.json", "path to the dependency graph (graph.json)")
	cmd.Flags().BoolVar(&irreversible, "irreversible", false, "change cannot be cheaply undone")
	cmd.Flags().BoolVar(&pii, "pii", false, "task handles personal data")
	cmd.Flags().BoolVar(&production, "production", false, "target is production")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")
	return cmd
}

// ── styles ────────────────────────────────────────────────────────────────────

var (
	cortexStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	dimStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	warnStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	okStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
)

// ── ask ───────────────────────────────────────────────────────────────────────

// cmdAsk answers the tasks Hydra parked waiting on a human.
//
// The desktop app grows its own surface for these (#583), but hyctl is the
// whole interface for anyone not running the app, without this a policy that
// asks can park a task nothing is able to resume.
func cmdAsk() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ask",
		Short: "See and answer tasks waiting on your decision",
		Long: "A ledger policy can answer `ask` instead of allow or deny. Dispatch then stops\n" +
			"before running anything and parks the task until you answer it here.",
	}

	var jsonOut bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List tasks waiting on an answer",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			qs, err := pending.List()
			// Reported, not returned: an unreadable file must not hide the
			// questions that are readable, or a parked task gets forgotten
			// because a different one is corrupt.
			if err != nil {
				fmt.Fprintf(stderr, "  %s %v\n", warnStyle.Render("⚠"), err)
			}
			if jsonOut {
				if qs == nil {
					qs = []pending.Question{}
				}
				return json.NewEncoder(os.Stdout).Encode(qs)
			}
			if len(qs) == 0 {
				fmt.Fprintf(stdout, "\n  %s\n\n", dimStyle.Render("nothing is waiting on you"))
				return nil
			}
			fmt.Fprintln(stdout)
			for _, q := range qs {
				fmt.Fprintf(stdout, "  %s  %s  %s\n",
					cortexStyle.Render(q.TaskID),
					dimStyle.Render(q.Head),
					dimStyle.Render("asked "+humanAge(time.Since(q.AskedAt))))
				fmt.Fprintf(stdout, "    %s\n\n", q.Question)
			}
			fmt.Fprintf(stdout, "  %s\n\n", dimStyle.Render("answer with: hyctl ask answer <task-id> \"...\""))
			return nil
		},
	}
	list.Flags().BoolVar(&jsonOut, "json", false, "machine-readable JSON output")

	answer := &cobra.Command{
		Use:   "answer <task-id> <answer>",
		Short: "Answer a parked task and run it",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := dispatch.New(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			res, err := d.Resume(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "  %s %s  %dms\n",
				cortexStyle.Render("▶"),
				dimStyle.Render(res.Head.Name),
				res.Duration.Milliseconds())
			fmt.Fprintln(stdout, dimStyle.Render("  "+strings.Repeat("─", 56)))
			fmt.Fprintf(stdout, "\n%s\n\n", res.Output)
			return nil
		},
	}

	decline := &cobra.Command{
		Use:   "decline <task-id> [reason]",
		Short: "Refuse a parked task without running it",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			reason := ""
			if len(args) == 2 {
				reason = args[1]
			}
			if err := dispatch.Decline(args[0], reason); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "\n  %s %s\n\n", dimStyle.Render("declined"), args[0])
			return nil
		},
	}

	cmd.AddCommand(list, answer, decline)
	return cmd
}

// humanAge renders a duration the way a person reads an age, not a Go Duration.
func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// printAuditDetail prints one evidence line under an audited server.
func printAuditDetail(category, detail string) {
	fmt.Fprintf(stdout, "               %-11s %s\n", category, detail)
}

// printToolReport shows what a server's tool descriptions say, or that nothing was read (#1303).
func printToolReport(e mcpregistry.AuditEntry) {
	if !e.ToolsChecked {
		missing := "not checked, no tools/list snapshot at " + mcpregistry.ToolsSnapshotPath(e.Name)
		printAuditDetail("tools", warnStyle.Render(missing))
		return
	}
	for _, f := range e.ToolFindings {
		printAuditDetail("tools", warnStyle.Render(f.String()))
	}
	if e.ToolDrift == nil {
		return
	}
	changedAt := e.ToolDrift.At.Format(time.DateOnly)
	printAuditDetail("tool drift", warnStyle.Render("tools changed on "+changedAt))
	for _, c := range e.ToolDrift.Changes {
		for _, line := range c.Lines() {
			printAuditDetail("", dimStyle.Render(line))
		}
	}
}
