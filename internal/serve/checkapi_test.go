// SPDX-License-Identifier: MIT

package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/checks"
)

// localChecker runs the real checks, as cmd/hydra's adapter does, minus the run log.
type localChecker struct{ got CheckCall }

func (c *localChecker) Check(ctx context.Context, call CheckCall) (checks.Verdict, error) {
	c.got = call
	v, err := checks.Run(ctx, call.Check, call.Answer, checks.SourcePrompt(call.Source), checks.Options{})
	if err != nil {
		return v, fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return v, nil
}

func postCheck(t *testing.T, c Checker, token, auth, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/check", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	Handler(&stubRouter{}, nil, c, token).ServeHTTP(w, req)
	return w
}

func TestCheckEndpoint_Ground(t *testing.T) {
	c := &localChecker{}
	w := postCheck(t, c, "", "", `{"check":"ground","answer":"The total is 450 dollars.","source":"The invoice total is 120 dollars."}`)
	var got checks.Verdict
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status %d, body %s: %v", w.Code, w.Body, err)
	}
	if !got.Checked || got.Passed || len(got.Unsupported) != 1 || got.Unsupported[0].Text != "450" {
		t.Errorf("verdict %+v, want a fail naming 450", got)
	}
	if id := w.Header().Get(RequestIDHeader); id == "" || id != c.got.RunID {
		t.Errorf("request id %q, checker ran under %q", id, c.got.RunID)
	}
	if !strings.Contains(w.Body.String(), `"passed":false`) || !strings.Contains(w.Body.String(), `"checked":true`) {
		t.Errorf("body %s, want passed and checked spelled out", w.Body)
	}
}

func TestCheckEndpoint_UnknownIs400(t *testing.T) {
	for _, body := range []string{
		`{"check":"spellcheck","answer":"x"}`,
		`{"check":"cmd:touch {file}","answer":"x"}`,
		`{"check":"ground"}`,
		`not json`,
	} {
		if w := postCheck(t, &localChecker{}, "", "", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, w.Code)
		}
	}
}

func TestCheckEndpoint_NeedsToken(t *testing.T) {
	body := `{"check":"ground","answer":"The total is 120 dollars.","source":"The total is 120 dollars."}`
	if w := postCheck(t, &localChecker{}, "secret", "", body); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", w.Code)
	}
	if w := postCheck(t, &localChecker{}, "secret", "Bearer secret", body); w.Code != http.StatusOK {
		t.Errorf("right token: status %d, want 200: %s", w.Code, w.Body)
	}
}
