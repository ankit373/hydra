// SPDX-License-Identifier: MIT

package serve

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/runid"
)

// ErrBadRequest marks a caller's mistake, so a routing key the router cannot
// resolve answers 400 rather than reading as Hydra having failed.
var ErrBadRequest = errors.New("bad request")

// ErrNotFound marks a model the client named that does not exist here, which
// OpenAI answers 404 with code model_not_found. Separate from ErrBadRequest
// because the remedies differ, and separate from a 5xx because 5xx is in the
// SDKs' default retry class: a client that picked a bad model would otherwise
// retry it twice before showing the user an upstream failure (#1145).
var ErrNotFound = errors.New("not found")

// hydraModel is the routing prefix the model field uses.
const hydraModel = "hydra"

// RequestIDHeader carries the identifier this request is traceable by. The
// convention OpenAI and the common gateways already set, so a client that logs
// response headers needs no Hydra-specific code to keep the thread (#1149).
const RequestIDHeader = "X-Request-Id"

// maxBody bounds one request. An agent loop's prompt grows with every tool
// result, so this is generous, but unbounded is a memory exhaustion away.
const maxBody = 32 << 20

// Route is the client's `model` field read as a routing instruction. At most
// one field is set.
type Route struct {
	Enum string
	Tier string
	Head string
}

// Request is one chat completion, already parsed.
type Request struct {
	Messages   []executor.Message
	Tools      []executor.ToolDef
	ToolChoice json.RawMessage
	MaxTokens  int
	// MaxCompletion says the client sent MaxTokens as max_completion_tokens.
	MaxCompletion bool
	Route         Route
	// NeedsJSON is a response_format asking for a JSON object or schema.
	NeedsJSON bool

	// TaskClass is the class the client named, already validated; empty when
	// it named none, so the router can tell a choice from its own default.
	TaskClass string
	// Temperature is nil when the client left it to the provider.
	Temperature *float64
	// MaxCostUSD is the client's ceiling for this request; 0 means none.
	MaxCostUSD float64
	// Objective is the one the client named, already validated; empty leaves
	// it to the route's default.
	Objective rank.Objective
	// Conversation is ConversationHeader as sent; empty when it was not.
	Conversation string
	// Harness is the client's agent loop, never empty; see harness.
	Harness string
	// Checks are the CheckHeader values, already known to be ones serve takes.
	Checks []string

	// RequestID is what this request is traceable by. serve mints it and the
	// router adopts it as the run id, so the value a client is handed back is
	// one `hyctl trace view` resolves rather than an unrelated random (#1149).
	RequestID string

	// Redact is the client's RedactHeader. Vault is always set: the router fills
	// it when redaction runs, by header or by policy, and serve restores from it.
	Redact bool
	Vault  *policy.Vault

	// OnEvent is set only when the client asked for a stream. A router that
	// ignores it still answers correctly: its whole output then arrives when
	// Chat returns, and serve sends it as one delta.
	OnEvent func(Event)
}

// Answer is what a head replied.
type Answer struct {
	Output       string
	ToolCalls    []executor.ToolCall
	FinishReason string
	Head         string
	Model        string
	InputTokens  int
	OutputTokens int
	// CostUSD is every call paid for this answer, escalations included.
	CostUSD  float64
	Evidence *Evidence
}

// Model is one entry in the /v1/models listing.
type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
}

// Router routes one request. This package deliberately does not import
// dispatch, so it is testable without a model; cmd/hydra adapts the real one.
type Router interface {
	Chat(ctx context.Context, req Request) (Answer, error)
	Models() []Model
}

// Handler is the OpenAI-compatible surface: the two endpoints every client
// touches, the two decision endpoints d answers and POST /v1/check, which c answers
// and which is not served when c is nil.
func Handler(r Router, d Decider, c Checker, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", guard(token, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "use GET")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": r.Models()})
	}))
	mux.HandleFunc("/v1/chat/completions", guard(token, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "use POST")
			return
		}
		chat(w, req, r)
	}))
	mux.HandleFunc("/v1/decisions", guard(token, decisions(d, decisionsShape)))
	mux.HandleFunc("/v1/systemone", guard(token, decisions(d, systemOneShape)))
	if c != nil {
		mux.HandleFunc("/v1/check", guard(token, check(c)))
	}
	return mux
}

// Serve runs the endpoint on ln until ctx is done, then drains in-flight
// requests. A dispatch in progress has already been paid for, so closing the
// listener out from under it would spend money and discard the answer.
//
// Every request must name the bound address as its Host, carry no Origin
// outside AllowOrigins, carry token when it is set, and POST JSON, within the
// Limit caps.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, token string, opts ...Option) error {
	srv := &http.Server{
		Handler: newGate(h, ln.Addr(), token, opts...),
		// No write timeout: a routed dispatch can take minutes on a local
		// head, and a deadline here would cut off an answer already paid for.
		ReadHeaderTimeout: 10 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

type chatRequest struct {
	Model    string             `json:"model"`
	Messages []executor.Message `json:"messages"`
	// Both spellings: the newer one is what open-code-review sends, and a
	// server that reads only the old name silently ignores the caller's cap.
	MaxTokens           int  `json:"max_tokens"`
	MaxCompletionTokens int  `json:"max_completion_tokens"`
	Stream              bool `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Tools      []executor.ToolDef `json:"tools"`
	ToolChoice json.RawMessage    `json:"tool_choice"`
	// Raw until the class header opts in: serve ignored it before E1, so an
	// unreadable value must not fail a request that never asked for it.
	Temperature json.RawMessage `json:"temperature"`
	// ResponseFormat is read only for whether it asks for JSON.
	ResponseFormat *struct {
		Type string `json:"type"`
	} `json:"response_format"`
}

// readBody reads one request within maxBody, saying why when it cannot.
func readBody(req *http.Request) ([]byte, int, error) {
	raw, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("could not read the request body")
	}
	if len(raw) > maxBody {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request exceeds %d bytes", maxBody)
	}
	return raw, http.StatusOK, nil
}

func chat(w http.ResponseWriter, req *http.Request, r Router) {
	raw, status, err := readBody(req)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}

	var in chatRequest
	if err = json.Unmarshal(raw, &in); err != nil {
		writeError(w, http.StatusBadRequest, "could not parse the request as JSON: "+err.Error())
		return
	}
	if len(in.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "messages is empty, so there is nothing to answer")
		return
	}
	base, err := parseTarget(req.Header, in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Before anything is written, so it is on an error response too: a client
	// that got a 502 is exactly the one that needs to find the trace.
	base.RequestID = runid.New()
	w.Header().Set(RequestIDHeader, base.RequestID)
	markDeprecated(w.Header(), r, base)

	if in.Stream {
		streamChat(w, req, r, in, base)
		return
	}

	ans, err := r.Chat(req.Context(), request(in, base, nil))
	if err != nil {
		writeError(w, statusFor(err), err.Error())
		return
	}
	setRedacted(w.Header(), base)

	body := map[string]any{
		// The same value as the header, and a run id, so a client that logged
		// only the body can still run `hyctl trace view <id>` (#1149).
		"id":      base.RequestID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		// The head *id*, not its display name: this value is what a client
		// echoes back on the next turn and what it groups logs by, so it has
		// to be something /v1/models advertises and parseRoute resolves.
		// "Qwen2.5-Coder:7b (Ollama)" is neither, and round-tripped to a
		// 502 (#1145).
		"model": firstNonEmpty(ans.Head, ans.Model, in.Model),
		"choices": []map[string]any{{
			"index": 0,
			"message": executor.Message{
				Role:      "assistant",
				Content:   ans.Output,
				ToolCalls: ans.ToolCalls,
			},
			"finish_reason": finishReason(ans),
		}},
		"usage": usageBlock(ans),
	}
	writeEvidence(w, body, ans.Evidence)
	writeJSON(w, http.StatusOK, body)
}

// usageBlock is the OpenAI usage block plus cost, the name OpenRouter gives it, so a
// caller's loop can stop on spend without knowing hydra's prices.
func usageBlock(ans Answer) map[string]any {
	return map[string]any{
		"prompt_tokens":     ans.InputTokens,
		"completion_tokens": ans.OutputTokens,
		"total_tokens":      ans.InputTokens + ans.OutputTokens,
		"cost":              ans.CostUSD,
	}
}

// parseTarget reads what a request asks of the router beyond its conversation:
// the route, the class the client named, its ceiling, temperature and checks.
func parseTarget(h http.Header, in chatRequest) (Request, error) {
	route, err := parseRoute(in.Model)
	if err != nil {
		return Request{}, err
	}
	class, err := explicitClass(h)
	if err != nil {
		return Request{}, err
	}
	ceiling, err := maxCost(h)
	if err != nil {
		return Request{}, err
	}
	obj, err := objective(h)
	if err != nil {
		return Request{}, err
	}
	conv, err := conversation(h)
	if err != nil {
		return Request{}, err
	}
	checks, err := requestChecks(h)
	if err != nil {
		return Request{}, err
	}
	redact, err := redactRequested(h)
	if err != nil {
		return Request{}, err
	}
	out := Request{Route: route, TaskClass: class, MaxCostUSD: ceiling, Objective: obj,
		Conversation: conv, Harness: harness(h), Checks: checks, Redact: redact, Vault: policy.NewVault()}
	// Temperature is opt-in with the class header: serve ignored it before E1,
	// and a client that never asked for the new contract must not get a 400.
	if class != "" {
		if out.Temperature, err = temperature(in.Temperature); err != nil {
			return Request{}, err
		}
	}
	return out, nil
}

// streamChat answers as server-sent events.
func streamChat(w http.ResponseWriter, req *http.Request, r Router, in chatRequest, base Request) {
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()

	st := newStreamer(w, in.Model, base)
	ans, err := r.Chat(ctx, request(in, base, func(e Event) { st.event(e, cancel) }))
	st.done = true

	switch {
	case st.aborted:
		// The stream already said why it ended, and the dispatch that carried
		// on past it was cancelled: nobody is left to read that answer.
	case err != nil && !st.started():
		// Nothing has reached the client, so an error is still a real status
		// code rather than a 200 carrying bad news.
		writeError(w, statusFor(err), err.Error())
	case err != nil:
		st.fail(err.Error())
	default:
		st.finish(ans, in.StreamOptions != nil && in.StreamOptions.IncludeUsage)
	}
}

// request is the one derivation of what the router is asked, so the streamed
// and buffered paths cannot come to disagree about it.
func request(in chatRequest, base Request, on func(Event)) Request {
	base.Messages = in.Messages
	base.Tools = in.Tools
	base.ToolChoice = in.ToolChoice
	if f := in.ResponseFormat; f != nil {
		base.NeedsJSON = f.Type == "json_object" || f.Type == "json_schema"
	}
	base.MaxTokens = firstPositive(in.MaxCompletionTokens, in.MaxTokens)
	base.MaxCompletion = in.MaxCompletionTokens > 0
	base.OnEvent = on
	return base
}

// parseRoute reads the model field as a routing instruction, which makes any
// OpenAI client's model picker into Hydra's routing UI.
//
//	"" or "hydra"   the configured default
//	"hydra/HARD"    that enum
//	"hydra/t4"      that tier
//	anything else   pin that head by id
func parseRoute(model string) (Route, error) {
	m := strings.TrimSpace(model)
	if m == "" || strings.EqualFold(m, hydraModel) {
		return Route{}, nil
	}
	rest, ok := cutPrefixFold(m, hydraModel+"/")
	if !ok {
		return Route{Head: m}, nil
	}
	if rest == "" {
		return Route{}, fmt.Errorf("%w: %q names no routing key; try %q, %q or a head id",
			ErrBadRequest, m, hydraModel, hydraModel+"/HARD")
	}
	// A tier is "t" plus a number. "trivial" also starts with t, and reading it
	// as tier "rivial" would route somewhere nobody asked for.
	if n, isTier := cutPrefixFold(rest, "t"); isTier {
		if tier, convErr := strconv.Atoi(n); convErr == nil && tier > 0 {
			return Route{Tier: n}, nil
		}
	}
	return Route{Enum: strings.ToUpper(rest)}, nil
}

const badToken = "missing or wrong bearer token"

func guard(token string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if token != "" && !authorized(req, token) {
			writeError(w, http.StatusUnauthorized, badToken)
			return
		}
		next(w, req)
	}
}

// authorized compares in constant time, so the endpoint does not leak the token
// one byte at a time to anything that can reach it.
func authorized(req *http.Request, token string) bool {
	got, ok := cutPrefixFold(strings.TrimSpace(req.Header.Get("Authorization")), "bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(token)) == 1
}

// finishReason: a head that reported none but asked for tools still stopped for
// one, and a client branches on this rather than on the content.
func finishReason(a Answer) string {
	if a.FinishReason != "" {
		return a.FinishReason
	}
	if len(a.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeError uses OpenAI's own error envelope, which is what every client
// already knows how to surface to its user.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": errorType(status)},
	})
}

// statusFor grades a router failure. Only a head that actually failed is a
// 5xx; a model the client named that does not exist, or cannot be used here,
// is the client's own mistake and must not land in a retry class, since the
// OpenAI SDKs retry 5xx by default and that retry can never succeed (#1145).
func statusFor(err error) int {
	switch {
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrBadRequest):
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func errorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
