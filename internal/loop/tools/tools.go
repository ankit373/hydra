// SPDX-License-Identifier: MIT

// Package tools holds the thin loop's tools. Unlike the loop core it may
// import hydra, for the sandbox, the ledger and the editor.
package tools

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/loop"
	"github.com/ankit373/hydra/internal/workspace"
)

// DefaultCap bounds one tool result, so a long log cannot fill the window.
const DefaultCap = 8 << 10

// DefaultTimeout bounds one run call.
const DefaultTimeout = 2 * time.Minute

// Env is what every tool of one run shares: the task directory and its limits.
type Env struct {
	Dir     string
	Cap     int           // bytes per result; 0 means DefaultCap
	Timeout time.Duration // per run call; 0 means DefaultTimeout

	// Net leaves commands the network. Without it they run offline, where the platform can do that.
	Net bool

	// MemMB and CPUSeconds cap each command through sandbox.WithLimits; 0 is no cap.
	MemMB      int
	CPUSeconds int

	// Policy and Ledger are the ledger files; empty means the defaults under $HYDRA_HOME.
	Policy string
	Ledger string

	// RunID and TaskID file each edit in the run log; empty resolves them as runid does.
	RunID  string
	TaskID string
}

func (e Env) cap() int {
	if e.Cap > 0 {
		return e.Cap
	}
	return DefaultCap
}

// ask records the access in the ledger and says why when it is not allowed.
func (e Env) ask(tool, resource string, action ledger.Action, params map[string]any) error {
	policyPath, ledgerPath := e.Policy, e.Ledger
	if policyPath == "" {
		policyPath = ledger.DefaultPolicyPath()
	}
	if ledgerPath == "" {
		ledgerPath = ledger.DefaultPath()
	}
	pol, err := ledger.LoadPolicy(policyPath)
	if err != nil {
		return err
	}
	d, err := ledger.Check(ledgerPath, pol, ledger.CheckRequest{
		Agent: "hyctl-loop", Tool: tool, Resource: resource, Action: action, Params: params,
	})
	if err != nil {
		return err
	}
	if d != ledger.Allow {
		_, reason := pol.Decide("hyctl-loop", tool, resource, action, "")
		return fmt.Errorf("refused by the ledger (%s, %s)", d, reason)
	}
	return nil
}

// scope is the workspace rules for the task directory. A registry that cannot be
// read stops the tool: without it nothing says which files are off limits.
func (e Env) scope() (workspace.Scope, *workspace.Registry, error) {
	dir, err := filepath.Abs(e.Dir)
	if err != nil {
		return workspace.Scope{}, nil, err
	}
	reg, err := workspace.Load(config.ScriptHome())
	if err != nil {
		return workspace.Scope{}, nil, err
	}
	return reg.In(dir), reg, nil
}

func def(name, description, params string) loop.ToolDef {
	return loop.ToolDef{Type: "function", Function: loop.Function{
		Name: name, Description: description, Parameters: json.RawMessage(params),
	}}
}

// clip keeps the first and last half of what is written and counts the rest,
// so memory stays at max bytes however long the output runs.
type clip struct {
	max   int
	head  []byte
	tail  []byte // ring buffer once full
	next  int
	total int
}

func newClip(max int) *clip { return &clip{max: max} }

func (c *clip) Write(p []byte) (int, error) {
	n := len(p)
	c.total += n
	half := c.max / 2
	if room := half - len(c.head); room > 0 {
		k := min(room, len(p))
		c.head = append(c.head, p[:k]...)
		p = p[k:]
	}
	keep := c.max - half
	for len(p) > 0 && keep > 0 {
		if len(c.tail) < keep {
			k := min(keep-len(c.tail), len(p))
			c.tail = append(c.tail, p[:k]...)
			p = p[k:]
			continue
		}
		k := copy(c.tail[c.next:], p)
		c.next = (c.next + k) % keep
		p = p[k:]
	}
	return n, nil
}

func (c *clip) String() string {
	tail := append(c.tail[c.next:len(c.tail):len(c.tail)], c.tail[:c.next]...)
	return joinCut(c.head, tail, c.total-len(c.head)-len(tail))
}

// joinCut is the one shape a cut result takes.
func joinCut(head, tail []byte, cut int) string {
	if cut > 0 {
		return fmt.Sprintf("%s\n[... %d bytes cut ...]\n%s", head, cut, tail)
	}
	return string(head) + string(tail)
}
