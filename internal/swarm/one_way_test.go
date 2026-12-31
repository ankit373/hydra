// SPDX-License-Identifier: MIT

package swarm

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/testutil"
)

// Each gate, closed on its own, keeps the prompt from the head.
func TestExecuteHead_NoGateIsSkipped(t *testing.T) {
	decide := func(d ledger.Decision) func(*testing.T) {
		return func(t *testing.T) {
			writeLedgerPolicy(t, ledger.Policy{Rules: []ledger.Rule{{Tool: "h", Decision: d}}, Default: ledger.Allow})
		}
	}
	for name, tc := range map[string]struct {
		setup func(*testing.T)
		opts  dispatch.Options
		want  string
	}{
		"the ledger denies":    {setup: decide(ledger.Deny), want: "denied by ledger policy: head h"},
		"the ledger asks":      {setup: decide(ledger.Ask), want: "waiting on a human decision, so skipped in fan-out: head h"},
		"a secret would leave": {opts: dispatch.Options{Resource: "deploy/.env"}, want: "egress denied: "},
		"the ledger policy cannot be read": {
			setup: func(t *testing.T) {
				path := ledger.DefaultPolicyPath()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "ledger policy check failed: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.NewSandbox(t)
			if tc.setup != nil {
				tc.setup(t)
			}
			ex := &capturingExecutor{}
			withStubExecutor(t, ex)
			g, err := (*dispatch.Dispatcher)(nil).Guard(context.Background(), "hydra-swarm", "p", tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			a := executeHead(context.Background(), registryHead("h", "H", 90), Options{guard: g, Retries: 2}, nil)
			if a.Status != StatusFailed || a.Err == nil || !strings.HasPrefix(a.Err.Error(), tc.want) {
				t.Errorf("status %q, err %v; want it failed with %q", a.Status, a.Err, tc.want)
			}
			if sent := ex.seen(); len(sent) != 0 {
				t.Errorf("the head was sent %q", sent)
			}
		})
	}
}

// Guard.Attempt is the only call in this package that reaches a head, so there is
// no path that skips a gate. A new one has to go through it, or through Dispatch.
func TestSwarm_AsksAHeadOnlyThroughAttempt(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			switch imp.Path.Value {
			case `"net/http"`, `"os/exec"`:
				if name != "retry.go" { // status codes only
					t.Errorf("%s imports %s, so it could reach a head by itself", name, imp.Path.Value)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Attempt":
				attempts++
			case "Execute", "ExecuteStream", "Stream", "HeadAsk":
				t.Errorf("%s uses %s, which asks a head with no gate", fset.Position(sel.Pos()), sel.Sel.Name)
			}
			return true
		})
	}
	if attempts != 1 {
		t.Errorf("%d uses of Guard.Attempt, want the one in executeHead", attempts)
	}
}

// The gates cleared one request, so a retry sends that one again and asks the
// ledger nothing new.
func TestExecuteHead_ARetryIsOneLedgerEntry(t *testing.T) {
	testutil.NewSandbox(t)
	noWait(t)
	e := &scriptedExecutor{errs: []error{status(503), status(503)}}
	withStubExecutor(t, e)
	a := executeHead(context.Background(), registryHead("h", "H", 90), Options{guard: guardFor(t, "p"), Retries: 2}, nil)
	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil || a.Status != StatusOK || e.calls != 3 || len(events) != 1 {
		t.Errorf("status %q after %d calls and %d ledger entries (%v), want ok, 3 and 1", a.Status, e.calls, len(events), err)
	}
}
