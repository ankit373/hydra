// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/testutil"
)

// From the client's request to the model's, through the real router.
func TestServe_ForwardsMaxCompletionTokens(t *testing.T) {
	testutil.NewSandbox(t)
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"data":[{"model_name":"a","model_info":{"litellm_provider":"openai"}}]}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		sent = string(raw)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("LITELLM_PROXY_URL", srv.URL)
	if err := config.Save(&config.Config{Cortex: "cody"}); err != nil {
		t.Fatal(err)
	}
	d, err := dispatch.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"litellm/a","max_completion_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	serve.Handler(serveRouter{d: d}, nil, nil, "").ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(sent, `"max_completion_tokens":64`) || strings.Contains(sent, `"max_tokens"`) {
		t.Errorf("status %d; the model was sent %s", w.Code, sent)
	}
}
