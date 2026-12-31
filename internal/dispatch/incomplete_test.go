// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/testutil"
)

// A cut-off answer is not stored for the next identical request, and it counts
// against the model like any other failure.
func TestDispatch_IncompleteAnswerIsNeitherCachedNorASuccess(t *testing.T) {
	testutil.NewSandbox(t)
	var cut atomic.Bool
	cut.Store(true)
	d := healthyDispatcher(t, serverHead(t, "one", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"The answer is NOT"}}]}`+"\n\n")
		if !cut.Load() {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":" 42"},"finish_reason":"stop"}]}`+"\n\n")
		}
	}))
	d.cfg = &config.Config{CacheAnswers: true}
	ask := func(noCache bool) (*Result, error) {
		return d.Dispatch(context.Background(), "what is the answer", Options{OnStream: func(StreamEvent) {}, NoCache: noCache})
	}

	if res, err := ask(false); !errors.Is(err, executor.ErrIncomplete) {
		t.Fatalf("got %+v, %v; want ErrIncomplete", res, err)
	}
	cut.Store(false)
	res, err := ask(false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Cache != nil || res.Output != "The answer is NOT 42" {
		t.Errorf("the next request got %q, from cache %v", res.Output, res.Cache != nil)
	}

	cut.Store(true)
	for range 2 {
		_, _ = ask(true)
	}
	if _, parked := d.health.Blocked("one", time.Now()); !parked {
		t.Error("two cut-off answers in a row did not count against the model")
	}
}
