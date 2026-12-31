// SPDX-License-Identifier: MIT

package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/util"
)

// byName is every tool a run can ask for.
var byName = map[string]func(Env) loop.Tool{
	"run": Run, "read": Read, "edit": Edit, "list": List, "search": Search, "notes": Notes,
}

// Profiles name tool sets. ReadOnly reads documents and writes only its notes.
const (
	ReadOnly = "read"
	Code     = "code"
)

var profiles = map[string][]string{
	ReadOnly: {"read", "list", "search", "notes"},
	Code:     {"run", "read", "edit", "notes"},
}

// nonCode are the kinds of work that read documents rather than change them.
var nonCode = map[string]bool{"extraction": true, "summary": true, "answer": true, "writing": true}

// ProfileFor is the default tool set for a kind of work; a dotted kind goes by its first part.
func ProfileFor(kind string) string {
	top, _, _ := strings.Cut(kind, ".")
	if nonCode[top] {
		return ReadOnly
	}
	return Code
}

// Select builds the tools spec names: a profile name, or tool names joined by commas.
func Select(env Env, spec string) ([]loop.Tool, error) {
	names, ok := profiles[spec]
	if !ok {
		names = strings.Split(spec, ",")
	}
	out := make([]loop.Tool, 0, len(names))
	for _, n := range names {
		mk, ok := byName[strings.TrimSpace(n)]
		if !ok {
			return nil, fmt.Errorf("no tool %q; tools are %s, profiles %s", n, keys(byName), keys(profiles))
		}
		out = append(out, mk(env))
	}
	return out, nil
}

func keys[V any](m map[string]V) string {
	k := make([]string, 0, len(m))
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return strings.Join(k, ", ")
}

type listTool struct{ env Env }

// List is every file under the task directory, hidden directories skipped.
func List(env Env) loop.Tool { return listTool{env} }

func (listTool) Def() loop.ToolDef {
	return def("list", "List the files in the task directory.", `{"type":"object","properties":{}}`)
}

func (t listTool) Call(context.Context, json.RawMessage) (string, error) {
	out := newClip(t.env.cap())
	hidden, err := t.env.walk(func(path string, _ *os.Root) error {
		_, err := fmt.Fprintln(out, path)
		return err
	})
	return out.String() + hiddenNote(hidden), err
}

// hiddenNote tells the model that files were left out, or it takes the list for whole.
func hiddenNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("\n[%d file(s) not shown: denied by the workspace rules]", n)
}

// walk visits each regular file under the task directory through os.Root, and
// counts the ones a workspace rule denies instead of visiting them.
func (e Env) walk(visit func(path string, root *os.Root) error) (hidden int, err error) {
	scope, _, err := e.scope()
	if err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(e.Dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path != "." && strings.HasPrefix(d.Name(), "."):
			return fs.SkipDir
		case !d.Type().IsRegular():
			return nil
		case scope.CheckRead(filepath.FromSlash(path)) != nil:
			hidden++
			return nil
		}
		return visit(path, root)
	})
	return hidden, err
}

type searchTool struct{ env Env }

// Search finds lines holding a plain text query across the task directory's files.
func Search(env Env) loop.Tool { return searchTool{env} }

func (searchTool) Def() loop.ToolDef {
	return def("search", "Find lines that contain the text, in every file of the task directory. Case matters.",
		`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)
}

var errEnough = errors.New("enough matches")

func (t searchTool) Call(_ context.Context, args json.RawMessage) (string, error) {
	var a struct{ Text string }
	if err := json.Unmarshal(args, &a); err != nil || a.Text == "" {
		return "", errors.New(`search needs {"text": "..."}`)
	}
	var hits strings.Builder
	limit := t.env.cap()
	hidden, err := t.env.walk(func(path string, root *os.Root) error {
		f, err := root.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for n := 1; sc.Scan(); n++ {
			line := sc.Bytes()
			if n == 1 && bytes.IndexByte(line, 0) >= 0 {
				return nil // binary
			}
			if bytes.Contains(line, []byte(a.Text)) {
				fmt.Fprintf(&hits, "%s:%d: %s\n", path, n, line)
				if hits.Len() >= limit {
					return errEnough
				}
			}
		}
		if errors.Is(sc.Err(), bufio.ErrTooLong) {
			fmt.Fprintf(&hits, "%s: a line over 1 MiB, rest of the file not searched\n", path)
		}
		return nil
	})
	switch {
	case errors.Is(err, errEnough):
		// Cut at a line end, so no match is shown half.
		s := hits.String()[:limit]
		s = s[:strings.LastIndexByte(s, '\n')+1]
		return util.WrapUntrusted("search results", s+"[more matches not shown]") + hiddenNote(hidden), nil
	case err != nil:
		return "", err
	case hits.Len() == 0:
		return "no matches" + hiddenNote(hidden), nil
	}
	return util.WrapUntrusted("search results", hits.String()) + hiddenNote(hidden), nil
}
