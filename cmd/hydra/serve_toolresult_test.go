// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/testutil"
)

// A tool can read a key file nobody meant to send. Its result is not the user's
// own words, so a key in it stays off a hosted model unless redacted first.
func TestServe_ToolResultsAreUntrusted(t *testing.T) {
	testutil.NewSandbox(t)
	f := litellmHeads(t, map[string]string{"a": "Done."}, "summary.general")
	d, err := dispatch.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	h := serve.Handler(serveRouter{d: d, objective: rank.Cost}, nil, nil, "")
	key := "AKIA" + "IOSFODNN7EXAMPLE"

	for name, tc := range map[string]struct {
		result, redact string
		want           int
	}{
		"a key":           {"aws_access_key_id " + key, "", http.StatusBadGateway},
		"a key, redacted": {"aws_access_key_id " + key, "on", http.StatusOK},
		"an address":      {"author sam.lee@example.com", "", http.StatusOK},
		"plain text":      {"3 files changed", "", http.StatusOK},
	} {
		body := `{"model":"hydra","messages":[{"role":"user","content":"check the repo"},` +
			`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"c1","content":"` + tc.result + `"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		if tc.redact != "" {
			req.Header.Set(serve.RedactHeader, tc.redact)
		}
		before := f.calls["a"]
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%s: status %d, want %d: %s", name, w.Code, tc.want, w.Body)
		}
		if sent := f.calls["a"] > before; sent != (tc.want == http.StatusOK) {
			t.Errorf("%s: reached the hosted model = %v", name, sent)
		}
	}
}
