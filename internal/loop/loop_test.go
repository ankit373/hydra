// SPDX-License-Identifier: MIT

package loop

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// serveStub plays hyctl serve: it answers each request with the next scripted
// turn and keeps every history it was sent.
type serveStub struct {
	mu    sync.Mutex
	turns []Message
	cost  float64
	got   [][]Message
}

func (s *serveStub) start(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "wrong path or token", http.StatusUnauthorized)
			return
		}
		var req struct{ Messages []Message }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, req.Messages)
		turn := s.turns[min(len(s.got), len(s.turns))-1]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": turn}},
			"usage":   map[string]any{"cost": s.cost},
		})
	}))
	t.Cleanup(srv.Close)
	return &Client{URL: srv.URL, Token: "tok", Model: "hydra"}
}

func call(id string) Message {
	return Message{Role: "assistant", ToolCalls: []ToolCall{{
		ID: id, Type: "function", Function: FunctionCall{Name: "echo", Arguments: `{"text":"` + id + `"}`},
	}}}
}

type echoTool struct{ calls int }

func (e *echoTool) Def() ToolDef {
	return ToolDef{Type: "function", Function: Function{Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}}
}

func (e *echoTool) Call(_ context.Context, args json.RawMessage) (string, error) {
	e.calls++
	var a struct{ Text string }
	err := json.Unmarshal(args, &a)
	return "echo " + a.Text, err
}

func TestLoop_StopsWithoutToolCall(t *testing.T) {
	s := &serveStub{turns: []Message{call("a"), {Role: "assistant", Content: "done"}}}
	tool := &echoTool{}
	res, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{tool}}, "sys", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != Answered || res.Answer != "done" || res.Steps != 2 || tool.calls != 1 {
		t.Errorf("got stop=%s answer=%q steps=%d calls=%d, want answered after one tool call",
			res.Stop, res.Answer, res.Steps, tool.calls)
	}
}

func TestLoop_StepCap(t *testing.T) {
	s := &serveStub{turns: []Message{call("a")}}
	res, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{&echoTool{}}, MaxSteps: 3}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != StepCap || res.Steps != 3 || len(s.got) != 3 {
		t.Errorf("stop=%s steps=%d requests=%d, want step_cap after 3", res.Stop, res.Steps, len(s.got))
	}
}

func TestLoop_CostCap(t *testing.T) {
	s := &serveStub{turns: []Message{call("a")}, cost: 0.4}
	tool := &echoTool{}
	cfg := Config{Client: s.start(t), Tools: []Tool{tool}, MaxCostUSD: 1}
	res, err := Run(context.Background(), cfg, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	// 0.4 + 0.4 is under the cap, the third reply crosses it and its call never runs.
	if res.Stop != CostCap || res.Steps != 3 || tool.calls != 2 {
		t.Errorf("stop=%s steps=%d calls=%d, want cost_cap on the third reply", res.Stop, res.Steps, tool.calls)
	}
	if res.CostUSD < 1.2-1e-9 || res.CostUSD > 1.2+1e-9 {
		t.Errorf("cost %v, want the three replies summed", res.CostUSD)
	}
}

func TestLoop_Canceled(t *testing.T) {
	s := &serveStub{turns: []Message{call("a")}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := Run(ctx, Config{Client: s.start(t)}, "", "task")
	if res.Stop != Canceled || err == nil || len(s.got) != 0 {
		t.Errorf("stop=%s err=%v requests=%d, want canceled before any request", res.Stop, err, len(s.got))
	}
}

func TestLoop_ToolResultAppended(t *testing.T) {
	s := &serveStub{turns: []Message{call("a"), {Role: "assistant", ToolCalls: []ToolCall{{
		ID: "b", Type: "function", Function: FunctionCall{Name: "nope", Arguments: "{}"},
	}}}, {Role: "assistant", Content: "done"}}}
	if _, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{&echoTool{}}}, "", "task"); err != nil {
		t.Fatal(err)
	}
	second := s.got[1]
	last := second[len(second)-1]
	if last.Role != "tool" || last.ToolCallID != "a" || last.Content != "echo a" {
		t.Errorf("second request ends with %+v, want the echo result for call a", last)
	}
	third := s.got[2]
	if got := third[len(third)-1].Content; !strings.Contains(got, `no tool named "nope"`) {
		t.Errorf("an unknown tool came back as %q, want an error the model can read", got)
	}
}

func TestLoop_ServeErrorEndsRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no head", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	_, err := Run(context.Background(), Config{Client: &Client{URL: srv.URL}}, "", "task")
	if err == nil || !strings.Contains(err.Error(), strconv.Itoa(http.StatusBadGateway)) {
		t.Errorf("err = %v, want the serve status", err)
	}
}

// The loop must stay movable to its own repo: standard library only.
func TestLoop_ImportsOnlyServeClient(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(fset, f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range parsed.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s; the loop reaches hydra only through serve", f, path)
			}
		}
	}
}

type pinTool struct {
	echoTool
	text string
}

func (p *pinTool) Pinned() string { return p.text }

func TestLoop_PinnedJoinsSystemTurn(t *testing.T) {
	for _, system := range []string{"sys", ""} {
		s := &serveStub{turns: []Message{call("a"), {Role: "assistant", Content: "done"}}}
		pin := &pinTool{text: "plan: step 1"}
		res, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{pin}}, system, "task")
		if err != nil {
			t.Fatal(err)
		}
		for i, sent := range s.got {
			if sent[0].Role != "system" || !strings.HasSuffix(sent[0].Content, "plan: step 1") {
				t.Errorf("system %q, request %d opens with %+v, want the pinned text in the system turn", system, i, sent[0])
			}
		}
		if strings.Contains(res.History[0].Content, "plan") {
			t.Errorf("the pinned text leaked into the history: %+v", res.History[0])
		}
	}
}

func TestLoop_StallNotice(t *testing.T) {
	s := &serveStub{turns: []Message{call("a")}}
	var steps []Step
	cfg := Config{Client: s.start(t), Tools: []Tool{&echoTool{}}, MaxSteps: 5, OnStep: func(st Step) { steps = append(steps, st) }}
	res, err := Run(context.Background(), cfg, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	notices := 0
	for _, m := range res.History {
		if m.Content == StallNotice {
			notices++
		}
	}
	if notices != 1 {
		t.Errorf("%d stall notices over 5 identical calls, want exactly one", notices)
	}
	if last := s.got[3]; last[len(last)-1].Content != StallNotice {
		t.Errorf("the fourth request should end with the notice, ends with %+v", last[len(last)-1])
	}
	if len(steps) != 5 || steps[0].ResultBytes != len("echo a") || len(steps[0].Calls) != 1 {
		t.Errorf("steps = %+v", steps)
	}
}

func TestLoop_CompactSavedBytes(t *testing.T) {
	s := &serveStub{turns: []Message{call("a"), call("b"), {Role: "assistant", Content: "done"}}}
	var steps []Step
	drop := func(h []Message) []Message { return h[:1] }
	cfg := Config{Client: s.start(t), Tools: []Tool{&echoTool{}}, Compact: drop, OnStep: func(st Step) { steps = append(steps, st) }}
	res, err := Run(context.Background(), cfg, "", "a long task")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.got[1]) != 1 || len(res.History) != 6 {
		t.Errorf("sent %d turns, history %d; want the request cut and the history whole", len(s.got[1]), len(res.History))
	}
	if len(steps) != 2 || steps[0].SavedBytes != 0 || steps[1].SavedBytes != len("echo a") {
		t.Errorf("steps = %+v, want the second to have saved the first result", steps)
	}
}

func TestLoop_StallNoticeWithinOneStep(t *testing.T) {
	four := call("a")
	four.ToolCalls = slices.Repeat(four.ToolCalls, 4)
	s := &serveStub{turns: []Message{four, {Role: "assistant", Content: "done"}}}
	res, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{&echoTool{}}}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if last := s.got[1]; last[len(last)-1].Content != StallNotice {
		t.Errorf("four identical calls in one step, next request ends with %+v, want the notice", last[len(last)-1])
	}
	if res.Answer != "done" {
		t.Errorf("answer = %q", res.Answer)
	}
}

// passOn is a check that fails every answer but want, and counts the answers it saw.
type passOn struct {
	want string
	seen []string
}

func (p *passOn) check(_ context.Context, answer string, _ []Message) Verdict {
	p.seen = append(p.seen, answer)
	return Verdict{Checked: true, Passed: answer == p.want, Feedback: "fix: " + answer}
}

func answer(text string) Message { return Message{Role: "assistant", Content: text} }

func TestLoop_CheckPassEnds(t *testing.T) {
	s := &serveStub{turns: []Message{call("a"), answer("good")}}
	p := &passOn{want: "good"}
	res, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{&echoTool{}}, Check: p.check, Retries: 1}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != Checked || res.Verdict == nil || !res.Verdict.Passed || res.Retried != 0 || len(p.seen) != 1 {
		t.Errorf("stop=%s verdict=%+v retried=%d checks=%d, want one passing check", res.Stop, res.Verdict, res.Retried, len(p.seen))
	}
}

func TestLoop_CheckFailRetriesOnce(t *testing.T) {
	s := &serveStub{turns: []Message{answer("bad"), call("a"), answer("good")}}
	p := &passOn{want: "good"}
	res, err := Run(context.Background(), Config{Client: s.start(t), Tools: []Tool{&echoTool{}}, Check: p.check, Retries: 1}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != Checked || !res.Verdict.Passed || res.Retried != 1 || res.Answer != "good" || res.Steps != 3 {
		t.Errorf("stop=%s verdict=%+v retried=%d answer=%q steps=%d, want a pass after one retry",
			res.Stop, res.Verdict, res.Retried, res.Answer, res.Steps)
	}
	if last := s.got[1][len(s.got[1])-1]; last.Role != "user" || last.Content != "fix: bad" {
		t.Errorf("the request after a fail ends with %+v, want the check's feedback", last)
	}
}

func TestLoop_EndsNotVerified(t *testing.T) {
	s := &serveStub{turns: []Message{answer("bad")}}
	p := &passOn{want: "good"}
	res, err := Run(context.Background(), Config{Client: s.start(t), Check: p.check, Retries: 2}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != Checked || res.Verdict.Passed || res.Retried != 2 || len(p.seen) != 3 || len(s.got) != 3 {
		t.Errorf("stop=%s verdict=%+v retried=%d checks=%d requests=%d, want a fail after two retries",
			res.Stop, res.Verdict, res.Retried, len(p.seen), len(s.got))
	}
}

func TestLoop_CheckRetryStopsAtCaps(t *testing.T) {
	s := &serveStub{turns: []Message{answer("bad")}, cost: 0.5}
	p := &passOn{want: "good"}
	res, err := Run(context.Background(), Config{Client: s.start(t), Check: p.check, Retries: 5, MaxSteps: 2}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != StepCap || res.Verdict.Passed || len(s.got) != 2 {
		t.Errorf("stop=%s verdict=%+v requests=%d, want the step cap to win over retries", res.Stop, res.Verdict, len(s.got))
	}
	s = &serveStub{turns: []Message{answer("bad")}, cost: 0.5}
	res, err = Run(context.Background(), Config{Client: s.start(t), Check: p.check, Retries: 5, MaxCostUSD: 1}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != CostCap || res.Verdict.Passed || len(s.got) != 2 {
		t.Errorf("stop=%s verdict=%+v requests=%d, want the cost cap to win over retries", res.Stop, res.Verdict, len(s.got))
	}
}

func TestLoop_CheckNotRunEnds(t *testing.T) {
	s := &serveStub{turns: []Message{answer("bad")}}
	off := func(context.Context, string, []Message) Verdict { return Verdict{} }
	res, err := Run(context.Background(), Config{Client: s.start(t), Check: off, Retries: 3}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != Checked || res.Verdict.Checked || res.Retried != 0 || len(s.got) != 1 {
		t.Errorf("stop=%s verdict=%+v retried=%d, want the run to end when the check cannot run", res.Stop, res.Verdict, res.Retried)
	}
}

func TestLoop_NoCheckSaysNotChecked(t *testing.T) {
	s := &serveStub{turns: []Message{answer("done")}}
	res, err := Run(context.Background(), Config{Client: s.start(t), Retries: 1}, "", "task")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != Answered || res.Verdict != nil {
		t.Errorf("stop=%s verdict=%+v, want answered with no verdict", res.Stop, res.Verdict)
	}
}

func TestClient_NamesItsHarness(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Hydra-Harness")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, Model: "hydra"}
	if _, _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil); err != nil {
		t.Fatal(err)
	}
	if got != Harness {
		t.Errorf("X-Hydra-Harness %q, want %q so serve records the loop's answers apart", got, Harness)
	}
}
