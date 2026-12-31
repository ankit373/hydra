// SPDX-License-Identifier: MIT

package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/ankit373/hydra/internal/provider"
)

// Google bills thinking as output, and reports it beside the candidates' count
// rather than inside it.
func TestGemini_ThinkingTokensAreOutput(t *testing.T) {
	raw, err := os.ReadFile("testdata/gemini-api-thinking.json")
	if err != nil {
		t.Fatal(err)
	}
	var line bytes.Buffer
	if err := json.Compact(&line, raw); err != nil {
		t.Fatal(err)
	}
	newGeminiStub(t, []string{line.String()})
	streamed, err := (&HTTPExecutor{}).ExecuteStream(context.Background(),
		Request{Prompt: "p", Head: geminiHead()}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}

	srv, _ := serve(t, 200, string(raw))
	t.Setenv("GEMINI_BASE_URL", srv.URL)
	buffered, err := (&HTTPExecutor{}).Execute(context.Background(), Request{Prompt: "p", Head: geminiHead()})
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]*Response{"streamed": streamed, "buffered": buffered} {
		if r.InputTokens != 120 || r.OutputTokens != 940 || r.TokensEstimated {
			t.Errorf("%s: %d in, %d out, estimated %v; want 120 and 940 as reported",
				name, r.InputTokens, r.OutputTokens, r.TokensEstimated)
		}
	}
}

func TestHTTP_ForwardsTheCapTheClientNamed(t *testing.T) {
	for _, tc := range []struct {
		provider   string
		completion bool
		want       string
	}{
		{"openai", true, "max_completion_tokens"},
		{"openai", false, "max_tokens"},
		{"litellm", true, "max_completion_tokens"},
		// Neither documents the newer name, and Mistral refuses a field it does not know.
		{"mistral", true, "max_tokens"},
		{"local", true, "max_tokens"},
	} {
		srv := newSSEServer(t, []string{"hi"}, true)
		head := compatHead(t, srv.URL)
		head.Provider = tc.provider
		req := Request{Prompt: "p", Head: head, MaxTokens: 64, MaxCompletion: tc.completion}

		check := func(path string) {
			t.Helper()
			var sent map[string]any
			if err := json.Unmarshal(srv.body, &sent); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"max_tokens", "max_completion_tokens"} {
				if _, ok := sent[name]; ok != (name == tc.want) {
					t.Errorf("%s, %s, client sent completion=%v: %s present = %v", tc.provider, path, tc.completion, name, ok)
				}
			}
		}
		if _, err := (&HTTPExecutor{}).ExecuteStream(context.Background(), req, func(string) {}); err != nil {
			t.Fatal(err)
		}
		check("streamed")
		// The stub only streams, so the buffered reply does not parse; what was asked is the point.
		_, _ = (&HTTPExecutor{}).Execute(context.Background(), req)
		check("buffered")
	}
}

// Azure addresses its deployment in its own way, so it builds its own request.
func TestAzure_ForwardsTheCapTheClientNamed(t *testing.T) {
	srv, got := serve(t, 200, okChatBody)
	t.Setenv("AZURE_OPENAI_ENDPOINT", srv.URL)
	t.Setenv("AZURE_OPENAI_API_KEY", "test-key")
	t.Setenv("AZURE_OPENAI_DEPLOYMENT", "dep")
	if _, err := (&HTTPExecutor{}).Execute(context.Background(), Request{
		Prompt: "p", Head: provider.Head{ID: "azure", Provider: "azure", Source: "env"}, MaxTokens: 64, MaxCompletion: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got.body["max_completion_tokens"] == nil || got.body["max_tokens"] != nil {
		t.Errorf("azure was sent %v", got.body)
	}
}
