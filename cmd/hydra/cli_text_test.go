// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// walkCommands visits every command under c, c included.
func walkCommands(c *cobra.Command, visit func(*cobra.Command)) {
	visit(c)
	for _, sub := range c.Commands() {
		walkCommands(sub, visit)
	}
}

// pflag takes a backticked word in a flag's help as the name of its value, so
// `hyctl policy ner` in the text printed "--redact hyctl policy ner" (#2374).
func TestCLI_FlagHelpHasNoBackticks(t *testing.T) {
	walkCommands(rootCmd(), func(c *cobra.Command) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if strings.Contains(f.Usage, "`") {
				name, _ := pflag.UnquoteUsage(f)
				t.Errorf("%s --%s shows its value as %q: take the backticks out of its help", c.CommandPath(), f.Name, name)
			}
		})
	})
}

// constText is e's text, with anything not known until run time as "X".
func constText(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.BasicLit:
		if s, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
			return s
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			return constText(e.X) + constText(e.Y)
		}
	case *ast.ParenExpr:
		return constText(e.X)
	}
	return "X"
}

// programText is every string the non-test Go files under dir can print, by position.
func programText(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		set := token.NewFileSet()
		f, err := parser.ParseFile(set, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n.(type) {
			case *ast.BinaryExpr, *ast.BasicLit:
				if s := constText(n.(ast.Expr)); strings.Contains(s, "hyctl ") {
					out[set.Position(n.Pos()).String()] = s
				}
				return false
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

var (
	quotedCommand = regexp.MustCompile("`hyctl ([^`]+)`")
	plainCommand  = regexp.MustCompile("(?:^|[^`\\w])hyctl ([a-z][^`\n;·,]*)")
	flagWord      = regexp.MustCompile(`^\[?--([a-z][a-z0-9-]*)`)
	commandWord   = regexp.MustCompile(`^[a-z][a-z-]*$`)
)

// suggestionError says why a suggested command would be refused. exact is a
// command written as one, whose every word counts; prose is checked for flags only.
func suggestionError(line string, exact bool) string {
	c := rootCmd()
	c.InitDefaultHelpFlag()
	c.InitDefaultVersionFlag()
	words := strings.Fields(line)
	for len(words) > 0 {
		sub, _, err := c.Find(words[:1])
		if err != nil || sub == c {
			break
		}
		c, words = sub, words[1:]
	}
	if len(words) > 0 && exact && c.HasSubCommands() && commandWord.MatchString(words[0]) {
		return c.CommandPath() + " has no command " + words[0]
	}
	if !c.HasParent() && !exact {
		return "" // "hyctl prints ...": a sentence, not a command
	}
	for _, w := range words {
		if w == "--" {
			break // what follows is another program's command line
		}
		m := flagWord.FindStringSubmatch(w)
		if m != nil && m[1] != "help" && c.Flags().Lookup(m[1]) == nil && c.InheritedFlags().Lookup(m[1]) == nil {
			return c.CommandPath() + " has no flag --" + m[1]
		}
	}
	return ""
}

// `trust stats` told people to run dispatch with a --prompt flag it does not
// have (#2374). Every command the program's own text suggests has to exist.
func TestCLI_EverySuggestedCommandExists(t *testing.T) {
	checked := 0
	for _, dir := range []string{".", filepath.Join("..", "..", "internal")} {
		for at, text := range programText(t, dir) {
			for _, m := range quotedCommand.FindAllStringSubmatch(text, -1) {
				checked++
				if why := suggestionError(m[1], true); why != "" {
					t.Errorf("%s suggests `hyctl %s`: %s", at, m[1], why)
				}
			}
			for _, m := range plainCommand.FindAllStringSubmatch(text, -1) {
				checked++
				if why := suggestionError(m[1], false); why != "" {
					t.Errorf("%s suggests hyctl %s: %s", at, m[1], why)
				}
			}
		}
	}
	if checked < 50 {
		t.Fatalf("found %d suggested commands, so this checks almost nothing", checked)
	}
	t.Logf("%d suggested commands checked", checked)
}
