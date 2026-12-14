// SPDX-License-Identifier: MIT

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/loop"
)

func history(results int) []loop.Message {
	h := []loop.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "task"}}
	for i := range results {
		id := fmt.Sprint(i)
		h = append(h,
			loop.Message{Role: "assistant", ToolCalls: []loop.ToolCall{{ID: id}}},
			loop.Message{Role: "tool", ToolCallID: id, Content: strings.Repeat("r", 1000) + id})
	}
	return h
}

func TestLoop_MasksOldToolResults(t *testing.T) {
	h := history(6)
	got := Masker(DefaultKeepResults)(h)
	for i, m := range got[:len(got)-6] {
		if m.Role == "tool" && !strings.Contains(m.Content, "masked: 1001 bytes, ref call "+m.ToolCallID) {
			t.Errorf("turn %d kept an old result whole: %.40q", i, m.Content)
		}
	}
	if got[0].Content != "sys" || got[1].Content != "task" {
		t.Errorf("system or user turn changed: %+v", got[:2])
	}
	if len(got[3].Content) >= 1000 || h[3].Content != strings.Repeat("r", 1000)+"0" {
		t.Error("the masker must cut the request and leave the history it was given alone")
	}
}

func TestLoop_KeepsLastK(t *testing.T) {
	got := Masker(DefaultKeepResults)(history(6))
	tools := 0
	for i := len(got) - 1; i >= 0 && tools < DefaultKeepResults; i-- {
		if got[i].Role == "tool" {
			tools++
			if !strings.HasPrefix(got[i].Content, strings.Repeat("r", 1000)) {
				t.Errorf("recent result %d was masked: %.40q", i, got[i].Content)
			}
		}
	}
	short := history(2)
	if out := Masker(DefaultKeepResults)(short); out[3].Content != short[3].Content {
		t.Error("fewer results than K should send everything whole")
	}
}

// A 30-step run sends a history that stops growing once masking starts.
func TestLoop_MaskedHistoryStaysBounded(t *testing.T) {
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := new(strings.Builder)
		var req struct{ Messages []loop.Message }
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			raw.WriteString(m.Content)
		}
		sizes = append(sizes, raw.Len())
		call := loop.Message{Role: "assistant", ToolCalls: []loop.ToolCall{{ID: fmt.Sprint(len(sizes)),
			Type: "function", Function: loop.FunctionCall{Name: "read", Arguments: `{"path":"big.txt"}`}}}}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": call}}})
	}))
	t.Cleanup(srv.Close)
	env := testEnv(t)
	env.Cap = 4096
	writeFile(t, env.Dir+"/big.txt", strings.Repeat("line of a long report\n", 1000))
	_, err := loop.Run(context.Background(), loop.Config{Client: &loop.Client{URL: srv.URL},
		Tools: []loop.Tool{Read(env)}, MaxSteps: 30, Compact: Masker(DefaultKeepResults)}, "sys", "task")
	if err != nil {
		t.Fatal(err)
	}
	// Each masked result is one short line, so 30 steps stay under the three whole ones plus that.
	if limit := 4*env.Cap + 30*200; sizes[len(sizes)-1] > limit {
		t.Errorf("step 30 sent %d bytes, want under %d: %v", sizes[len(sizes)-1], limit, sizes)
	}
}
