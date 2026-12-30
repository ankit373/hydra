// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/provider"
)

// streamOptions asks an OpenAI-compatible server to report usage on a streamed
// response. Without it there is no usage block at all, and the dispatch is
// logged with zero tokens and therefore zero cost (#787).
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// openAIChatChunk is one SSE `data:` payload. Usage arrives on a final chunk
// whose Choices array is empty, so a reader that requires a choice per chunk
// throws the counts away.
type openAIChatChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string         `json:"finish_reason"`
		Error        json.RawMessage `json:"error"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
	// Arrives on a 200 partway through, when the server fails after it started.
	Error json.RawMessage `json:"error"`
}

// ExecuteStream streams the OpenAI-compatible and Azure paths, which share a
// wire shape, plus Anthropic, Gemini, Cohere and Bedrock, which do not (#845,
// #851, #860, #876). Replicate is the one left on Execute: its prediction API
// polls rather than streams, so there is nothing to read incrementally.
func (e *HTTPExecutor) ExecuteStream(ctx context.Context, req Request, onDelta OnDelta) (*Response, error) {
	switch req.Head.Provider {
	case "azure":
		return e.streamOpenAILike(ctx, req, onDelta, azureStreamTarget)
	case "anthropic":
		return e.streamAnthropic(ctx, req, onDelta)
	case "google":
		return e.streamGemini(ctx, req, onDelta)
	case "cohere":
		return e.streamCohere(ctx, req, onDelta)
	case "bedrock":
		return e.streamBedrock(ctx, req, onDelta)
	case "replicate":
		// Dialects this does not stream yet. Falling back rather than failing:
		// the caller asked for output, not specifically for a stream, and
		// executor.Stream already delivers a non-streamed answer as one delta.
		return e.Execute(ctx, req)
	default:
		cfg, err := openAICompatConfigFor(req.Head)
		if err != nil {
			return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
		}
		return e.streamOpenAILike(ctx, req, onDelta, func(Request) (string, string, map[string]string, error) {
			return strings.TrimRight(cfg.BaseURL, "/") + "/v1/chat/completions", cfg.Model, cfg.Headers, nil
		})
	}
}

// streamTarget resolves the endpoint, model and headers for one dialect.
type streamTarget func(req Request) (endpoint, model string, headers map[string]string, err error)

func (e *HTTPExecutor) streamOpenAILike(ctx context.Context, req Request, onDelta OnDelta, target streamTarget) (*Response, error) {
	endpoint, model, headers, err := target(req)
	if err != nil {
		return nil, err
	}

	raw, err := json.Marshal(struct {
		openAIChatRequest
		StreamOptions *streamOptions `json:"stream_options,omitempty"`
	}{
		openAIChatRequest: openAIChatRequest{
			Model:     model,
			Messages:  buildMessages(req),
			MaxTokens: req.MaxTokens,
			Temp:      req.Temperature,
			Stream:    true,
			// A streamed request used to carry neither, so a head was asked
			// its question with the tools removed and could only answer in
			// prose, which an agent loop reads as the model declining for ever.
			Tools:      req.Tools,
			ToolChoice: req.ToolChoice,
		},
		StreamOptions: &streamOptions{IncludeUsage: true},
	})
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	var gotModel, finish string
	var inTok, outTok, cacheRead int
	var tools toolCallStream
	var recovered []ToolCall
	hold := newTextCallHold(req.Tools)

	readChunk := func(payload string, sink *deltaSink) error {
		var chunk openAIChatChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return fmt.Errorf("decode chunk: %w", err)
		}
		if err := openAIError(chunk.Error); err != nil {
			return err
		}
		if chunk.Model != "" {
			gotModel = chunk.Model
		}
		if chunk.Usage != nil {
			inTok, outTok = chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens
			cacheRead = chunk.Usage.cacheRead()
		}
		for _, c := range chunk.Choices {
			hold.write(c.Delta.Content, sink)
			for _, frag := range c.Delta.ToolCalls {
				hold.structured(sink)
				tools.add(frag)
				sink.noteStructured()
			}
			if c.FinishReason != nil && *c.FinishReason != "" {
				finish = *c.FinishReason
				if err := openAIFinishError(finish, c.Error); err != nil {
					return err
				}
				sink.markDone()
			}
		}
		return nil
	}

	sink, start, err := e.streamRequest(ctx, req.Head, httpReq, onDelta, func(body io.Reader, sink *deltaSink) error {
		err := readSSE(body, sink, readChunk)
		// Settled here, or streamRequest reads an answer still held as empty.
		recovered = hold.finish(sink, err == nil && ctx.Err() == nil)
		return err
	})
	if err != nil {
		return nil, err
	}

	// A server that ignored stream_options, or a stream cut short, leaves no
	// counts. httpResponse estimates them, the same way the buffered dialects
	// do, so the two cannot disagree about what a call with no usage cost.
	answer := httpResponse(req, sink.output(), firstNonEmpty(gotModel, model), inTok, outTok, start)
	answer.CacheReadTokens = cacheRead
	answer.Truncated = sink.truncated()
	answer.TTFT = sink.firstTokenAt()
	answer.ToolCalls = tools.done()
	answer.stopped(finish)
	// The buffered path's recovery, on the streamed half it missed (#1147, #1223).
	if len(answer.ToolCalls) == 0 && recovered != nil {
		answer.ToolCalls, answer.ToolCallsRecovered = recovered, true
		answer.FinishReason = "tool_calls"
	}
	return answer, nil
}

// sseStream is streamRequest for the dialects framed as server-sent events.
func (e *HTTPExecutor) sseStream(ctx context.Context, head provider.Head, httpReq *http.Request, onDelta OnDelta,
	onData func(payload string, sink *deltaSink) error) (*deltaSink, time.Time, error) {

	return e.streamRequest(ctx, head, httpReq, onDelta, func(body io.Reader, sink *deltaSink) error {
		return readSSE(body, sink, onData)
	})
}

// readSSE folds an event stream into sink, noting a [DONE] as its proper end.
func readSSE(body io.Reader, sink *deltaSink, onData func(payload string, sink *deltaSink) error) error {
	done, err := scanSSE(body, func(payload string) error { return onData(payload, sink) })
	if done {
		sink.markDone()
	}
	return err
}

// streamRequest is the transport half every streaming dialect shares: issue the
// request without a whole-request timeout, fail on a status, and fold the body
// through read. An answer that stopped partway is an error, never a short answer.
//
// It returns the sink rather than a Response because each dialect carries its
// model and its token counts in events of its own shape, which is the whole of
// what differs between them. Framing differs too: Bedrock answers with a binary
// event stream rather than SSE (#876).
func (e *HTTPExecutor) streamRequest(ctx context.Context, head provider.Head, httpReq *http.Request, onDelta OnDelta,
	read func(body io.Reader, sink *deltaSink) error) (*deltaSink, time.Time, error) {

	// A whole-request timeout would cut a long answer off mid-sentence rather
	// than bound a stall, so a stream is bounded by its silences (quietBody).
	client := *e.httpClient(head)
	client.Timeout = 0

	start := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, start, fmt.Errorf("http exec %s: %w", head.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, start, httpStatusError(head.ID, resp)
	}

	sink := newDeltaSink(onDelta, start)
	if b, ok := resp.Body.(*quietBody); ok {
		b.answering = sink.answering
	}
	err = read(resp.Body, sink)
	if ctxErr := ctx.Err(); err != nil && ctxErr != nil {
		err = ctxErr // the read's own error only says the connection closed
	}
	switch {
	case err != nil && sink.empty():
		return nil, start, fmt.Errorf("http exec %s: %w", head.ID, err)
	case err != nil:
		return nil, start, fmt.Errorf("http exec %s: %w: %w", head.ID, ErrIncomplete, err)
	case sink.empty():
		return nil, start, fmt.Errorf("http exec %s: empty response", head.ID)
	case !sink.finished():
		return nil, start, fmt.Errorf("http exec %s: %w: the stream ended with no finish reason", head.ID, ErrIncomplete)
	}
	return sink, start, nil
}

// ErrIncomplete marks an answer that stopped partway. What arrived has already
// been streamed, but it is not an answer to store or to serve again.
var ErrIncomplete = errors.New("the answer is incomplete")

// openAIError reads the error a server sent inside a 200, nil when raw holds
// none. It is an object from OpenAI and most servers, a bare string from some.
func openAIError(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Message != "" {
		return fmt.Errorf("the server reported: %s", body.Message)
	}
	return fmt.Errorf("the server reported: %s", raw)
}

// openAIFinishError is the failure behind finish_reason "error", which OpenRouter
// sends when the provider it called broke off.
func openAIFinishError(reason string, raw json.RawMessage) error {
	if reason != "error" {
		return nil
	}
	if err := openAIError(raw); err != nil {
		return err
	}
	return errors.New(`the server gave finish_reason "error"`)
}

// azureStreamTarget mirrors executeAzureOpenAI's endpoint construction. Azure
// puts the deployment in the path and the model nowhere, so the request body
// carries no model at all.
func azureStreamTarget(Request) (string, string, map[string]string, error) {
	base := strings.TrimRight(azureEndpoint(), "/")
	u := fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		base, url.PathEscape(azureDeployment()), url.QueryEscape(azureAPIVersion()))
	return u, "", map[string]string{"api-key": apiKeyFor("azure")}, nil
}

var _ StreamingExecutor = (*HTTPExecutor)(nil)
