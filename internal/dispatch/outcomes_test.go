// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/health"
	"github.com/ankit373/hydra/internal/ledger"
	"github.com/ankit373/hydra/internal/pending"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/runlog"
	"github.com/ankit373/hydra/internal/testutil"
)

// says answers with content, and stops for the reason given.
func says(content, finish string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+content+`"},"finish_reason":"`+finish+`"}]}`)
	}
}

func answersStatus(code int, msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":{"message":"`+msg+`"}}`)
	}
}

// claudeHead is an Anthropic-shaped head: the one that reads a tool call's
// arguments before sending, so it can refuse a request itself.
func claudeHead(t *testing.T, id string, h http.HandlerFunc) provider.Head {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_API_KEY", "test-only")
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	return provider.Head{ID: id, Name: id, Provider: "anthropic", Source: "env", AuthReady: true, CapScore: 95}
}

// toolTurn is a conversation with one tool call, and spoil breaks its arguments
// after the check at the top of Dispatch has passed them.
func toolTurn() (msgs []executor.Message, spoil func()) {
	call := executor.ToolCall{ID: "c1", Type: "function"}
	call.Function.Name, call.Function.Arguments = "f", "{}"
	msgs = []executor.Message{{Role: "user", Content: "hi"}, {Role: "assistant", ToolCalls: []executor.ToolCall{call}}}
	return msgs, func() { msgs[1].ToolCalls[0].Function.Arguments = "not json" }
}

// trail is how each attempt and the task ended, in order, as "head status".
func trail(t *testing.T, runID string) []string {
	t.Helper()
	events, err := runlog.Load(runID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range events {
		switch e.Kind {
		case runlog.KindError, runlog.KindDispatchFinished:
			out = append(out, e.Head+" "+e.Status)
		case runlog.KindTaskFinished:
			out = append(out, "task "+e.Status)
		}
	}
	return out
}

// failureCount is how many failures the breaker file holds against id.
func failureCount(t *testing.T, path, id string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	var heads map[string]struct{ Failures int }
	if err := json.Unmarshal(raw, &heads); err != nil {
		t.Fatal(err)
	}
	return heads[id].Failures
}

// Each way an attempt can end: whether the next model is asked, what the run log
// says, whether the answer is kept, and that only a model's own failure is counted.
func TestDispatch_AttemptOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		first    http.HandlerFunc
		hangUp   bool // the caller leaves while the first model is working
		spoil    bool // the request turns out to be one no model can be asked
		answer   string
		err      error
		trail    []string
		failures int
		cached   bool
	}{
		"complete": {
			first: says("one", "stop"), answer: "one", cached: true,
			trail: []string{"first ok", "task ok"},
		},
		"cut off at the length limit": {
			first: says("on", "length"), answer: "on",
			trail: []string{"first ok", "task ok"},
		},
		"cancelled": {
			hangUp: true, err: context.Canceled,
			trail: []string{"first canceled", "task canceled"},
		},
		"refused for every model": {
			spoil: true, err: executor.ErrUnaskable,
			trail: []string{"first refused"},
		},
		"refused by this model": {
			first: answersStatus(http.StatusBadRequest, "maximum context length is 10 tokens"), answer: "two", cached: true,
			trail: []string{"first failed", "second ok", "task ok"},
		},
		"model failed": {
			first: answersStatus(http.StatusInternalServerError, "boom"), answer: "two", cached: true, failures: 1,
			trail: []string{"first failed", "second ok", "task ok"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.NewSandbox(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.hangUp {
				tc.first = func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body) // or the server never sees the hang-up
					cancel()
					<-r.Context().Done()
				}
			}
			first := serverHead(t, "first", tc.first)
			opts := Options{RunID: "run-first"}
			if tc.spoil {
				first = claudeHead(t, "first", says("unused", "stop"))
				msgs, spoil := toolTurn()
				opts.Messages, opts.OnStream = msgs, func(StreamEvent) { spoil() }
			}
			first.CapScore = 95
			d := liveDispatcher(first, serverHead(t, "second", says("two", "stop")))
			d.cfg = &config.Config{CacheAnswers: true}
			path := filepath.Join(t.TempDir(), "health.json")
			d.health = health.Open(path)

			res, err := d.Dispatch(ctx, "hi", opts)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if tc.err == nil && res.Output != tc.answer {
				t.Errorf("answer = %q, want %q", res.Output, tc.answer)
			}
			if got := trail(t, "run-first"); !slices.Equal(got, tc.trail) {
				t.Errorf("the run log says %q, want %q", got, tc.trail)
			}
			if got := failureCount(t, path, "first"); got != tc.failures {
				t.Errorf("%d failures counted against the model, want %d", got, tc.failures)
			}
			if tc.err != nil {
				return
			}
			if failed := len(res.Attempts); failed != len(tc.trail)-2 {
				t.Errorf("%d attempts reported as failed: %+v", failed, res.Attempts)
			}
			again, err := d.Dispatch(context.Background(), "hi", Options{})
			if err != nil {
				t.Fatal(err)
			}
			if (again.Cache != nil) != tc.cached {
				t.Errorf("the same request again came from the cache: %v, want %v", again.Cache != nil, tc.cached)
			}
		})
	}
}

// escalating is a dispatcher whose first answer is rejected, so next is asked
// while a paid answer is already held.
func escalating(t *testing.T, next provider.Head) *Dispatcher {
	t.Helper()
	return climbingDispatcher(t,
		climbing{answeringHead(t, "h1", "first", 90), 96, 0.01}, climbing{next, 98, 0.02})
}

// An answer already paid for is served when the next model is never asked.
func TestDispatch_APaidAnswerStandsWhenTheNextModelIsNotAsked(t *testing.T) {
	t.Run("the request is refused for every model", func(t *testing.T) {
		testutil.NewSandbox(t)
		msgs, spoil := toolTurn()
		res, err := escalating(t, claudeHead(t, "h2", says("unused", "stop"))).Dispatch(context.Background(), "hi", Options{
			RunID: "run-held", Domain: climbClass, Messages: msgs,
			Escalate: func(context.Context, *Result) (bool, string) { spoil(); return true, "rejected" },
		})
		if err != nil || res.Output != "first" {
			t.Fatalf("got %+v, %v; want the first answer", res, err)
		}
		if got, want := trail(t, "run-held"), []string{"h1 ok", "h2 refused", "task ok"}; !slices.Equal(got, want) {
			t.Errorf("the run log says %q, want %q", got, want)
		}
	})
	t.Run("the next model needs approval", func(t *testing.T) {
		testutil.NewSandbox(t)
		askPolicy(t, "h2")
		res, err := escalating(t, answeringHead(t, "h2", "second", 90)).Dispatch(context.Background(), "hi", Options{
			RunID: "run-held", TaskID: "task-held", Domain: climbClass,
			Escalate: func(context.Context, *Result) (bool, string) { return true, "rejected" },
		})
		if err != nil || res.Output != "first" {
			t.Fatalf("got %+v, %v; want the first answer", res, err)
		}
		if n := len(res.Gates); n == 0 || res.Gates[n-1].Code != GateLedgerAsk {
			t.Errorf("gates %+v, want the last to say h2 needs approval", res.Gates)
		}
		if q, err := pending.Load("task-held"); err == nil {
			t.Errorf("the task was parked with an answer in hand: %+v", q)
		}
	})
}

// A check that could not be made holds the request back, and says which it was.
func TestDispatch_ACheckThatFailsSendsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(t *testing.T)
		want    string
		trail   []string
	}{
		"unreadable ledger policy": {
			breakIt: func(t *testing.T) { writeFileAt(t, ledger.DefaultPolicyPath(), "{") },
			want:    "ledger policy check failed", trail: []string{"away denied", "task failed"},
		},
		"a question that cannot be saved": {
			breakIt: func(t *testing.T) {
				askPolicy(t, "away")
				writeFileAt(t, pending.Dir(), "in the way")
			},
			want: "cannot park task",
		},
	} {
		t.Run(name, func(t *testing.T) {
			testutil.NewSandbox(t)
			tc.breakIt(t)
			head, rec := recordingHead(t, "away", "done")
			_, err := liveDispatcher(head).Dispatch(context.Background(), "hi there", Options{RunID: "run-broken"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || rec.sent() != "" {
				t.Errorf("err = %v and the head was sent %q; want nothing sent and %q", err, rec.sent(), tc.want)
			}
			if got := trail(t, "run-broken"); !slices.Equal(got, tc.trail) {
				t.Errorf("the run log says %q, want %q", got, tc.trail)
			}
		})
	}
}

func writeFileAt(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A pinned model is not ranked, so fit never sees it: the attempt has to refuse
// tools it would drop.
func TestDispatch_APinnedHeadWithoutToolsIsNotSentThem(t *testing.T) {
	s := testutil.NewSandbox(t)
	d := liveDispatcher(echoHead(t, s, "cli", 90))
	_, err := d.Dispatch(context.Background(), "hi", Options{
		RunID: "run-pinned", Head: "cli", Tools: []executor.ToolDef{{Type: "function"}},
	})
	if err == nil || !strings.Contains(err.Error(), "cannot carry tool definitions") {
		t.Errorf("err = %v, want it to say the model cannot take tools", err)
	}
	if got, want := trail(t, "run-pinned"), []string{"cli denied", "task failed"}; !slices.Equal(got, want) {
		t.Errorf("the run log says %q, want %q", got, want)
	}
}
