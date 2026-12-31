// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/awsconf"
	"github.com/ankit373/hydra/internal/keystore"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/util"
)

// HTTPExecutor runs prompts against HTTP-based providers.
type HTTPExecutor struct {
	client *http.Client
}

func (e *HTTPExecutor) httpClient(h provider.Head) *http.Client {
	if e.client != nil {
		return e.client
	}
	return clientFor(h)
}

type openAIChatRequest struct {
	Model      string          `json:"model,omitempty"`
	Messages   []Message       `json:"messages"`
	MaxTokens  int             `json:"max_tokens,omitempty"`
	MaxOutput  int             `json:"max_completion_tokens,omitempty"`
	Temp       *float64        `json:"temperature,omitempty"`
	Stream     bool            `json:"stream"`
	Tools      []ToolDef       `json:"tools,omitempty"`
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
	// Reasoning is a head's Meta["reasoning_effort"]; "none" turns a local model's thinking off.
	Reasoning string `json:"reasoning_effort,omitempty"`
}

// takesCompletionCap are the providers that document max_completion_tokens. Mistral,
// DeepSeek, Together and Perplexity do not, and an older local server ignores it, so
// those are sent max_tokens rather than losing the cap.
var takesCompletionCap = map[string]bool{
	"openai": true, "azure": true, "openrouter": true, "litellm": true,
	"groq": true, "xai": true, "fireworks": true,
}

// capOutput sets the output cap under the name the client used for it. OpenAI's
// reasoning models refuse max_tokens (#2354).
func (r *openAIChatRequest) capOutput(req Request) {
	if req.MaxCompletion && takesCompletionCap[req.Head.Provider] {
		r.MaxOutput = req.MaxTokens
		return
	}
	r.MaxTokens = req.MaxTokens
}

type openAIChatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string          `json:"finish_reason"`
		Error        json.RawMessage `json:"error"`
	} `json:"choices"`
	Usage openAIUsage     `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// failure is why a 200 holds no whole answer, nil when it does.
func (r openAIChatResponse) failure() error {
	if err := openAIError(r.Error); err != nil {
		return err
	}
	if len(r.Choices) == 0 {
		return errors.New("empty response")
	}
	if err := openAIFinishError(r.Choices[0].FinishReason, r.Choices[0].Error); err != nil {
		return fmt.Errorf("%w: %w", ErrIncomplete, err)
	}
	return nil
}

// openAIUsage is the usage block on a buffered reply and a stream's final
// chunk. OpenAI nests the cache hit in prompt_tokens_details; DeepSeek puts
// it at the top level. Both count it inside prompt_tokens.
type openAIUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	PromptCacheHitTokens *int `json:"prompt_cache_hit_tokens"`
}

func (u openAIUsage) cacheRead() int {
	if u.PromptTokensDetails.CachedTokens != nil {
		return *u.PromptTokensDetails.CachedTokens
	}
	if u.PromptCacheHitTokens != nil {
		return *u.PromptCacheHitTokens
	}
	return 0
}

type openAICompatConfig struct {
	BaseURL string
	Model   string
	Headers map[string]string
}

var errUnsupportedHTTPProvider = errors.New("provider is discovered but not executable via Hydra's HTTP executors")

func (e *HTTPExecutor) Execute(ctx context.Context, req Request) (*Response, error) {
	switch req.Head.Provider {
	case "anthropic":
		return e.executeAnthropic(ctx, req)
	case "google":
		return e.executeGemini(ctx, req)
	case "cohere":
		return e.executeCohere(ctx, req)
	case "azure":
		return e.executeAzureOpenAI(ctx, req)
	case "bedrock":
		return e.executeBedrock(ctx, req)
	case "replicate":
		return e.executeReplicate(ctx, req)
	default:
		cfg, err := openAICompatConfigFor(req.Head)
		if err != nil {
			return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
		}
		return e.executeOpenAICompatible(ctx, req, cfg)
	}
}

// MaxTemperature is the highest temperature h's dialect accepts. Anthropic,
// Cohere and Bedrock's Converse cap it at 1 where OpenAI and Gemini take 2;
// CLI and agy heads ignore it, so any value is theirs to drop.
func MaxTemperature(h provider.Head) float64 {
	if _, ok := For(h).(*HTTPExecutor); ok {
		switch h.Provider {
		case "anthropic", "cohere", "bedrock":
			return 1
		}
	}
	return 2
}

// SupportsHTTP reports whether Hydra can execute the head over HTTP today.
func SupportsHTTP(h provider.Head) bool {
	switch h.Provider {
	case "anthropic":
		return apiKeyFor("anthropic") != "" && defaultModelFor("anthropic") != ""
	case "google":
		return apiKeyFor("google") != "" && defaultModelFor("google") != ""
	case "cohere":
		return apiKeyFor("cohere") != "" && defaultModelFor("cohere") != ""
	case "azure":
		return apiKeyFor("azure") != "" && azureEndpoint() != "" && azureDeployment() != ""
	case "bedrock":
		creds := awsconf.Resolve()
		return creds.Usable() && creds.Region != "" && defaultModelFor("bedrock") != ""
	case "replicate":
		return apiKeyFor("replicate") != "" && defaultModelFor("replicate") != ""
	default:
		_, err := openAICompatConfigFor(h)
		return err == nil
	}
}

func (e *HTTPExecutor) executeOpenAICompatible(ctx context.Context, req Request, cfg openAICompatConfig) (*Response, error) {
	msgs := buildMessages(req)
	body := openAIChatRequest{
		Model:      cfg.Model,
		Messages:   msgs,
		Temp:       req.Temperature,
		Stream:     false,
		Tools:      req.Tools,
		ToolChoice: req.ToolChoice,
		Reasoning:  req.Head.Meta["reasoning_effort"],
	}
	body.capOutput(req)
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.BaseURL, "/")+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range cfg.Headers {
		httpReq.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var cr openAIChatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&cr); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}
	if err := cr.failure(); err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}

	answer := httpResponse(req, cr.Choices[0].Message.Content,
		firstNonEmpty(cr.Model, cfg.Model),
		cr.Usage.PromptTokens, cr.Usage.CompletionTokens, start)
	answer.CacheReadTokens = cr.Usage.cacheRead()
	// An answer that only asks for tools carries no text at all, so these are
	// what say it replied rather than said nothing.
	answer.ToolCalls = cr.Choices[0].Message.ToolCalls
	answer.stopped(cr.Choices[0].FinishReason)
	// Some servers report a model's tool call as ordinary message text, and the
	// client then sees a JSON blob where a call should be and the agent loop
	// stops. Only when the server reported none, so a server that structures
	// its calls is never second-guessed (#1147).
	if len(answer.ToolCalls) == 0 {
		if calls, ok := RecoverToolCalls(answer.Output, req.Tools); ok {
			answer.ToolCalls, answer.ToolCallsRecovered = calls, true
			answer.Output = ""
			answer.FinishReason = "tool_calls"
		}
	}
	return answer, nil
}

func (e *HTTPExecutor) executeAnthropic(ctx context.Context, req Request) (*Response, error) {
	model := defaultModelFor("anthropic")
	body, err := anthropicBody(req, model, false)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicMessagesURL(), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	setAnthropicHeaders(httpReq)

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var out struct {
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string         `json:"stop_reason"`
		Usage      anthropicUsage `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&out); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}

	var text []textBlock
	var calls []ToolCall
	for _, b := range out.Content {
		if b.Type == "tool_use" {
			calls = append(calls, ToolCall{
				ID: b.ID, Type: "function", Index: len(calls),
				Function: ToolCallFunction{Name: b.Name, Arguments: toolArguments(b.Input)},
			})
			continue
		}
		text = append(text, textBlock{Text: b.Text})
	}

	answer := httpResponse(req, joinTextBlocks(text),
		firstNonEmpty(out.Model, model),
		out.Usage.prompt(), out.Usage.OutputTokens, start)
	answer.CacheReadTokens = out.Usage.CacheReadInputTokens
	answer.CacheWriteTokens = out.Usage.CacheCreationInputTokens
	answer.ToolCalls = calls
	answer.stopped(anthropicFinish(out.StopReason))
	return answer, nil
}

// anthropicMessagesURL honours ANTHROPIC_BASE_URL, the variable the official
// SDKs read, so a gateway already configured for them serves this head too.
func anthropicMessagesURL() string {
	base := firstNonEmpty(firstEnv("ANTHROPIC_BASE_URL"), "https://api.anthropic.com")
	return strings.TrimRight(base, "/") + "/v1/messages"
}

// anthropicBody and setAnthropicHeaders are shared with the streaming path, so
// the two cannot drift into asking for different things or pinning different
// API versions. Streaming is the one field that differs.
func anthropicBody(req Request, model string, stream bool) (map[string]interface{}, error) {
	system, msgs, err := anthropicConversation(buildMessages(req))
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{
		"model":      model,
		"max_tokens": defaultMaxTokens(req.MaxTokens, max(1024, min(req.AnswerTokens, anthropicHintCap))),
		"messages":   msgs,
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if system != "" {
		body["system"] = system
		if req.PromptCache {
			body["system"] = []anthropicBlock{{Type: "text", Text: system, CacheControl: ephemeral}}
		}
	}
	if len(req.Tools) > 0 {
		choice, send, err := anthropicToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		if send {
			tools := anthropicTools(req.Tools)
			if req.PromptCache {
				// Tools come first in the cached prefix, so caller order must not split it.
				slices.SortStableFunc(tools, func(a, b anthropicTool) int { return strings.Compare(a.Name, b.Name) })
				tools[len(tools)-1].CacheControl = ephemeral
			}
			body["tools"] = tools
			if choice != nil {
				body["tool_choice"] = choice
			}
		}
	}
	if stream {
		body["stream"] = true
	}
	return body, nil
}

// anthropicHintCap is the lowest output limit of any Claude model still served:
// 32K on Opus 4.1 and 4, which remain on Bedrock and Google Cloud.
// https://platform.claude.com/docs/en/about-claude/models/overview (2026-12-30)
const anthropicHintCap = 32_000

func setAnthropicHeaders(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("x-api-key", apiKeyFor("anthropic"))
	r.Header.Set("anthropic-version", "2023-06-01")
}

func (e *HTTPExecutor) executeGemini(ctx context.Context, req Request) (*Response, error) {
	model := defaultModelFor("google")
	body, err := geminiBody(req)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, geminiURL(model, false), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	setGeminiHeaders(httpReq)

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var out struct {
		Candidates []struct {
			Content struct {
				Parts []geminiPart `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata geminiUsage `json:"usageMetadata"`
		ModelVersion  string      `json:"modelVersion"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&out); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}
	if len(out.Candidates) == 0 {
		return nil, fmt.Errorf("http exec %s: empty response", req.Head.ID)
	}

	text, calls := geminiParts(out.Candidates[0].Content.Parts)
	answer := httpResponse(req, text, firstNonEmpty(out.ModelVersion, model),
		out.UsageMetadata.PromptTokenCount, out.UsageMetadata.output(), start)
	answer.CacheReadTokens = out.UsageMetadata.CachedContentTokenCount
	answer.ToolCalls = calls
	answer.stopped(geminiFinish(out.Candidates[0].FinishReason, len(calls)))
	return answer, nil
}

// geminiURL builds the generate endpoint, streaming or not. `?alt=sse` is not
// cosmetic: without it :streamGenerateContent answers with a streamed JSON
// array rather than events, which an SSE reader gets nothing at all from.
//
// The host honours GOOGLE_GEMINI_BASE_URL, and GEMINI_BASE_URL as the spelling
// several tools use, so a gateway serves the streamed and buffered paths alike.
func geminiURL(model string, stream bool) string {
	base := firstNonEmpty(firstEnv("GOOGLE_GEMINI_BASE_URL", "GEMINI_BASE_URL"),
		"https://generativelanguage.googleapis.com")
	method := "generateContent"
	if stream {
		method = "streamGenerateContent"
	}
	u := fmt.Sprintf("%s/v1beta/models/%s:%s", strings.TrimRight(base, "/"), url.PathEscape(model), method)
	if stream {
		u += "?alt=sse"
	}
	return u
}

// geminiBody and setGeminiHeaders are shared with the streaming path, so the
// two cannot drift into asking for different things.
func geminiBody(req Request) (map[string]interface{}, error) {
	system, contents, err := geminiConversation(buildMessages(req))
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{"contents": contents}
	if system != "" {
		body["system_instruction"] = map[string]interface{}{
			"parts": []map[string]string{{"text": system}},
		}
	}
	// Gemini carries both knobs inside generationConfig, so they are built
	// together or the second one overwrites the first.
	if req.MaxTokens > 0 || req.Temperature != nil {
		gen := map[string]interface{}{}
		if req.MaxTokens > 0 {
			gen["maxOutputTokens"] = req.MaxTokens
		}
		if req.Temperature != nil {
			gen["temperature"] = *req.Temperature
		}
		body["generationConfig"] = gen
	}
	if len(req.Tools) > 0 {
		cfg, err := geminiToolConfig(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		body["tools"] = geminiTools(req.Tools)
		if cfg != nil {
			body["toolConfig"] = cfg
		}
	}
	return body, nil
}

func setGeminiHeaders(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("x-goog-api-key", apiKeyFor("google"))
}

func (e *HTTPExecutor) executeCohere(ctx context.Context, req Request) (*Response, error) {
	model := defaultModelFor("cohere")
	body, err := cohereBody(req, model, false)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cohereChatURL(), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	setCohereHeaders(httpReq)

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var out struct {
		ID      string `json:"id"`
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			// The model's stated plan for what it will call. Not the answer,
			// so it is read and deliberately not rendered as one.
			ToolPlan  string     `json:"tool_plan"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
		Usage        struct {
			Tokens struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&out); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}
	finish, err := cohereFinish(out.FinishReason)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}

	answer := httpResponse(req, joinCohereBlocks(out.Message.Content), model,
		out.Usage.Tokens.InputTokens, out.Usage.Tokens.OutputTokens, start)
	answer.ToolCalls = numbered(out.Message.ToolCalls)
	answer.stopped(finish)
	return answer, nil
}

// cohereChatURL honours CO_API_URL, which is what Cohere's own SDK reads, so a
// gateway already configured for it serves this head too.
func cohereChatURL() string {
	base := firstNonEmpty(firstEnv("CO_API_URL", "COHERE_BASE_URL"), "https://api.cohere.ai")
	return strings.TrimRight(base, "/") + "/v2/chat"
}

// cohereBody and setCohereHeaders are shared with the streaming path, so the
// two cannot drift into asking for different things.
func cohereBody(req Request, model string, stream bool) (map[string]interface{}, error) {
	body := map[string]interface{}{
		"model":    model,
		"messages": buildMessages(req),
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if stream {
		body["stream"] = true
	}
	if len(req.Tools) > 0 {
		choice, err := cohereToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		// A v2 tool definition is shaped exactly like OpenAI's, so this is the
		// one dialect that needs no translation of the tools themselves.
		body["tools"] = req.Tools
		if choice != "" {
			body["tool_choice"] = choice
		}
	}
	return body, nil
}

func setCohereHeaders(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+apiKeyFor("cohere"))
}

func (e *HTTPExecutor) executeAzureOpenAI(ctx context.Context, req Request) (*Response, error) {
	body := openAIChatRequest{
		Messages: buildMessages(req),
		Temp:     req.Temperature,
		Stream:   false,
	}
	body.capOutput(req)
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(azureEndpoint(), "/")
	u := fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s", endpoint, url.PathEscape(azureDeployment()), url.QueryEscape(azureAPIVersion()))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("api-key", apiKeyFor("azure"))

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var out openAIChatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&out); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}
	if err := out.failure(); err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}

	answer := httpResponse(req, out.Choices[0].Message.Content,
		firstNonEmpty(out.Model, azureDeployment()),
		out.Usage.PromptTokens, out.Usage.CompletionTokens, start)
	answer.CacheReadTokens = out.Usage.cacheRead()
	answer.stopped(out.Choices[0].FinishReason)
	return answer, nil
}

func (e *HTTPExecutor) executeBedrock(ctx context.Context, req Request) (*Response, error) {
	model := modelFor(req.Head)
	body, err := bedrockBody(req)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, bedrockURL(model, false), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := signAWSRequest(httpReq, raw, bedrockRegion(), "bedrock"); err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var out struct {
		Output struct {
			Message struct {
				Content []bedrockBlock `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string       `json:"stopReason"`
		Usage      bedrockUsage `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&out); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}

	text, calls := bedrockBlocks(out.Output.Message.Content)
	// Emptiness means no text AND no calls: an answer that only asks for a tool
	// carries no text at all, and this check predates tool support.
	if text == "" && len(calls) == 0 {
		return nil, fmt.Errorf("http exec %s: empty response", req.Head.ID)
	}

	answer := httpResponse(req, text, model, out.Usage.prompt(), out.Usage.OutputTokens, start)
	answer.CacheReadTokens = out.Usage.CacheReadInputTokens
	answer.CacheWriteTokens = out.Usage.CacheWriteInputTokens
	answer.ToolCalls = calls
	answer.stopped(bedrockFinish(out.StopReason))
	return answer, nil
}

// bedrockUsage is Converse's usage on both paths. Like Anthropic's, inputTokens
// excludes the cached part, so prompt() adds it back.
type bedrockUsage struct {
	InputTokens           int `json:"inputTokens"`
	OutputTokens          int `json:"outputTokens"`
	CacheReadInputTokens  int `json:"cacheReadInputTokens"`
	CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
}

func (u bedrockUsage) prompt() int {
	return u.InputTokens + u.CacheReadInputTokens + u.CacheWriteInputTokens
}

// bedrockURL addresses the Converse API, which is model-agnostic: one request
// shape for every Bedrock model. The OpenAI-compatible endpoint this used to
// post to lives under /openai/v1, not /v1, and serves only the few models whose
// card lists Chat Completions, so the head could never answer (#866).
//
// AWS_ENDPOINT_URL_BEDROCK_RUNTIME, the variable the AWS SDKs read, overrides
// the regional host.
func bedrockURL(model string, stream bool) string {
	base := firstNonEmpty(firstEnv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", "AWS_ENDPOINT_URL"),
		fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", bedrockRegion()))
	method := "converse"
	if stream {
		method = "converse-stream"
	}
	return fmt.Sprintf("%s/model/%s/%s", strings.TrimRight(base, "/"), url.PathEscape(model), method)
}

// bedrockBody is the Converse request. Shared with the streaming path so the
// two cannot drift into asking for different things.
func bedrockBody(req Request) (map[string]interface{}, error) {
	system, msgs, err := bedrockConversation(buildMessages(req))
	if err != nil {
		return nil, err
	}
	body := map[string]interface{}{"messages": msgs}
	cacheSystem, cacheTools := false, false
	if req.PromptCache {
		cacheSystem, cacheTools = bedrockCacheFields(modelFor(req.Head))
	}
	if len(system) > 0 {
		blocks := make([]map[string]any, 0, len(system)+1)
		for _, s := range system {
			blocks = append(blocks, map[string]any{"text": s})
		}
		if cacheSystem {
			blocks = append(blocks, bedrockCachePoint)
		}
		body["system"] = blocks
	}
	// Converse holds both knobs in inferenceConfig, so they are built together.
	if req.MaxTokens > 0 || req.Temperature != nil {
		inf := map[string]interface{}{}
		if req.MaxTokens > 0 {
			inf["maxTokens"] = req.MaxTokens
		}
		if req.Temperature != nil {
			inf["temperature"] = *req.Temperature
		}
		body["inferenceConfig"] = inf
	}
	if len(req.Tools) > 0 {
		choice, send, err := bedrockToolChoice(req.ToolChoice)
		if err != nil {
			return nil, err
		}
		if send {
			tools := bedrockTools(req.Tools)
			cfg := map[string]any{"tools": tools}
			if cacheTools {
				cfg["tools"] = cachedBedrockTools(tools)
			}
			if choice != nil {
				cfg["toolChoice"] = choice
			}
			body["toolConfig"] = cfg
		}
	}
	return body, nil
}

func (e *HTTPExecutor) executeReplicate(ctx context.Context, req Request) (*Response, error) {
	model := defaultModelFor("replicate")
	body := map[string]interface{}{
		"model": model,
		"input": map[string]string{
			"prompt": req.Prompt,
		},
	}
	if req.System != "" {
		body["input"].(map[string]string)["system_prompt"] = req.System
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.replicate.com/v1/predictions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKeyFor("replicate"))
	httpReq.Header.Set("Prefer", "wait=30")

	start := time.Now()
	resp, err := e.httpClient(req.Head).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http exec %s: %w", req.Head.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, httpStatusError(req.Head.ID, resp)
	}

	var pred replicatePrediction
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&pred); err != nil {
		return nil, fmt.Errorf("http exec %s: decode: %w", req.Head.ID, err)
	}

	const maxPollIter = 150 // 150 × 2s = 5 min ceiling
	for i := 0; i < maxPollIter && (pred.Status == "starting" || pred.Status == "processing"); i++ {
		if pred.URLs.Get == "" {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		pred, err = e.getReplicatePrediction(ctx, req.Head, pred.URLs.Get)
		if err != nil {
			return nil, err
		}
	}

	if pred.Status != "succeeded" {
		if pred.Error != "" {
			return nil, fmt.Errorf("http exec %s: %s", req.Head.ID, pred.Error)
		}
		return nil, fmt.Errorf("http exec %s: prediction ended with status %q", req.Head.ID, pred.Status)
	}

	// Replicate's prediction API reports no token usage at all, so this
	// path logged every call as 0/0 and $0.00 measured.
	return httpResponse(req, stringifyAny(pred.Output), model, 0, 0, start), nil
}

type replicatePrediction struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Output  any    `json:"output"`
	Metrics struct {
		PredictTime float64 `json:"predict_time"`
	} `json:"metrics"`
	URLs struct {
		Get string `json:"get"`
	} `json:"urls"`
}

func (e *HTTPExecutor) getReplicatePrediction(ctx context.Context, h provider.Head, getURL string) (replicatePrediction, error) {
	if !strings.HasPrefix(getURL, "https://api.replicate.com/") {
		return replicatePrediction{}, fmt.Errorf("http exec %s: unexpected Replicate poll URL %q", h.ID, getURL)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, getURL, nil)
	if err != nil {
		return replicatePrediction{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKeyFor("replicate"))

	resp, err := e.httpClient(h).Do(httpReq)
	if err != nil {
		return replicatePrediction{}, fmt.Errorf("http exec %s: %w", h.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return replicatePrediction{}, httpStatusError(h.ID, resp)
	}

	var pred replicatePrediction
	if err := json.NewDecoder(io.LimitReader(resp.Body, int64(util.DefaultMaxBytes)+1)).Decode(&pred); err != nil {
		return replicatePrediction{}, fmt.Errorf("http exec %s: decode: %w", h.ID, err)
	}
	return pred, nil
}

func openAICompatConfigFor(h provider.Head) (openAICompatConfig, error) {
	if h.Endpoint != "" {
		cfg := openAICompatConfig{
			BaseURL: strings.TrimRight(h.Endpoint, "/"),
			// A head that names its own model is honoured here too, not only on
			// the keyed-provider path below: a LiteLLM proxy routes on the alias
			// it publishes, which is not derivable from the head id.
			Model: firstNonEmpty(h.Meta["model"], trimLocalModelID(h.ID)),
		}
		// A proxy with a master key rejects an unauthenticated request, so a
		// head discovered through one carries its credential the same way a
		// keyed provider does.
		if key := apiKeyFor(h.Provider); key != "" {
			cfg.Headers = map[string]string{"Authorization": "Bearer " + key}
		}
		return cfg, nil
	}

	// baseURL only. The auth header is built below from the raw key, never
	// stored pre-formatted: "Bearer " + "" is a non-empty string, so a table
	// holding the formatted value made the emptiness check below unreachable and
	// every OpenAI-compatible provider reported as supported with no key set
	// (#200).
	baseURLs := map[string]string{
		"openai": "https://api.openai.com",
		// OpenRouter speaks the OpenAI chat-completions wire format, so it needs
		// no executor of its own, only a base URL. Hydra already reads its
		// catalogue for pricing; this lets it dispatch there too.
		"openrouter": "https://openrouter.ai/api",
		"xai":        "https://api.x.ai",
		"groq":       "https://api.groq.com/openai",
		"together":   "https://api.together.xyz",
		"fireworks":  "https://api.fireworks.ai/inference",
		"mistral":    "https://api.mistral.ai",
		"deepseek":   "https://api.deepseek.com",
		"perplexity": "https://api.perplexity.ai",
	}
	baseURL, ok := baseURLs[h.Provider]
	if !ok {
		return openAICompatConfig{}, errUnsupportedHTTPProvider
	}

	key, model := apiKeyFor(h.Provider), modelFor(h)
	if key == "" || model == "" {
		return openAICompatConfig{}, errUnsupportedHTTPProvider
	}

	return openAICompatConfig{
		BaseURL: baseURL,
		Model:   model,
		Headers: map[string]string{"Authorization": "Bearer " + key},
	}, nil
}

// buildMessages prefers a caller's whole conversation over the single turn
// Prompt describes, since only the former can carry a tool result.
func buildMessages(req Request) []Message {
	if len(req.Messages) > 0 {
		return req.Messages
	}
	msgs := make([]Message, 0, 2)
	if req.System != "" {
		msgs = append(msgs, Message{Role: "system", Content: req.System})
	}
	msgs = append(msgs, Message{Role: "user", Content: req.Prompt})
	return msgs
}

func defaultMaxTokens(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

func trimLocalModelID(id string) string {
	for _, prefix := range []string{"ollama/", "lmstudio/"} {
		if strings.HasPrefix(id, prefix) {
			return strings.TrimPrefix(id, prefix)
		}
	}
	return id
}

func joinTextBlocks(blocks []textBlock) string {
	var parts []string
	for _, b := range blocks {
		if text := strings.TrimSpace(b.Text); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

type textBlock struct {
	Text string `json:"text"`
}

func joinCohereBlocks(blocks []struct {
	Type string `json:"type"`
	Text string `json:"text"`
}) string {
	texts := make([]textBlock, 0, len(blocks))
	for _, b := range blocks {
		texts = append(texts, textBlock{Text: b.Text})
	}
	return joinTextBlocks(texts)
}

func httpStatusError(headID string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return &StatusError{
		HeadID:     headID,
		Code:       resp.StatusCode,
		Body:       string(b),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
}

// modelFor prefers the model the discovering provider named, which is what
// lets one provider emit several heads differing only by model (#752).
// Otherwise the provider's single default, and its env override, as before.
func modelFor(h provider.Head) string {
	if m := h.Meta["model"]; m != "" {
		return m
	}
	return defaultModelFor(h.Provider)
}

func defaultModelFor(providerID string) string {
	type modelSpec struct {
		fallback string
		envs     []string
	}
	specs := map[string]modelSpec{
		"anthropic": {fallback: "claude-sonnet-4-20250514", envs: []string{"ANTHROPIC_MODEL", "HYDRA_MODEL_ANTHROPIC"}},
		"openai":    {fallback: "gpt-4o", envs: []string{"OPENAI_MODEL", "HYDRA_MODEL_OPENAI"}},
		// OpenRouter spells Claude point releases with a dot; the dashed form
		// above is Anthropic's own convention, and crossing the two left this
		// pointing at an id the catalogue has never held (#755).
		"openrouter": {fallback: "anthropic/claude-sonnet-4.5", envs: []string{"OPENROUTER_MODEL", "HYDRA_MODEL_OPENROUTER"}},
		"google":     {fallback: "gemini-2.5-flash", envs: []string{"GEMINI_MODEL", "GOOGLE_MODEL", "HYDRA_MODEL_GOOGLE"}},
		"xai":        {fallback: "grok-3-latest", envs: []string{"XAI_MODEL", "HYDRA_MODEL_XAI"}},
		"groq":       {fallback: "llama-3.3-70b-versatile", envs: []string{"GROQ_MODEL", "HYDRA_MODEL_GROQ"}},
		"together":   {fallback: "meta-llama/Llama-3.3-70B-Instruct-Turbo", envs: []string{"TOGETHER_MODEL", "HYDRA_MODEL_TOGETHER"}},
		"fireworks":  {fallback: "accounts/fireworks/models/llama-v3p3-70b-instruct", envs: []string{"FIREWORKS_MODEL", "HYDRA_MODEL_FIREWORKS"}},
		"mistral":    {fallback: "mistral-large-latest", envs: []string{"MISTRAL_MODEL", "HYDRA_MODEL_MISTRAL"}},
		"deepseek":   {fallback: "deepseek-chat", envs: []string{"DEEPSEEK_MODEL", "HYDRA_MODEL_DEEPSEEK"}},
		"bedrock":    {fallback: "anthropic.claude-3-5-sonnet-20241022-v2:0", envs: []string{"BEDROCK_MODEL_ID", "AWS_BEDROCK_MODEL_ID", "HYDRA_MODEL_BEDROCK"}},
		"perplexity": {fallback: "sonar-pro", envs: []string{"PERPLEXITY_MODEL", "HYDRA_MODEL_PERPLEXITY"}},
		"cohere":     {fallback: "command-a-plus-05-2026", envs: []string{"COHERE_MODEL", "HYDRA_MODEL_COHERE"}},
		"replicate":  {fallback: "", envs: []string{"REPLICATE_MODEL", "HYDRA_MODEL_REPLICATE"}},
	}
	spec, ok := specs[providerID]
	if !ok {
		return ""
	}
	if v := firstEnv(spec.envs...); v != "" {
		return v
	}
	return spec.fallback
}

// apiKeyEnvs names where each provider's credential can live. It is also what
// decides which credential a head subprocess is allowed to see: its own
// provider's, and no other's.
var apiKeyEnvs = func() map[string][]string {
	envs := map[string][]string{
		"anthropic":  {"ANTHROPIC_API_KEY"},
		"openai":     {"OPENAI_API_KEY"},
		"openrouter": {"OPENROUTER_API_KEY"},
		"google":     {"GEMINI_API_KEY", "GOOGLE_API_KEY"},
		"xai":        {"XAI_API_KEY"},
		"groq":       {"GROQ_API_KEY"},
		"together":   {"TOGETHER_API_KEY"},
		"fireworks":  {"FIREWORKS_API_KEY"},
		"mistral":    {"MISTRAL_API_KEY"},
		"deepseek":   {"DEEPSEEK_API_KEY"},
		"azure":      {"AZURE_OPENAI_API_KEY"},
		"perplexity": {
			"PERPLEXITY_API_KEY",
		},
		"cohere":    {"COHERE_API_KEY"},
		"replicate": {"REPLICATE_API_TOKEN"},
		// The variable TypeSafe's own SDK reads; only the decision head uses it.
		"typesafe": {"TYPESAFE_API_KEY"},
		// The variable LiteLLM's own client reads, so a machine already set up
		// to talk to a proxy needs nothing new.
		"litellm": {"LITELLM_PROXY_API_KEY"},
		// llama-server's own --api-key variable, for a server started with one.
		"llamacpp": {"LLAMA_API_KEY"},
		"vllm":     {"VLLM_API_KEY"},
	}
	return envs
}()

// apiKeyFor reads through keystore.Lookup, so a key saved in the desktop app
// reaches an HTTP head while an exported one still wins.
func apiKeyFor(providerID string) string {
	return keystore.Lookup(apiKeyEnvs[providerID]...)
}

func azureEndpoint() string   { return firstEnv("AZURE_OPENAI_ENDPOINT") }
func azureDeployment() string { return firstEnv("AZURE_OPENAI_DEPLOYMENT") }

func azureAPIVersion() string {
	return firstNonEmpty(firstEnv("AZURE_OPENAI_API_VERSION"), "2024-10-21")
}

// The environment is checked first and the shared files after, so a machine
// configured the way the AWS CLI expects is not reported as having no Bedrock
// at all (#867).
func bedrockRegion() string { return awsconf.Resolve().Region }

// bedrockUnroutableReason names which half is missing, in the order someone
// would fix them. Three conditions gate this head and the generic message
// named only the first, so a present key read as an absent one (#890).
func bedrockUnroutableReason() string {
	creds := awsconf.Resolve()
	switch {
	case creds.Deferred != "":
		return "the AWS profile declares " + creds.Deferred +
			", which needs a token exchange Hydra does not perform; export static credentials instead"
	case !creds.Usable():
		return "no AWS credentials in the environment or ~/.aws/credentials"
	case creds.Region == "":
		return "no AWS region set: export AWS_REGION or set one in ~/.aws/config"
	case defaultModelFor("bedrock") == "":
		return "no Bedrock model configured: set BEDROCK_MODEL"
	}
	// Only reached if this and SupportsHTTP disagree. Returning "" would mean
	// routable, so the head would be dispatched to on the strength of a bug
	// here; a vague refusal is the safe direction.
	return "the Bedrock head is not configured"
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// httpResponse assembles a dialect's reply and estimates whichever token count
// the provider did not report, because cost is derived from the counts, so a
// call that answered was logged as 0/0 and $0.00 *measured* (#802).
//
// Per side, not both-or-neither: a real count is never discarded, and a
// provider reporting only its prompt tokens still gets an honest output figure.
// TokensEstimated is how the cost report says the number is Hydra's, not the
// provider's, so every path must come through here rather than build a Response
// itself, which TestHTTPResponse_EveryDialectGoesThroughTheHelper enforces.
func httpResponse(req Request, output, model string, in, out int, started time.Time) *Response {
	estimated := false
	if in == 0 && req.Prompt != "" {
		in, estimated = EstimateTokens(req.Prompt), true
	}
	if out == 0 && output != "" {
		out, estimated = EstimateTokens(output), true
	}
	return &Response{
		Output:          output,
		InputTokens:     in,
		OutputTokens:    out,
		Duration:        measured(time.Since(started)),
		Model:           model,
		TokensEstimated: estimated,
	}
}

// stopped records why the model ended its answer. One that hit its length limit
// is cut off, the same as one the accumulator capped.
func (r *Response) stopped(reason string) {
	r.FinishReason = reason
	if reason == "length" {
		r.Truncated = true
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func signAWSRequest(req *http.Request, payload []byte, region, service string) error {
	// Resolved once: the id, the secret and the token have to come from the
	// same profile, and three independent lookups could pair an id from the
	// environment with a secret from a file and sign nothing.
	creds := awsconf.Resolve()
	if !creds.Usable() {
		return errors.New("missing AWS credentials")
	}
	accessKey, secretKey := creds.AccessKeyID, creds.SecretAccessKey

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}

	payloadHash := sha256Hex(payload)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := req.URL.Query().Encode()
	canonicalHeaders, signedHeaders := canonicalHeaders(req)
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := strings.Join([]string{dateStamp, region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signingKey := awsSigningKey(secretKey, dateStamp, region, service)
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
	auth := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey,
		credentialScope,
		signedHeaders,
		signature,
	)
	req.Header.Set("Authorization", auth)
	return nil
}

func canonicalHeaders(req *http.Request) (string, string) {
	keys := []string{"content-type", "host", "x-amz-content-sha256", "x-amz-date"}
	if req.Header.Get("X-Amz-Security-Token") != "" {
		keys = append(keys, "x-amz-security-token")
	}

	var b strings.Builder
	for _, key := range keys {
		switch key {
		case "host":
			b.WriteString("host:" + req.URL.Host + "\n")
		default:
			// Header.Get canonicalises its argument itself (S1035).
			b.WriteString(key + ":" + strings.TrimSpace(req.Header.Get(key)) + "\n")
		}
	}
	return b.String(), strings.Join(keys, ";")
}

func awsSigningKey(secret, date, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), date)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func stringifyAny(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []any:
		// Joined with nothing between them. Replicate's predictions API streams a
		// text answer as an array of *token fragments*, ["Hel", "lo", ", wor",
		// "ld"], and its own clients concatenate them. Joining with "\n" put a
		// line break between every token, so every Replicate answer arrived as
		// one fragment per line. Its own tests asserted that, which is how the
		// shape survived: they pinned the implementation rather than the format.
		parts := make([]string, 0, len(x))
		for _, item := range x {
			s := stringifyAny(item)
			if s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "")
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(raw)
	}
}
