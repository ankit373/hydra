// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// sentBodies is the request body req produces, buffered then streamed. The
// server refuses the call: only what was sent matters here.
func sentBodies(t *testing.T, req Request) [2]string {
	t.Helper()
	var last string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last = string(b)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	var out [2]string
	_, _ = redirect(srv).Execute(context.Background(), req)
	out[0], last = last, ""
	_, _ = redirect(srv).ExecuteStream(context.Background(), req, func(string) {})
	out[1] = last
	if out[0] == "" || out[1] == "" {
		t.Fatalf("no request was sent: %q", out)
	}
	return out
}

// The hint raises Anthropic's default and nothing else: a caller's own limit
// wins, and it never asks for more than every served Claude model gives (#2341).
func TestAnswerTokens_RaisesOnlyAnthropicsDefault(t *testing.T) {
	everyHTTPKey(t)
	for _, tc := range []struct {
		name                 string
		max, hint, wantLimit int
	}{
		{"no hint keeps the default", 0, 0, 1024},
		{"a small hint keeps the default", 0, 300, 1024},
		{"the hint is used", 0, 9000, 9000},
		{"the hint is clamped", 0, 500_000, 32_000},
		{"the caller's smaller limit wins", 256, 9000, 256},
		{"the caller's larger limit wins", 64_000, 9000, 64_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, raw := range sentBodies(t, Request{Prompt: "p", Head: head("anthropic"),
				MaxTokens: tc.max, AnswerTokens: tc.hint}) {
				var body struct {
					MaxTokens int `json:"max_tokens"`
				}
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				if body.MaxTokens != tc.wantLimit {
					t.Errorf("max_tokens = %d, want %d", body.MaxTokens, tc.wantLimit)
				}
			}
		})
	}
}

// Some models answer an unwanted max_tokens with a 400, so every other dialect
// must send the same bytes with the hint as without it.
func TestAnswerTokens_OtherProvidersUnchanged(t *testing.T) {
	everyHTTPKey(t)
	for _, p := range []string{"openai", "azure", "google", "cohere", "bedrock", "replicate"} {
		t.Run(p, func(t *testing.T) {
			req := Request{Prompt: "p", System: "s", Head: head(p)}
			without := sentBodies(t, req)
			req.AnswerTokens = 9000
			if with := sentBodies(t, req); with != without {
				t.Errorf("the hint changed the request:\n without %q\n with    %q", without, with)
			}
		})
	}
}
