// SPDX-License-Identifier: MIT

package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/ankit373/hydra/internal/checks"
	"github.com/ankit373/hydra/internal/runid"
)

// CheckCall is one POST /v1/check: a named check on an answer the client already has.
type CheckCall struct {
	Check  string
	Answer string
	Source string // what the answer must be grounded in; may be empty
	RunID  string
}

// Checker runs one named check. cmd/hydra adapts internal/checks, as it does for chat.
type Checker interface {
	Check(ctx context.Context, c CheckCall) (checks.Verdict, error)
}

type checkRequest struct {
	Check  string `json:"check"`
	Answer string `json:"answer"`
	Source string `json:"source"`
}

// check answers one POST /v1/check. No model runs, so it costs nothing.
func check(c Checker) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "use POST")
			return
		}
		raw, status, err := readBody(req)
		if err != nil {
			writeError(w, status, err.Error())
			return
		}
		var in checkRequest
		if err = json.Unmarshal(raw, &in); err != nil {
			writeError(w, http.StatusBadRequest, "could not parse the request as JSON: "+err.Error())
			return
		}
		if in.Check == "" || in.Answer == "" {
			writeError(w, http.StatusBadRequest, "check and answer are both required")
			return
		}
		if !clientCheck(in.Check) && !strings.HasPrefix(in.Check, "sum:") {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown check %q, want one of %s", in.Check, strings.Join(AnswerChecks, ", ")))
			return
		}
		id := runid.New()
		w.Header().Set(RequestIDHeader, id)
		v, err := c.Check(req.Context(), CheckCall{Check: in.Check, Answer: in.Answer, Source: in.Source, RunID: id})
		if err != nil {
			writeError(w, statusFor(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}
