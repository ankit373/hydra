// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

// An answer that stopped on its length limit is Truncated in every dialect,
// buffered and streamed, and one that ended by itself is not (#2341).
func TestTruncated_FollowsTheFinishReason(t *testing.T) {
	const openAI = `{"choices":[{"message":{"content":"hi"},"finish_reason":"%"}]}`
	const openAIDelta = `{"choices":[{"delta":{"content":"hi"},"finish_reason":"%"}]}`
	cases := []struct {
		provider, cut, done string
		buffered, streamed  func(reason string) string
	}{
		{"openai", "length", "stop", fill(openAI), sseFill(openAIDelta)},
		{"azure", "length", "stop", fill(openAI), sseFill(openAIDelta)},
		{"anthropic", "max_tokens", "end_turn",
			fill(`{"content":[{"type":"text","text":"hi"}],"stop_reason":"%"}`),
			func(r string) string {
				return anthropicText("hi") +
					sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+r+`"}}`)
			}},
		{"anthropic", "model_context_window_exceeded", "stop_sequence",
			fill(`{"content":[{"type":"text","text":"hi"}],"stop_reason":"%"}`),
			func(r string) string {
				return anthropicText("hi") +
					sse("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+r+`"}}`)
			}},
		{"google", "MAX_TOKENS", "STOP",
			fill(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"%"}]}`),
			sseFill(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"%"}]}`)},
		{"cohere", "MAX_TOKENS", "COMPLETE",
			fill(`{"message":{"content":[{"type":"text","text":"hi"}]},"finish_reason":"%"}`),
			func(r string) string {
				return "data: " + cohereText("hi") + "\n\n" +
					`data: {"type":"message-end","delta":{"finish_reason":"` + r + `"}}` + "\n\n"
			}},
		{"bedrock", "max_tokens", "end_turn",
			fill(`{"output":{"message":{"content":[{"text":"hi"}]}},"stopReason":"%"}`),
			func(r string) string {
				return string(bedrockDelta("hi")) + string(encodeEventFrame(
					map[string]string{":message-type": "event", ":event-type": "messageStop"},
					[]byte(`{"stopReason":"`+r+`"}`)))
			}},
	}
	for _, tc := range cases {
		for reason, want := range map[string]bool{tc.cut: true, tc.done: false} {
			t.Run(tc.provider+"/"+reason, func(t *testing.T) {
				everyHTTPKey(t)
				req := Request{Prompt: "p", Head: head(tc.provider)}

				srv, _ := serve(t, 200, tc.buffered(reason))
				got, err := redirect(srv).Execute(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				if got.Truncated != want {
					t.Errorf("buffered Truncated = %v, want %v (finish %q)", got.Truncated, want, got.FinishReason)
				}

				srv, _ = serve(t, 200, tc.streamed(reason))
				got, err = redirect(srv).ExecuteStream(context.Background(), req, func(string) {})
				if err != nil {
					t.Fatal(err)
				}
				if got.Truncated != want {
					t.Errorf("streamed Truncated = %v, want %v (finish %q)", got.Truncated, want, got.FinishReason)
				}
			})
		}
	}
}

// fill puts the finish reason where body has a %.
func fill(body string) func(string) string {
	return func(reason string) string { return strings.Replace(body, "%", reason, 1) }
}

func sseFill(chunk string) func(string) string {
	return func(reason string) string { return "data: " + fill(chunk)(reason) + "\n\ndata: [DONE]\n\n" }
}

// everyHTTPKey makes every HTTP dialect callable with a fake credential.
func everyHTTPKey(t *testing.T) {
	t.Helper()
	s := testutil.NewSandbox(t)
	for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "COHERE_API_KEY",
		"AZURE_OPENAI_API_KEY", "REPLICATE_API_TOKEN", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		s.SetKey(t, k, "test")
	}
	t.Setenv("AZURE_OPENAI_ENDPOINT", "https://x.openai.azure.com")
	t.Setenv("AZURE_OPENAI_DEPLOYMENT", "d")
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("REPLICATE_MODEL", "owner/model")
}
