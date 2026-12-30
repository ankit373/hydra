// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/rank"
	"github.com/ankit373/hydra/internal/serve"
	"github.com/ankit373/hydra/internal/testutil"
)

// Through the real router: the hosted stub sees a placeholder, the client reads
// the made-up email back. The stub does not stream; internal/serve covers that.
func TestServe_RedactHeaderEndToEnd(t *testing.T) {
	testutil.NewSandbox(t)
	f := litellmHeads(t, map[string]string{"a": "Sent to <<EMAIL_1>>."}, "summary.general")
	d, err := dispatch.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	h := serve.Handler(serveRouter{d: d, objective: rank.Cost}, nil, nil, "")

	body := `{"model":"hydra","messages":[{"role":"user","content":"reply to sam.lee@example.com"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set(serve.RedactHeader, "on")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if sent := f.prompt("a"); strings.Contains(sent, "sam.lee@example.com") || !strings.Contains(sent, "<<EMAIL_1>>") {
		t.Errorf("the hosted head was sent %q", sent)
	}
	if !strings.Contains(w.Body.String(), "Sent to sam.lee@example.com.") {
		t.Errorf("the client read %s", w.Body.String())
	}
	if got := w.Header().Get(serve.RedactedHeader); got != "1" {
		t.Errorf("%s = %q, want 1", serve.RedactedHeader, got)
	}
}

// A made-up email follows a whole tool round trip: placeholder to the hosted
// head, real value to the client, placeholder again when the client sends it back.
func TestServe_RedactCoversToolRoundTrip(t *testing.T) {
	testutil.NewSandbox(t)
	const email = "sam.lee@example.com"
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"data":[{"model_name":"a","model_info":{"litellm_provider":"openai"}}]}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		if len(bodies) == 1 {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function",`+
				`"function":{"name":"send","arguments":"{\"to\":\"<<EMAIL_1>>\"}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Done."}}]}`)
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
	h := serve.Handler(serveRouter{d: d, objective: rank.Cost}, nil, nil, "")

	const tools = `"tools":[{"type":"function","function":{"name":"send"}}]`
	var lastRun string
	post := func(messages string) string {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"litellm/a",`+tools+`,"messages":[`+messages+`]}`))
		req.Header.Set(serve.RedactHeader, "on")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		lastRun = w.Header().Get(serve.RequestIDHeader)
		return w.Body.String()
	}
	const ask = `{"role":"user","content":"mail sam.lee@example.com about the refund"}`
	var first struct {
		Choices []struct{ Message json.RawMessage }
	}
	if err := json.Unmarshal([]byte(post(ask)), &first); err != nil {
		t.Fatal(err)
	}
	called := string(first.Choices[0].Message)
	if !strings.Contains(called, email) {
		t.Fatalf("the client was not given the real address to act on: %s", called)
	}
	post(ask + "," + called + `,{"role":"tool","tool_call_id":"c1","content":"sent"}`)

	for i, b := range bodies {
		if strings.Contains(b, email) || !strings.Contains(b, "EMAIL_1") {
			t.Errorf("request %d to the hosted head: %s", i+1, b)
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("%d requests reached the hosted head, want 2", len(bodies))
	}

	// With the address only in the arguments, the ledger still records it.
	post(`{"role":"user","content":"go on"},` + called + `,{"role":"tool","tool_call_id":"c1","content":"sent"}`)
	events, err := ledger.Load(ledger.DefaultPath())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(e ledger.Event) bool {
		return e.Provenance != nil && e.Provenance.RunID == lastRun && e.Provenance.Redacted["EMAIL"] == 1
	}) {
		t.Error("the ledger did not count the address that was only in the arguments")
	}
}
