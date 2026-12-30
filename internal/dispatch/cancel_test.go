// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/health"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// serverHead is an OpenAI-shaped head answered by h.
func serverHead(t *testing.T, id string, h http.HandlerFunc) provider.Head {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return provider.Head{ID: id, Name: id, Provider: "openai", Source: "env", Endpoint: srv.URL, AuthReady: true, CapScore: 90}
}

func healthyDispatcher(t *testing.T, heads ...provider.Head) *Dispatcher {
	t.Helper()
	d := liveDispatcher(heads...)
	d.health = health.Open(filepath.Join(t.TempDir(), "health.json"))
	return d
}

// A client that hangs up says nothing about the models: the chain stops at the
// one being asked, and no model is parked for it.
func TestDispatch_CancelledRequestStopsAndBlamesNoHead(t *testing.T) {
	testutil.NewSandbox(t)
	var calls atomic.Int32
	asked := make(chan struct{}, 8)
	hang := func(_ http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // or the server never sees the hang-up
		asked <- struct{}{}
		<-r.Context().Done()
	}
	d := healthyDispatcher(t, serverHead(t, "one", hang), serverHead(t, "two", hang))

	for range 3 {
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-asked; cancel() }()
		if _, err := d.Dispatch(ctx, "hi", Options{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want it to say the request was cancelled", err)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("3 cancelled requests reached %d models, want 3", n)
	}
	for _, id := range []string{"one", "two"} {
		if why, parked := d.health.Blocked(id, time.Now()); parked {
			t.Errorf("%s was parked by a client hanging up: %s", id, why)
		}
	}
}

// A request already cancelled when it arrives is not sent anywhere.
func TestDispatch_CancelledBeforeTheFirstHeadSendsNothing(t *testing.T) {
	testutil.NewSandbox(t)
	var calls atomic.Int32
	d := healthyDispatcher(t, serverHead(t, "one", func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.Dispatch(ctx, "hi", Options{}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Error("a cancelled request was sent")
	}
}

// One client's oversized prompts must not take the model from everyone else.
func TestDispatch_RequestFaultDoesNotParkTheHead(t *testing.T) {
	testutil.NewSandbox(t)
	var long atomic.Bool
	long.Store(true)
	d := healthyDispatcher(t, serverHead(t, "one", func(w http.ResponseWriter, _ *http.Request) {
		if long.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"maximum context length is 8192 tokens"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	for range 3 {
		if _, err := d.Dispatch(context.Background(), "too long", Options{}); err == nil {
			t.Fatal("a 400 was reported as an answer")
		}
	}
	long.Store(false)
	if _, err := d.Dispatch(context.Background(), "short", Options{}); err != nil {
		t.Errorf("the next request found no model: %v", err)
	}
}

// A provider that accepts the connection and never answers costs one wait, then
// the next model is asked.
func TestDispatch_AHangingHeadFallsBack(t *testing.T) {
	testutil.NewSandbox(t)
	if err := config.Save(&config.Config{Timeouts: config.Timeouts{FirstTokenSeconds: 1}}); err != nil {
		t.Fatal(err)
	}
	stuck := serverHead(t, "stuck", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	next := serverHead(t, "next", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := healthyDispatcher(t, stuck, next).Dispatch(ctx, "hi", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "next" || len(res.Attempts) != 1 {
		t.Errorf("answered by %q after %d failed attempts, want next after 1", res.Head.ID, len(res.Attempts))
	}
}
