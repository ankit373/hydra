// SPDX-License-Identifier: MIT

// Package acp is the client side of the Agent Client Protocol, version 1:
// JSON-RPC 2.0 over an agent's stdin and stdout, one message per line.
// Method and field names follow https://agentclientprotocol.com/protocol/v1/schema
// (schema/v1/schema.json in github.com/agentclientprotocol/agent-client-protocol).
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/sandbox"
	"github.com/ankit373/hydra/internal/util"
)

// ProtocolVersion is the ACP major version this client speaks.
const ProtocolVersion = 1

const (
	// maxLine bounds one message; a tool call can carry a whole file's diff.
	maxLine = 16 << 20

	codeMethodNotFound = -32601
)

// cancelGrace is how long a cancelled turn may take to answer before the
// process group is killed. A var so tests need not wait it out.
var cancelGrace = 2 * time.Second

// ErrMalformed is a line from the agent that is not a JSON-RPC 2.0 message.
var ErrMalformed = errors.New("acp: malformed message from agent")

// Config is the agent process to start.
type Config struct {
	Command string
	Args    []string
	Dir     string
	Env     []string // nil inherits the parent environment
}

// Handler receives what the agent sends without being asked. Both fields are
// optional. A nil OnPermission rejects every request, so silence is never
// consent.
type Handler struct {
	OnUpdate func(Update)
	// OnPermission returns the optionId to select, or "" for the cancelled
	// outcome. ctx is the prompt's: it ends when the turn is cancelled.
	OnPermission func(ctx context.Context, req PermissionRequest) string
}

// Client is one running agent process.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	h      Handler
	kill   context.CancelFunc
	stderr *util.Accumulator

	writeMu sync.Mutex

	mu        sync.Mutex
	nextID    int64
	pending   map[int64]chan rpcMessage
	promptCtx context.Context
	readErr   error
	done      chan struct{}
	updatesWG sync.WaitGroup
}

// Start launches the agent in its own process group and begins reading.
func Start(cfg Config, h Handler) (*Client, error) {
	procCtx, kill := context.WithCancel(context.Background())
	cmd := sandbox.Harden(exec.CommandContext(procCtx, cfg.Command, cfg.Args...))
	cmd.Dir, cmd.Env = cfg.Dir, cfg.Env
	stderr := util.NewAccumulator(64 << 10)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		kill()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		kill()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		kill()
		return nil, fmt.Errorf("acp: start %s: %w", cfg.Command, err)
	}
	c := &Client{
		cmd: cmd, stdin: stdin, h: h, kill: kill, stderr: stderr,
		pending: map[int64]chan rpcMessage{}, done: make(chan struct{}),
	}
	go c.readLoop(stdout)
	return c, nil
}

// Close kills the agent's process group and waits for it. Wait goes first:
// its WaitDelay closes stdout even if a helper still holds it open.
func (c *Client) Close() error {
	_ = c.stdin.Close()
	c.kill()
	_ = c.cmd.Wait()
	<-c.done
	c.updatesWG.Wait()
	return nil
}

// Stderr is what the agent logged, capped at 64 KiB.
func (c *Client) Stderr() string { return c.stderr.String() }

// Err is why the read loop stopped, nil while it runs or after a clean exit.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

// AgentInfo is the part of the initialize response a caller can act on.
type AgentInfo struct {
	ProtocolVersion int `json:"protocolVersion"`
	Capabilities    struct {
		LoadSession bool `json:"loadSession"`
	} `json:"agentCapabilities"`
	AuthMethods []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"authMethods"`
}

// Initialize negotiates the protocol version. The client offers no file
// system or terminal, so the agent does that work itself.
func (c *Client) Initialize(ctx context.Context) (AgentInfo, error) {
	var info AgentInfo
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}
	if err := c.call(ctx, "initialize", params, &info); err != nil {
		return info, err
	}
	if info.ProtocolVersion != ProtocolVersion {
		return info, fmt.Errorf("acp: agent speaks protocol version %d, this client %d",
			info.ProtocolVersion, ProtocolVersion)
	}
	return info, nil
}

// NewSession opens a session rooted at cwd, which must be absolute.
func (c *Client) NewSession(ctx context.Context, cwd string) (string, error) {
	var res struct {
		SessionID string `json:"sessionId"`
	}
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	if err := c.call(ctx, "session/new", params, &res); err != nil {
		return "", err
	}
	if res.SessionID == "" {
		return "", fmt.Errorf("%w: session/new returned no sessionId", ErrMalformed)
	}
	return res.SessionID, nil
}

// Prompt sends one text prompt and blocks until the turn ends. Updates reach
// OnUpdate in the order the agent sent them. When ctx ends, session/cancel is
// sent and the agent gets cancelGrace to answer before its group is killed.
func (c *Client) Prompt(ctx context.Context, sessionID, text string) (string, error) {
	c.mu.Lock()
	c.promptCtx = ctx
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.promptCtx = nil
		c.mu.Unlock()
	}()

	params := map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]string{{"type": "text", "text": text}},
	}
	id, ch, err := c.send("session/prompt", params)
	if err != nil {
		return "", err
	}
	var res struct {
		StopReason string `json:"stopReason"`
	}
	select {
	case msg := <-ch:
		return res.StopReason, c.decode(msg, &res)
	case <-ctx.Done():
	}
	_ = c.notify("session/cancel", map[string]string{"sessionId": sessionID})
	timer := time.NewTimer(cancelGrace)
	defer timer.Stop()
	select {
	case msg := <-ch:
		_ = c.decode(msg, &res)
	case <-timer.C:
		c.forget(id)
		c.kill()
	}
	return res.StopReason, ctx.Err()
}

func (c *Client) call(ctx context.Context, method string, params, out any) error {
	id, ch, err := c.send(method, params)
	if err != nil {
		return err
	}
	select {
	case msg := <-ch:
		return c.decode(msg, out)
	case <-ctx.Done():
		c.forget(id)
		return ctx.Err()
	}
}

// decode turns a response into out, or its error into a Go error. A closed
// channel means the agent went away before answering.
func (c *Client) decode(msg rpcMessage, out any) error {
	if msg.closed {
		if err := c.Err(); err != nil {
			return err
		}
		return fmt.Errorf("acp: agent exited before answering: %s", c.Stderr())
	}
	if msg.Error != nil {
		return msg.Error
	}
	if err := json.Unmarshal(msg.Result, out); err != nil {
		return fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return nil
}

func (c *Client) send(method string, params any) (int64, chan rpcMessage, error) {
	ch := make(chan rpcMessage, 1)
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return 0, nil, c.exitErr()
	default:
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.forget(id)
		return 0, nil, err
	}
	return id, ch, nil
}

func (c *Client) exitErr() error {
	if err := c.Err(); err != nil {
		return err
	}
	return errors.New("acp: agent is not running")
}

func (c *Client) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Client) notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Client) respond(id json.RawMessage, result any, rpcErr *RPCError) error {
	m := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		m["error"] = rpcErr
	} else {
		m["result"] = result
	}
	return c.write(m)
}

// write sends one message as one line. encoding/json escapes newlines inside
// strings, so the line cannot be split.
func (c *Client) write(m map[string]any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

func (c *Client) readLoop(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	var err error
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		if err = c.dispatch(sc.Bytes()); err != nil {
			break
		}
	}
	if err == nil {
		err = sc.Err()
	}
	c.mu.Lock()
	c.readErr = err
	pending := c.pending
	c.pending = map[int64]chan rpcMessage{}
	close(c.done)
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- rpcMessage{closed: true}
	}
	if err != nil {
		c.kill() // a broken stream cannot be resynchronised
	}
}

// dispatch routes one line: a response to its waiting call, a notification
// to OnUpdate, a request to its handler.
func (c *Client) dispatch(line []byte) error {
	var m rpcMessage
	if err := json.Unmarshal(line, &m); err != nil || m.JSONRPC != "2.0" {
		return fmt.Errorf("%w: %.200q", ErrMalformed, line)
	}
	switch {
	case m.Method == "" && m.ID != nil:
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return fmt.Errorf("%w: response id %s", ErrMalformed, m.ID)
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ok {
			ch <- m
		}
	case m.Method == "session/update" && m.ID == nil:
		var n struct {
			Update json.RawMessage `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &n); err != nil {
			return fmt.Errorf("%w: session/update: %v", ErrMalformed, err)
		}
		u, err := parseUpdate(n.Update)
		if err != nil {
			return err
		}
		if c.h.OnUpdate != nil {
			c.h.OnUpdate(u)
		}
	case m.Method == "session/request_permission" && m.ID != nil:
		var req PermissionRequest
		if err := json.Unmarshal(m.Params, &req); err != nil {
			return fmt.Errorf("%w: session/request_permission: %v", ErrMalformed, err)
		}
		c.updatesWG.Add(1)
		go c.answerPermission(m.ID, req)
	case m.ID != nil:
		// fs/*, terminal/* and the rest: the client offered none of them.
		return c.respond(m.ID, nil, &RPCError{Code: codeMethodNotFound, Message: "method not found: " + m.Method})
	}
	return nil
}

// answerPermission runs the callback off the read loop, so updates keep
// flowing while it decides. A turn cancelled meanwhile answers cancelled,
// as the prompt-turn cancellation section requires.
func (c *Client) answerPermission(id json.RawMessage, req PermissionRequest) {
	defer c.updatesWG.Done()
	c.mu.Lock()
	ctx := c.promptCtx
	c.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	choice := req.Option(OptionRejectOnce, OptionRejectAlways)
	if c.h.OnPermission != nil {
		choice = c.h.OnPermission(ctx, req)
	}
	outcome := map[string]string{"outcome": "cancelled"}
	if choice != "" && ctx.Err() == nil {
		outcome = map[string]string{"outcome": "selected", "optionId": choice}
	}
	_ = c.respond(id, map[string]any{"outcome": outcome}, nil)
}

// rpcMessage is any incoming JSON-RPC 2.0 message.
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
	closed  bool
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("acp: error %d: %s", e.Code, e.Message) }
