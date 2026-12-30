// SPDX-License-Identifier: MIT

// Package mcpserve is hydra's MCP server over stdio, written by hand against
// spec 2026-07-28 and the legacy initialize handshake (2025-11-25 and earlier).
package mcpserve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/evalset"
)

// ToolName is the one tool this server offers.
const ToolName = "hydra_check"

// Modern is the per-request revision; Legacy are the initialize ones, newest first.
// https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning
const Modern = "2026-07-28"

var Legacy = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// JSON-RPC and MCP error codes this server sends.
const (
	codeParse         = -32700
	codeNoMethod      = -32601
	codeInvalidParams = -32602
	codeUnsupported   = -32022
)

const metaPrefix = "io.modelcontextprotocol/"

// Call is one hydra_check's arguments. Model and Kind are optional; with both,
// the verdict is filed for that model in this client's harness.
type Call struct {
	Check  string `json:"check"`
	Answer string `json:"answer"`
	Source string `json:"source,omitempty"`
	Model  string `json:"model,omitempty"`
	Kind   string `json:"kind,omitempty"`

	// Harness is the client's name from initialize, cleaned; set by the server.
	Harness string `json:"-"`
}

// CheckFunc runs one check. An error is the caller's mistake, shown as a tool error.
type CheckFunc func(ctx context.Context, c Call) (checks.Verdict, error)

// Server answers one stdio connection.
type Server struct {
	Check   CheckFunc
	Version string // hydra's version, sent as serverInfo

	legacy  string // the negotiated legacy revision once initialize arrives
	harness string // the client's clientInfo.name from initialize, cleaned
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// params is what every request may carry: _meta, plus tools/call's name and arguments.
type params struct {
	Meta            map[string]json.RawMessage `json:"_meta"`
	ProtocolVersion string                     `json:"protocolVersion"` // initialize only
	ClientInfo      implementation             `json:"clientInfo"`      // initialize only
	Name            string                     `json:"name"`
	Arguments       json.RawMessage            `json:"arguments"`
}

type implementation struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Serve reads one message per line until in closes. A line too long or a write
// that fails ends it; a bad message gets an error reply and the loop goes on.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if resp, ok := s.handle(ctx, []byte(line)); ok {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

// handle answers one message; ok is false for a notification, which gets no reply.
func (s *Server) handle(ctx context.Context, raw []byte) (response, bool) {
	var m message
	if err := json.Unmarshal(raw, &m); err != nil || m.JSONRPC != "2.0" {
		return errorReply(json.RawMessage("null"), codeParse, "not a JSON-RPC 2.0 message"), true
	}
	if len(m.ID) == 0 {
		return response{}, false
	}
	var p params
	if len(m.Params) > 0 {
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return errorReply(m.ID, codeInvalidParams, "params: "+err.Error()), true
		}
	}
	if m.Method == "initialize" {
		return s.initialize(m.ID, p), true
	}
	if s.legacy == "" {
		if e := modernMeta(p.Meta); e != nil {
			return response{JSONRPC: "2.0", ID: m.ID, Error: e}, true
		}
	}
	switch m.Method {
	case "server/discover":
		return s.result(m.ID, cacheable(map[string]any{"supportedVersions": []string{Modern}, "capabilities": capabilities(),
			"instructions": instructions})), true
	case "ping":
		return s.result(m.ID, map[string]any{}), true
	case "tools/list":
		return s.result(m.ID, cacheable(map[string]any{"tools": []any{tool()}})), true
	case "tools/call":
		if p.Name != ToolName {
			return errorReply(m.ID, codeInvalidParams, "unknown tool: "+p.Name), true
		}
		return s.result(m.ID, s.call(ctx, p.Arguments)), true
	}
	return errorReply(m.ID, codeNoMethod, "method not found: "+m.Method), true
}

// initialize selects legacy semantics for the rest of this process, as a dual-era server does.
func (s *Server) initialize(id json.RawMessage, p params) response {
	v := Legacy[0]
	if slices.Contains(Legacy, p.ProtocolVersion) {
		v = p.ProtocolVersion
	}
	s.legacy = v
	s.harness = evalset.CleanHarness(p.ClientInfo.Name)
	return s.result(id, map[string]any{"protocolVersion": v, "capabilities": capabilities(),
		"serverInfo": s.info(), "instructions": instructions})
}

// modernMeta checks the _meta a stateless request must carry.
func modernMeta(meta map[string]json.RawMessage) *rpcError {
	var version string
	if err := json.Unmarshal(meta[metaPrefix+"protocolVersion"], &version); err != nil || meta[metaPrefix+"clientCapabilities"] == nil {
		return &rpcError{Code: codeInvalidParams, Message: "missing _meta protocolVersion or clientCapabilities; send initialize first for " + strings.Join(Legacy, ", ")}
	}
	if version != Modern {
		return &rpcError{Code: codeUnsupported, Message: "Unsupported protocol version",
			Data: map[string]any{"supported": append([]string{Modern}, Legacy...), "requested": version}}
	}
	return nil
}

// call runs hydra_check. A bad argument is a tool error the model can read and fix.
func (s *Server) call(ctx context.Context, raw json.RawMessage) map[string]any {
	var c Call
	if err := json.Unmarshal(raw, &c); err != nil {
		return toolError("arguments: " + err.Error())
	}
	if c.Check == "" || c.Answer == "" {
		return toolError("check and answer are both required")
	}
	if !checks.AnswerOnly(c.Check) {
		return toolError(fmt.Sprintf("unknown check %q, want one of %s", c.Check, strings.Join(checks.AnswerSpecs, ", ")))
	}
	c.Harness = s.harness
	if c.Harness == "" {
		c.Harness = evalset.HarnessUnknown
	}
	v, err := s.Check(ctx, c)
	if err != nil {
		return toolError(err.Error())
	}
	body, _ := json.Marshal(v) // a Verdict always marshals
	return map[string]any{
		"content":           []any{text(Summary(v)), text(string(body))},
		"structuredContent": v,
		"isError":           false,
	}
}

// Summary is the verdict in one line, the way a person would say it.
func Summary(v checks.Verdict) string {
	switch {
	case !v.Checked:
		return fmt.Sprintf("not checked (%s): %s", v.Source, v.Detail)
	case !v.Passed:
		return fmt.Sprintf("failed (%s): %s", v.Source, v.Detail)
	}
	return fmt.Sprintf("passed (%s)", v.Source)
}

func (s *Server) result(id json.RawMessage, r map[string]any) response {
	r["resultType"] = "complete"
	if s.legacy == "" {
		r["_meta"] = map[string]any{metaPrefix + "serverInfo": s.info()}
	}
	return response{JSONRPC: "2.0", ID: id, Result: r}
}

// cacheable adds the fields 2026-07-28 requires on a CacheableResult. Nothing here
// changes while the process runs, and nothing is per user.
func cacheable(r map[string]any) map[string]any {
	r["ttlMs"], r["cacheScope"] = 3600000, "public"
	return r
}

func (s *Server) info() implementation { return implementation{Name: "hydra", Version: s.Version} }

func errorReply(id json.RawMessage, code int, msg string) response {
	return response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

func toolError(msg string) map[string]any {
	return map[string]any{"content": []any{text(msg)}, "isError": true}
}

func text(s string) map[string]string { return map[string]string{"type": "text", "text": s} }

func capabilities() map[string]any { return map[string]any{"tools": map[string]any{}} }

const instructions = "Call hydra_check on an answer before you report it done. No model is called; " +
	"ground, match:pattern= and sum run on this machine and read only the answer and source."

func tool() map[string]any {
	str := func(desc string) map[string]string { return map[string]string{"type": "string", "description": desc} }
	return map[string]any{
		"name":  ToolName,
		"title": "Check an answer with hydra",
		"description": "Check an answer before you say it is done. check is one of: ground (every number, date, " +
			"name and quote in the answer must appear in source), match:pattern=<re> or sum:.... " +
			"Checks that read a file, fetch a URL or run a command are refused. checked=false means the check could not run, never a pass. " +
			"Give model (who wrote the answer) and kind (the kind of work) to have the verdict recorded for that model; " +
			"without both, the verdict is returned and nothing is recorded.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"check":  str("the named check, for example ground or match:pattern=^(bug|feature)$"),
				"answer": str("the text to check"),
				"source": str("what the answer must be grounded in, for ground"),
				"model":  str("the model that wrote the answer, for example anthropic/claude-sonnet-4.5; needed to record the verdict"),
				"kind":   str("the kind of work, for example code or writing; needed to record the verdict"),
			},
			"required":             []string{"check", "answer"},
			"additionalProperties": false,
		},
	}
}
