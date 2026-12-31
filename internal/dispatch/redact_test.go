// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ankit373/hydra/internal/executor"
	"github.com/ankit373/hydra/internal/handoff"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/testutil"
)

// Made-up values only.
const (
	redactEmail  = "sam.lee@example.com"
	redactPrompt = "reply to " + redactEmail + " about the refund"
)

func TestDispatch_RedactSendsPlaceholdersToRemote(t *testing.T) {
	testutil.NewSandbox(t)
	away, rec := recordingHead(t, "away", "done")

	if _, err := liveDispatcher(away).Dispatch(context.Background(), redactPrompt, Options{Redact: true}); err != nil {
		t.Fatal(err)
	}
	if got := rec.sent(); strings.Contains(got, redactEmail) || !strings.Contains(got, "<<EMAIL_1>>") {
		t.Errorf("the remote head was sent %q, want the email as <<EMAIL_1>>", got)
	}
}

// [policies.pii] action = "redact" turns it on without the flag.
func TestDispatch_RedactPolicyActionSendsPlaceholders(t *testing.T) {
	testutil.NewSandbox(t)
	away, rec := recordingHead(t, "away", "done")
	d := liveDispatcher(away)
	d.policy = policy.New(policy.DefaultRules(policy.PIIRedact))

	if _, err := d.Dispatch(context.Background(), redactPrompt, Options{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.sent(), redactEmail) {
		t.Error("the pii-redact rule fired but the remote head saw the email")
	}
}

func TestDispatch_RedactSendsOriginalToLocal(t *testing.T) {
	testutil.NewSandbox(t)
	home, rec := recordingHead(t, "home", "done")
	home.LocalOnly = true

	res, err := liveDispatcher(home).Dispatch(context.Background(), redactPrompt, Options{Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.sent(); got != redactPrompt {
		t.Errorf("the local head was sent %q, want the original", got)
	}
	if res.Redacted != 0 {
		t.Errorf("Redacted = %d for a local head, want 0", res.Redacted)
	}
}

// Checks judge the answer the user will read, so the placeholder is gone by then.
func TestDispatch_RedactRestoresBeforeChecks(t *testing.T) {
	testutil.NewSandbox(t)
	away, _ := recordingHead(t, "away", "I wrote to <<EMAIL_1>> and cc'd <<EMAIL_9>>.")
	var checked string
	opts := Options{Redact: true, Escalate: func(_ context.Context, r *Result) (bool, string) {
		checked = r.Output
		return false, ""
	}}

	res, err := liveDispatcher(away).Dispatch(context.Background(), redactPrompt, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := "I wrote to " + redactEmail + " and cc'd <<EMAIL_9>>."
	if checked != want || res.Output != want {
		t.Errorf("check saw %q, caller got %q, want %q", checked, res.Output, want)
	}
	if res.Redacted != 1 || len(res.Unrestored) != 1 || res.Unrestored[0] != "<<EMAIL_9>>" {
		t.Errorf("Redacted=%d Unrestored=%v, want 1 and [<<EMAIL_9>>]", res.Redacted, res.Unrestored)
	}
}

// A secret file still goes local, or is refused; redaction never relaxes that.
func TestDispatch_RedactKeepsSecretFilesLocal(t *testing.T) {
	testutil.NewSandbox(t)
	away, awayRec := recordingHead(t, "away", "done")
	home, _ := recordingHead(t, "home", "done")
	home.LocalOnly = true

	res, err := liveDispatcher(away, home).Dispatch(context.Background(), redactPrompt,
		Options{Redact: true, Resource: "deploy/.env"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "home" || awayRec.sent() != "" {
		t.Errorf("answered by %q; a .env resource must stay local with --redact", res.Head.ID)
	}
	if _, err := liveDispatcher(away).Dispatch(context.Background(), redactPrompt,
		Options{Redact: true, Resource: "deploy/.env"}); err == nil {
		t.Error("with nothing local, a .env resource was sent redacted instead of refused")
	}
}

func redactPair(t *testing.T, hostedAnswer string) (*Dispatcher, *promptRecorder) {
	t.Helper()
	testutil.NewSandbox(t)
	away, _ := recordingHead(t, "away", hostedAnswer)
	home, homeRec := recordingHead(t, "home", "answered locally")
	home.LocalOnly, home.CapScore = true, 40
	return liveDispatcher(away, home), homeRec
}

func TestDispatch_UnknownPlaceholderReroutesLocal(t *testing.T) {
	d, homeRec := redactPair(t, "Sent to <<EMAIL_7>>.")
	res, err := d.Dispatch(context.Background(), redactPrompt, Options{Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "home" || homeRec.sent() != redactPrompt {
		t.Errorf("answered by %q, local head sent %q; want a local rerun on the original", res.Head.ID, homeRec.sent())
	}
	if !strings.Contains(res.RedactionMiss, "<<EMAIL_7>>") {
		t.Errorf("RedactionMiss = %q, want it to name the made-up placeholder", res.RedactionMiss)
	}
}

// The rerun is a dispatch of its own, which puts the handoff in front once more (#2549).
func TestDispatch_LocalRerunGetsTheHandoffOnce(t *testing.T) {
	d, homeRec := redactPair(t, "Sent to <<EMAIL_7>>.")
	path := filepath.Join(t.TempDir(), "handoff.json")
	if err := (&handoff.Handoff{From: "agent-1", Task: "earlier task"}).Save(path); err != nil {
		t.Fatal(err)
	}
	want, err := handoff.Inject(path, redactPrompt)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.Dispatch(context.Background(), redactPrompt, Options{Redact: true, HandoffFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "home" || homeRec.sent() != want {
		t.Errorf("answered by %q, local head sent %q, want %q", res.Head.ID, homeRec.sent(), want)
	}
}

func TestDispatch_CannotSeeReroutesLocal(t *testing.T) {
	d, _ := redactPair(t, "I cannot see the domain of <<EMAIL_1>>, so I cannot say.")
	res, err := d.Dispatch(context.Background(), redactPrompt, Options{Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "home" || !strings.Contains(res.RedactionMiss, "<<EMAIL_1>>") {
		t.Errorf("answered by %q with miss %q, want a local rerun naming <<EMAIL_1>>", res.Head.ID, res.RedactionMiss)
	}
}

// A plain answer that uses the placeholder is not a miss.
func TestDispatch_UsedPlaceholderStaysHosted(t *testing.T) {
	d, homeRec := redactPair(t, "Sent to <<EMAIL_1>>.")
	res, err := d.Dispatch(context.Background(), redactPrompt, Options{Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "away" || res.RedactionMiss != "" || homeRec.sent() != "" {
		t.Errorf("answered by %q, miss %q: a usable answer was rerun", res.Head.ID, res.RedactionMiss)
	}
}

func TestDispatch_NoLocalHeadAddsNote(t *testing.T) {
	testutil.NewSandbox(t)
	away, _ := recordingHead(t, "away", "Sent to <<EMAIL_7>>.")
	res, err := liveDispatcher(away).Dispatch(context.Background(), redactPrompt, Options{Redact: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head.ID != "away" || !strings.Contains(res.RedactionMiss, "<<EMAIL_7>>") {
		t.Errorf("answered by %q with miss %q, want the hosted answer and a note", res.Head.ID, res.RedactionMiss)
	}
}

// bodyHead answers "done" and keeps the last request body it was sent.
func bodyHead(t *testing.T, id string) (provider.Head, func() string) {
	t.Helper()
	var body atomic.Value
	body.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body.Store(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	}))
	t.Cleanup(srv.Close)
	return provider.Head{ID: id, Name: id, Provider: "openai", Source: "env", Endpoint: srv.URL, AuthReady: true, CapScore: 90},
		func() string { return body.Load().(string) }
}

func toolTurns(args string) []executor.Message {
	return []executor.Message{
		{Role: "user", Content: "send the refund note"},
		{Role: "assistant", ToolCalls: []executor.ToolCall{{ID: "c1", Type: "function",
			Function: executor.ToolCallFunction{Name: "send", Arguments: args}}}},
		{Role: "tool", ToolCallID: "c1", Content: "sent"},
	}
}

// A client sends a tool call back on its next turn with the real values in it.
func TestDispatch_RedactCoversToolCallArguments(t *testing.T) {
	testutil.NewSandbox(t)
	for name, tc := range map[string]struct{ args, secret, want string }{
		"email":         {`{"to":"` + redactEmail + `"}`, redactEmail, `{"to":"<<EMAIL_1>>"}`},
		"escaped":       {`{"to":"sam.lee\u0040example.com"}`, `sam.lee`, `{"to":"<<EMAIL_1>>"}`},
		"nested":        {`{"cc":[{"addr":"` + redactEmail + `"}],"n":3}`, redactEmail, `{"cc":[{"addr":"<<EMAIL_1>>"}],"n":3}`},
		"secret key":    {`{"password":"correct-horse9"}`, "correct-horse9", `{"password":"<<CREDENTIALS_1>>"}`},
		"card number":   {`{"card":4111111111111111}`, "4111111111111111", `{"card":"<<CREDIT_CARD_1>>"}`},
		"nothing in it": {`{"id":12345678901234567890}`, redactEmail, `{"id":12345678901234567890}`},
	} {
		t.Run(name, func(t *testing.T) {
			away, body := bodyHead(t, "away")
			msgs := toolTurns(tc.args)
			if _, err := liveDispatcher(away).Dispatch(context.Background(), "send the refund note",
				Options{Redact: true, Messages: msgs}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(body(), tc.secret) {
				t.Errorf("the hosted head was sent the value: %s", body())
			}
			var sent struct{ Messages []executor.Message }
			if err := json.Unmarshal([]byte(body()), &sent); err != nil {
				t.Fatal(err)
			}
			if got := sent.Messages[1].ToolCalls[0].Function.Arguments; got != tc.want {
				t.Errorf("arguments sent = %s, want %s", got, tc.want)
			}
			if msgs[1].ToolCalls[0].Function.Arguments != tc.args {
				t.Error("the caller's own messages were changed; a local fallback would get placeholders")
			}
		})
	}
}

// A restored value with a quote in it stays inside its JSON string.
func TestRestoreResponse_KeepsArgumentsParseable(t *testing.T) {
	v := policy.NewVault()
	const line = `password: "correct-horse9"`
	policy.RedactReversible(line, v)
	resp := &executor.Response{ToolCalls: []executor.ToolCall{{
		Function: executor.ToolCallFunction{Name: "note", Arguments: `{"text": "<<CREDENTIALS_1>>"}`}}}}
	restoreResponse(resp, v)
	var args struct{ Text string }
	if err := json.Unmarshal([]byte(resp.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("restored arguments do not parse: %v in %s", err, resp.ToolCalls[0].Function.Arguments)
	}
	if args.Text != line {
		t.Errorf("restored %q, want %q", args.Text, line)
	}
}
