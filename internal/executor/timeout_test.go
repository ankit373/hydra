// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// Short enough to wait out in a test, long enough that a loaded runner's
// scheduling is not mistaken for a silent server.
const testWait = 400 * time.Millisecond

func waitingExecutor(w waits) *HTTPExecutor { return &HTTPExecutor{client: newClient(w)} }

func handlerHead(t *testing.T, h http.HandlerFunc) provider.Head {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return compatHead(t, srv.URL)
}

func hang(w http.ResponseWriter, r *http.Request, first string) {
	_, _ = io.Copy(io.Discard, r.Body)
	if first != "" {
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
	}
	<-r.Context().Done()
}

func gaveUp(err error) bool {
	var s *silentError
	return errors.As(err, &s)
}

func TestHTTP_AServerThatNeverAnswersIsGivenUpOn(t *testing.T) {
	head := handlerHead(t, func(w http.ResponseWriter, r *http.Request) { hang(w, r, "") })
	ex := waitingExecutor(waits{first: testWait})
	if _, err := ex.Execute(context.Background(), Request{Prompt: "p", Head: head}); !gaveUp(err) {
		t.Errorf("buffered: err = %v, want it to say nothing arrived", err)
	}
	if _, err := ex.ExecuteStream(context.Background(), Request{Prompt: "p", Head: head}, func(string) {}); !gaveUp(err) {
		t.Errorf("streamed: err = %v, want it to say nothing arrived", err)
	}
}

func TestHTTPStream_SilenceAfterTheFirstTokenIsGivenUpOn(t *testing.T) {
	head := handlerHead(t, func(w http.ResponseWriter, r *http.Request) { hang(w, r, partialChunk) })
	_, err := waitingExecutor(waits{silence: testWait}).
		ExecuteStream(context.Background(), Request{Prompt: "p", Head: head}, func(string) {})
	if !gaveUp(err) || !errors.Is(err, ErrIncomplete) {
		t.Errorf("err = %v, want an incomplete answer that went quiet", err)
	}
}

// A model that sends its role and then thinks gets the first-token wait, not the
// shorter one meant for a gap inside an answer.
func TestHTTPStream_ThinkingBeforeTheFirstTokenIsNotSilence(t *testing.T) {
	head := handlerHead(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(testWait / 2)
		_, _ = io.WriteString(w, partialChunk+"data: [DONE]\n\n")
	})
	if _, err := waitingExecutor(waits{first: time.Minute, silence: testWait / 8}).
		ExecuteStream(context.Background(), Request{Prompt: "p", Head: head}, func(string) {}); err != nil {
		t.Errorf("a model that thought first was cut off: %v", err)
	}
}

// An answer that keeps arriving outlives every limit, and so does one read by a
// consumer slower than the limit.
func TestHTTPStream_ALongAnswerIsNeverCut(t *testing.T) {
	const pieces = 12
	head := handlerHead(t, func(w http.ResponseWriter, _ *http.Request) {
		for range pieces {
			_, _ = io.WriteString(w, partialChunk)
			w.(http.Flusher).Flush()
			time.Sleep(testWait / 8)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	got := 0
	_, err := waitingExecutor(waits{first: testWait, silence: testWait}).
		ExecuteStream(context.Background(), Request{Prompt: "p", Head: head}, func(string) {
			if got++; got == 1 {
				time.Sleep(testWait * 3 / 2)
			}
		})
	if err != nil || got != pieces {
		t.Errorf("got %d of %d pieces, err %v", got, pieces, err)
	}
}

func TestWaitsFor_ReadsConfig(t *testing.T) {
	testutil.NewSandbox(t)
	if got, want := waitsFor(provider.Head{}), (waits{10 * time.Second, 10 * time.Minute, 5 * time.Minute}); got != want {
		t.Errorf("with no config, waits = %v, want %v", got, want)
	}
	if got := waitsFor(provider.Head{LocalOnly: true}).first; got != 30*time.Minute {
		t.Errorf("a local model's first-token wait = %v, want 30m", got)
	}
	if err := config.Save(&config.Config{Timeouts: config.Timeouts{
		ConnectSeconds: 3, FirstTokenSeconds: 45, StreamSilenceSeconds: -1}}); err != nil {
		t.Fatal(err)
	}
	for _, local := range []bool{false, true} {
		if got, want := waitsFor(provider.Head{LocalOnly: local}), (waits{3 * time.Second, 45 * time.Second, 0}); got != want {
			t.Errorf("local %v: waits = %v, want %v", local, got, want)
		}
	}
}

// Requests with the same limits share a client, or no connection is ever reused.
func TestClientFor_IsShared(t *testing.T) {
	testutil.NewSandbox(t)
	if clientFor(provider.Head{ID: "a"}) != clientFor(provider.Head{ID: "b"}) {
		t.Error("two heads with the same limits got two clients")
	}
}
