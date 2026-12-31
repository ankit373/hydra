// SPDX-License-Identifier: MIT

// Package executor runs prompts against Hydra Heads.
// Two strategies: CLI (subprocess) and HTTP (OpenAI-compatible REST).
package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/provider"
)

// Request is everything needed to execute a prompt against a Head.
type Request struct {
	Prompt    string
	Head      provider.Head
	MaxTokens int    // 0 = provider default
	System    string // optional system prompt

	// MaxCompletion says the client sent MaxTokens as max_completion_tokens.
	MaxCompletion bool

	// AnswerTokens is about how long the answer should be. It only raises a default
	// the dialect must send (Anthropic's); it is never a cap, and MaxTokens wins.
	AnswerTokens int

	// Temperature pins decoding. A pointer because 0 is the meaningful value,
	// greedy and reproducible, so it cannot spell "provider default" the way
	// MaxTokens does: a measurement that resamples is not one (#1041).
	Temperature *float64

	// Messages is a whole conversation, when the caller has one. It replaces
	// Prompt and System for the executors that can carry it; Prompt is still
	// set alongside, because token estimation and the logs describe a call by
	// what was asked, not by how many turns preceded it.
	Messages []Message

	// Tools the head may call, and the caller's choice policy, passed through
	// untouched. Only heads CanUseTools reports true for receive them.
	Tools      []ToolDef
	ToolChoice json.RawMessage

	// MaxMemoryMB and MaxCPUSeconds cap a subprocess head via
	// sandbox.WithLimits; meaningless for an HTTP head, which spends no local
	// process for this to bound. 0 means no ceiling.
	MaxMemoryMB   int
	MaxCPUSeconds int

	// PromptCache asks providers that cache only on request (Anthropic, Bedrock) to cache
	// the stable start of the prompt. False sends exactly what it always did.
	PromptCache bool
}

// Response is the result of a successful execution.
type Response struct {
	Output       string
	InputTokens  int
	OutputTokens int
	Duration     time.Duration
	Model        string
	Truncated    bool // cut off: over the accumulator cap, or stopped on its length limit

	// The prompt's cached part. Both are subsets of InputTokens, which stays the
	// full prompt size so budgets and cost stay comparable across providers.
	CacheReadTokens  int
	CacheWriteTokens int

	// TTFT is time to first token, measured by the streaming paths from the
	// first delta that carries something. Zero means unknown, never instant,
	// so a consumer must not average it in as a measured zero: a plain
	// Execute observes no first token and reports none.
	TTFT time.Duration

	// ToolCalls is the head asking to run one or more tools, and FinishReason
	// is why it stopped ("stop", "tool_calls", "length"). A tool-calling answer
	// usually has no Output at all, so an empty answer with calls present is a
	// complete reply rather than a failed one.
	ToolCalls    []ToolCall
	FinishReason string

	// ToolCallsRecovered: the calls were read out of the model's own text
	// because its server reported none, so they are Hydra's reading rather
	// than the provider's. Carried so a log can tell the two apart; nothing
	// routes on it (#1147).
	ToolCallsRecovered bool

	// TokensEstimated is true when InputTokens/OutputTokens were derived by
	// Hydra (e.g. agy's char/4 heuristic) rather than reported by the provider.
	// The HTTP executor parses real usage and leaves this false; the agy
	// executor sets it true. Consumers must not present estimated tokens as
	// measured spend.
	TokensEstimated bool

	// CostUSD is what the provider itself reported the call cost, 0 when it
	// reported none. Set only by CLI heads that print it; pricing × tokens
	// stays the cost of every other call.
	CostUSD float64

	// AgentEvents are what an agent head reported doing on its own while it
	// worked. Dispatch writes them to the run log (#1906).
	AgentEvents []AgentEvent
}

// Kinds of AgentEvent.
const (
	AgentToolCall = "tool_call"
	AgentEdit     = "edit"
)

// AgentEvent is one thing an agent head did on its own: a tool it called (a
// shell command counts) or a file it changed. Text is as the agent sent it,
// so it is untrusted.
type AgentEvent struct {
	Kind     string        // AgentToolCall or AgentEdit
	Tool     string        // a tool call's tool name
	Args     string        // a tool call's arguments, in full
	File     string        // the path an edit changed
	Change   string        // an edit's kind, such as "add", "update" or "delete"
	Status   string        // as the agent reported it
	Duration time.Duration // zero when the agent reported none

	// Added and Removed are an edit's line counts, zero when the agent sent no content.
	Added, Removed int
}

// EstimateTokens approximates a token count from text length, for the CLI
// heads that report no usage of their own.
//
// Never returns 0 for text that exists. len(s)/4 truncated a reply of "OK" to
// zero tokens, so a call that answered was reported as producing nothing and
// its cost rounded to $0.000 (#696).
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	if n := len(s) / 4; n > 0 {
		return n
	}
	return 1
}

// Executor runs a prompt and returns a response.
type Executor interface {
	Execute(ctx context.Context, req Request) (*Response, error)
}

// Unroutable explains why a discovered head cannot be dispatched to, or returns
// "" when it can.
//
// This is the primary check and Supports delegates to it, so a surface that
// lists heads and a surface that routes to them cannot disagree. They did:
// `hyctl probe` advertised the PATH-discovered Ollama binary while
// `hyctl dispatch --local` refused and told the user to go look at `hyctl probe`
// (#248). Discovery finding a head and Hydra being able to drive it are
// different questions, and only one function should answer the second.
func Unroutable(h provider.Head) string {
	switch {
	case h.Meta["unroutable_reason"] != "":
		// The discovering provider knows something this package does not, e.g.
		// that a configured OpenRouter model is not in the catalogue (#752).
		// Its message rather than a guess, so the reason stays where the
		// knowledge is.
		return h.Meta["unroutable_reason"]
	case h.Meta["embedding_only"] == "true":
		// Discovered and shown, never dispatched: it has no completion API,
		// so every dispatch to it would fail (#532).
		return "embeddings only, never routed"
	case h.Source == "registry":
		// Every registry head is driven by AgyExecutor, which execs `agy`.
		// Calling them routable without it turned one missing binary into a
		// chain of eight identical failures per dispatch (#688).
		if h.Executable == "" {
			return "the agy CLI is not on PATH, so nothing can drive this head"
		}
		return ""
	case h.Source == "acp":
		// Discovery admits an [[acp]] entry only once its command resolves.
		return ""
	case h.Source == "port" || h.Source == "env" || h.Endpoint != "":
		if SupportsHTTP(h) {
			return ""
		}
		// SupportsHTTP folds several conditions into one bool, so the generic
		// sentence names only the first of them. For Bedrock that sent someone
		// hunting for a key that was sitting right there, when what was missing
		// was the region: a wrong reason is worse than a vague one (#890).
		if h.Provider == "bedrock" {
			return bedrockUnroutableReason()
		}
		return "no API key or default model configured for " + h.Provider
	}
	if _, ok := cliTemplates[h.Provider]; ok {
		return ""
	}
	if _, ok := cliTemplates[h.ID]; ok {
		return ""
	}
	// ollama and llamafile are found on $PATH but driven over HTTP, so the
	// binary alone is not routable, the port provider registers the real heads
	// once a server answers. Say that, rather than "no executor", because the
	// user can act on it.
	if h.LocalOnly {
		return "binary only, start its local server (e.g. `ollama serve`) to route to its models"
	}
	return "no executor for provider " + h.Provider
}

// Supports reports whether Hydra can execute a discovered head today.
func Supports(h provider.Head) bool { return Unroutable(h) == "" }

// For selects the correct Executor for a given Head.
//   - registry source (agy tiers): AgyExecutor → native (execs the `agy` binary)
//   - acp source ([[acp]] in config.toml): ACPExecutor → one ACP session
//   - env source / port source / explicit endpoint: HTTPExecutor → per-provider REST
//   - everything else: CLIExecutor → subprocess
//
// env-key heads (Source=="env") carry no Executable, they are API providers
// (anthropic, openai, groq, …). HTTPExecutor.Execute dispatches on Head.Provider
// and already has an adapter for each, so env heads route to HTTP, not CLI.
//
// Local model servers reach HTTPExecutor via their Endpoint, Ollama included:
// it serves an OpenAI-compatible API and the port provider stamps the address
// it was found at. A branch here for Ollama's native /api/generate matched
// `Source`/`Provider` values no provider has ever produced, so the dialect
// beside it could not be selected (#819).
func For(h provider.Head) Executor {
	if h.Source == "registry" {
		return &AgyExecutor{}
	}
	if h.Source == "acp" {
		return &ACPExecutor{}
	}
	if h.Source == "port" || h.Source == "env" || h.Endpoint != "" {
		return &HTTPExecutor{}
	}
	return &CLIExecutor{}
}

type tokenSidecar struct {
	Model          string `json:"model"`
	Executor       string `json:"executor"`
	Source         string `json:"source"`
	PromptTokens   int    `json:"prompt_tokens"`
	ResponseTokens int    `json:"response_tokens"`
}

// writeTokenSidecar writes token usage to HYDRA_TOKEN_SIDECAR if set.
func writeTokenSidecar(model, executorName, source string, prompt, response int) {
	raw := os.Getenv("HYDRA_TOKEN_SIDECAR")
	if raw == "" {
		return
	}
	// Reject paths with traversal components or path separators in the basename.
	clean := filepath.Clean(raw)
	if !filepath.IsAbs(clean) || strings.Contains(filepath.Base(clean), "..") {
		return
	}
	// Only allow writes inside os.TempDir to prevent arbitrary file writes.
	tmpDir := filepath.Clean(os.TempDir())
	if !strings.HasPrefix(clean, tmpDir+string(filepath.Separator)) {
		return
	}
	data, _ := json.Marshal(tokenSidecar{
		Model:          model,
		Executor:       executorName,
		Source:         source,
		PromptTokens:   prompt,
		ResponseTokens: response,
	})
	// O_NOFOLLOW: a symlink planted at this path in a shared TMPDIR must not
	// redirect the write onto another file.
	f, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|oNoFollow, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(data)
	_ = f.Close()
}
