// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/provider"
)

const partialChunk = `data: {"choices":[{"delta":{"content":"The answer is NOT"}}]}` + "\n\n"

// chatServer answers one streamed or buffered request with body, whole.
func chatServer(t *testing.T, body string) provider.Head {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return compatHead(t, srv.URL)
}

// Each of these used to come back as the answer "The answer is NOT".
func TestHTTPStream_PartialAnswerIsAnError(t *testing.T) {
	for name, tc := range map[string]struct{ tail, want string }{
		"error frame":           {`data: {"error":{"message":"upstream overloaded","code":502}}` + "\n\ndata: [DONE]\n\n", "upstream overloaded"},
		"error frame, a string": {`data: {"error":"out of memory"}` + "\n\ndata: [DONE]\n\n", "out of memory"},
		"finish_reason error": {`data: {"choices":[{"delta":{},"finish_reason":"error","error":{"message":"provider broke off"}}]}` +
			"\n\ndata: [DONE]\n\n", "provider broke off"},
		"closed early": {"", "no finish reason"},
	} {
		t.Run(name, func(t *testing.T) {
			head := chatServer(t, partialChunk+tc.tail)
			resp, err := (&HTTPExecutor{}).ExecuteStream(context.Background(), Request{Prompt: "p", Head: head}, func(string) {})
			if !errors.Is(err, ErrIncomplete) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %+v, %v; want ErrIncomplete naming %q", resp, err, tc.want)
			}
		})
	}
}

// A server may send a finish reason and just close, or [DONE] and no reason.
func TestHTTPStream_EitherEndMarkerIsEnough(t *testing.T) {
	for name, tail := range map[string]string{
		"reason only": `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"done only":   "data: [DONE]\n\n",
	} {
		head := chatServer(t, partialChunk+tail)
		if _, err := (&HTTPExecutor{}).ExecuteStream(context.Background(), Request{Prompt: "p", Head: head}, func(string) {}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHTTPStream_CancelMidStreamIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, partialChunk)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp, err := (&HTTPExecutor{}).ExecuteStream(ctx, Request{Prompt: "p", Head: compatHead(t, srv.URL)}, func(string) { cancel() })
	if !errors.Is(err, ErrIncomplete) || !errors.Is(err, context.Canceled) {
		t.Errorf("got %+v, %v; want ErrIncomplete and context.Canceled", resp, err)
	}
}

// Every other dialect says it is done in an event of its own.
func TestStream_ClosedEarlyIsAnErrorInEveryDialect(t *testing.T) {
	req := func(h provider.Head) Request { return Request{Prompt: "p", Head: h} }
	for name, run := range map[string]func(t *testing.T) (*Response, error){
		"gemini": func(t *testing.T) (*Response, error) {
			newGeminiStub(t, []string{geminiText("half", 1, 1)})
			return (&HTTPExecutor{}).ExecuteStream(context.Background(), req(geminiHead()), func(string) {})
		},
		"cohere": func(t *testing.T) (*Response, error) {
			newCohereStub(t, []string{cohereText("half")})
			return (&HTTPExecutor{}).ExecuteStream(context.Background(), req(cohereHead()), func(string) {})
		},
		"bedrock": func(t *testing.T) (*Response, error) {
			newBedrockStub(t, [][]byte{bedrockDelta("half")})
			return (&HTTPExecutor{}).ExecuteStream(context.Background(), req(bedrockHead()), func(string) {})
		},
		"anthropic": func(t *testing.T) (*Response, error) {
			newAnthropicStub(t, []string{sse("message_start", anthropicStart), anthropicText("half")})
			return (&HTTPExecutor{}).ExecuteStream(context.Background(), req(anthropicHead()), func(string) {})
		},
	} {
		t.Run(name, func(t *testing.T) {
			if resp, err := run(t); !errors.Is(err, ErrIncomplete) {
				t.Errorf("got %+v, %v; want ErrIncomplete", resp, err)
			}
		})
	}
}

func TestExecute_BufferedFailureInsideA200(t *testing.T) {
	for want, body := range map[string]string{
		"provider broke off": `{"choices":[{"message":{"content":"half"},"finish_reason":"error","error":{"message":"provider broke off"}}]}`,
		"no capacity":        `{"error":{"message":"no capacity"}}`,
	} {
		_, err := (&HTTPExecutor{}).Execute(context.Background(), Request{Prompt: "p", Head: chatServer(t, body)})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to say %q", err, want)
		}
	}
}
