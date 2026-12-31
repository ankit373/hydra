// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/testutil"
)

// These were the fallbacks until #2413. Each provider has withdrawn or dated its own.
func TestFallbackModels_AreNotRetired(t *testing.T) {
	retired := map[string]string{
		"anthropic": "claude-sonnet-4-20250514", "openai": "gpt-4o", "openrouter": "anthropic/claude-sonnet-4.5",
		"google": "gemini-2.5-flash", "xai": "grok-3-latest", "groq": "llama-3.3-70b-versatile",
		"together":  "meta-llama/Llama-3.3-70B-Instruct-Turbo",
		"fireworks": "accounts/fireworks/models/llama-v3p3-70b-instruct",
		"deepseek":  "deepseek-chat", "bedrock": "anthropic.claude-3-5-sonnet-20241022-v2:0",
	}
	for id, fallback := range FallbackModels() {
		if fallback == retired[id] {
			t.Errorf("%s still falls back to %s", id, fallback)
		}
	}
}

// Sonnet 4.6 answers only through an inference profile in most Regions.
func TestBedrockFallback_UsesTheRegionsProfile(t *testing.T) {
	everyModelKey(t)
	for region, want := range map[string]string{
		"us-east-1": "us.", "eu-west-1": "eu.", "ap-southeast-2": "au.", "ap-northeast-1": "jp.",
	} {
		t.Setenv("AWS_REGION", region)
		if got := defaultModelFor("bedrock"); got != want+"anthropic.claude-sonnet-4-6" {
			t.Errorf("%s: %s, want the %s profile", region, got, want)
		}
	}
	// The rest have no profile that keeps a request where it was sent.
	for _, region := range []string{"ap-south-1", "sa-east-1", "ca-central-1", "us-gov-west-1"} {
		t.Setenv("AWS_REGION", region)
		if got := defaultModelFor("bedrock"); got != "" {
			t.Errorf("%s falls back to %s, want no fallback", region, got)
		}
		if SupportsHTTP(head("bedrock")) {
			t.Errorf("%s: the head is offered with no model to ask for", region)
		}
		if why := bedrockUnroutableReason(); !strings.Contains(why, region) || !strings.Contains(why, "BEDROCK_MODEL_ID") {
			t.Errorf("%s: reason %q names neither the Region nor the setting", region, why)
		}
	}
	t.Setenv("BEDROCK_MODEL_ID", "amazon.nova-micro-v1:0")
	if !SupportsHTTP(head("bedrock")) {
		t.Error("a head with BEDROCK_MODEL_ID set is not offered")
	}
	if got := defaultModelFor("bedrock"); got != "amazon.nova-micro-v1:0" {
		t.Errorf("BEDROCK_MODEL_ID was changed to %s", got)
	}
}

// gpt-6-luna takes tools and temperature only with reasoning off, and OpenAI's
// reasoning models refuse max_tokens. A model the user picked keeps its own effort.
func TestOpenAIBody_FitsTheFallback(t *testing.T) {
	everyModelKey(t)
	for _, tc := range []struct{ provider, setting, effort, limit string }{
		{"openai", "", "none", "max_completion_tokens"},
		{"openai", "gpt-5.4", "", "max_completion_tokens"},
		{"xai", "", "none", "max_tokens"},
		{"groq", "", "", "max_tokens"},
	} {
		t.Setenv(modelSpecs[tc.provider].envs[0], tc.setting)
		for i, raw := range bodiesSent(t, Request{Prompt: "p", Head: head(tc.provider), MaxTokens: 64}) {
			var body map[string]any
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatal(err)
			}
			effort, _ := body["reasoning_effort"].(string)
			other := map[string]string{"max_tokens": "max_completion_tokens", "max_completion_tokens": "max_tokens"}[tc.limit]
			if effort != tc.effort || body[tc.limit] != 64.0 || body[other] != nil {
				t.Errorf("%s %q, path %d: %s\nwant effort %q and the cap in %s", tc.provider, tc.setting, i, raw, tc.effort, tc.limit)
			}
		}
	}
}

// An answer that says the model is gone names the setting that changes it, before
// the body, so the one-line reason still shows it.
func TestModelGone_NamesTheSetting(t *testing.T) {
	everyModelKey(t)
	for _, tc := range []struct {
		provider string
		code     int
		body     string
		setting  string
	}{
		{"anthropic", 404, `{"type":"error","error":{"type":"not_found_error","message":"model: claude-sonnet-4-20250514"}}`, "ANTHROPIC_MODEL"},
		{"openai", 404, `{"error":{"message":"The model 'gpt-4o' does not exist or you do not have access to it.","code":"model_not_found"}}`, "OPENAI_MODEL"},
		{"google", 404, `{"error":{"code":404,"message":"models/gemini-2.5-flash is not found for API version v1beta"}}`, "GEMINI_MODEL"},
		{"groq", 400, `{"error":{"message":"The model 'llama-3.3-70b-versatile' has been decommissioned","code":"model_decommissioned"}}`, "GROQ_MODEL"},
		{"deepseek", 400, `{"error":{"message":"Model Not Exist"}}`, "DEEPSEEK_MODEL"},
		{"mistral", 400, `{"message":"Invalid model: mistral-old"}`, "MISTRAL_MODEL"},
		{"bedrock", 404, `{"message":"This model version has reached the end of its life."}`, "BEDROCK_MODEL_ID"},
		{"bedrock", 400, `{"message":"Invocation of model ID anthropic.claude-sonnet-4-6 with on-demand throughput isn't supported."}`, "BEDROCK_MODEL_ID"},
		{"anthropic", 400, `{"error":{"message":"max_tokens: too large"}}`, ""},
		{"anthropic", 529, `{"error":{"message":"model overloaded, not found"}}`, ""},
	} {
		srv, _ := serve(t, tc.code, tc.body)
		for name, err := range map[string]error{
			"buffered": second(redirect(srv).Execute(context.Background(), Request{Prompt: "p", Head: head(tc.provider)})),
			"streamed": second(redirect(srv).ExecuteStream(context.Background(), Request{Prompt: "p", Head: head(tc.provider)}, func(string) {})),
		} {
			if err == nil {
				t.Fatalf("%s %d: no error", tc.provider, tc.code)
			}
			named := strings.Contains(Reason(err), "set "+tc.setting+" to one that is")
			if named != (tc.setting != "") {
				t.Errorf("%s %s %d: reason %q, want it to name %q", tc.provider, name, tc.code, Reason(err), tc.setting)
			}
			if !strings.Contains(err.Error(), tc.body) {
				t.Errorf("%s: the provider's own words are gone: %v", tc.provider, err)
			}
		}
	}

	h := head("openrouter")
	h.Meta = map[string]string{"model": "a/b"}
	srv, _ := serve(t, 404, `{"error":{"message":"model a/b not found"}}`)
	_, err := redirect(srv).Execute(context.Background(), Request{Prompt: "p", Head: h})
	if err == nil || !strings.Contains(err.Error(), "[openrouter] models in "+config.Path()) {
		t.Errorf("err = %v, want it to name the config list", err)
	}
}

func second(_ *Response, err error) error { return err }

// bodiesSent is what req sends, buffered then streamed, to a server that refuses it.
func bodiesSent(t *testing.T, req Request) []string {
	t.Helper()
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, string(b))
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, _ = redirect(srv).Execute(context.Background(), req)
	_, _ = redirect(srv).ExecuteStream(context.Background(), req, func(string) {})
	if len(sent) != 2 {
		t.Fatalf("%d requests were sent, want 2", len(sent))
	}
	return sent
}

// everyModelKey gives each provider under test a fake credential and no model setting.
func everyModelKey(t *testing.T) {
	t.Helper()
	s := testutil.NewSandbox(t)
	for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GROQ_API_KEY", "XAI_API_KEY",
		"DEEPSEEK_API_KEY", "MISTRAL_API_KEY", "OPENROUTER_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		s.SetKey(t, k, "test")
	}
	t.Setenv("AWS_REGION", "us-east-1")
}
