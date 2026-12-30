// SPDX-License-Identifier: MIT

package parallel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/editor"

	_ "github.com/ankit373/hydra/internal/provider/env"
)

// An answer the provider stopped on its length limit is refused even with both
// markers in it, the same as `hyctl edit` (#2341).
func TestEdit_LengthStoppedAnswerIsRefused(t *testing.T) {
	repo := editSandbox(t, "unused")
	var sent struct {
		MaxTokens int `json:"max_tokens"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "m", "stop_reason": "max_tokens",
			"content": []map[string]string{{"type": "text", "text": marked("line1")}},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")

	file := filepath.Join(repo, "a.txt")
	original := "line1\nline2\n"
	if err := os.WriteFile(file, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runEdit(t, Task{Label: "cut", Enum: "EXPERT", File: file, Prompt: "x"})
	if got.Status != "fail" || got.Error != editor.CutOff {
		t.Errorf("result = %+v, want it refused as cut off", got)
	}
	if want := editor.AnswerTokens(original); sent.MaxTokens != want {
		t.Errorf("max_tokens = %d, want %d, room for the whole file", sent.MaxTokens, want)
	}
	if raw, _ := os.ReadFile(file); string(raw) != original {
		t.Errorf("the file was modified: %q", raw)
	}
}
